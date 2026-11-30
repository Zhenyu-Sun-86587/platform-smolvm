package nodegateway

import (
	"context"
	"fmt"
	"net/http"
	"net/netip"
	"slices"
	"time"

	"sandbox-platform/internal/networklabels"
	"sandbox-platform/internal/nodeproto"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/runtime/customsmolvm"
	wc "sandbox-platform/internal/runtime/workerclient"
)

type overlayNetwork struct {
	network string
	cidr    netip.Prefix
}

func configuredOverlayNetworks(spec RouteConfig) (map[string]overlayNetwork, error) {
	if len(spec.OverlayRouteDomains) == 0 {
		return nil, nil
	}
	if spec.WorkerSocket == "" {
		return nil, fmt.Errorf("managed route domains require a Worker socket")
	}
	networks := make(map[string]overlayNetwork)
	for _, id := range spec.OverlayRouteDomains {
		index := slices.IndexFunc(spec.PrivateNetworks, func(n customsmolvm.PrivateNetwork) bool { return n.RouteDomainID == id })
		if index < 0 || networks[id].network != "" {
			return nil, fmt.Errorf("managed route domain %q is duplicate or missing its private network", id)
		}
		n := spec.PrivateNetworks[index]
		cidr, err := netip.ParsePrefix(n.CIDR)
		if err != nil {
			return nil, err
		}
		networks[id] = overlayNetwork{network: n.ID, cidr: cidr}
	}
	return networks, nil
}

func (s *Server) overlayStatus(ctx context.Context, route Route, in wc.OverlayStatusRequest, withProof bool) (wc.OverlayStatus, error) {
	config, ok := route.overlayNetworks[in.RouteDomainID]
	if !ok || route.Worker.Socket == "" {
		return wc.OverlayStatus{}, rt.ErrUnsupported
	}
	query := route.Worker.OverlayStatus
	if withProof {
		query = route.Worker.OverlayProofStatus
	}
	out, err := query(ctx, in)
	if err == nil && out.Configured &&
		(out.WorkerID != s.authority.WorkerID || out.NetworkID != config.network || out.CIDR != config.cidr) {
		return wc.OverlayStatus{}, rt.ErrConflict
	}
	return out, err
}

func (s *Server) registerOverlayWorkerRPC(mux *http.ServeMux) {
	scopedRPC(s, mux, nodeproto.OverlayStatusPath,
		func(ctx context.Context, _ nodeproto.Route, route Route, in wc.OverlayStatusRequest) (nodeproto.WorkerResult[wc.OverlayStatus], error) {
			return workerResult(s.overlayStatus(ctx, route, in, true))
		})
	scopedRPC(s, mux, nodeproto.OverlayRoutesPath,
		func(ctx context.Context, scope nodeproto.Route, route Route, in wc.OverlaySnapshot) (nodeproto.WorkerResult[wc.OverlayReceipt], error) {
			return workerResult(s.applyOverlaySnapshot(ctx, scope, route, in))
		})
	workerExecutionRPC(s, mux, "overlay/fence-transfer", func(in wc.OverlayFenceRequest) wc.Execution { return in.Expected },
		func(ctx context.Context, _ nodeproto.Route, route Route, in wc.OverlayFenceRequest) (wc.OverlaySourceFence, error) {
			t := in.Transfer
			if _, enabled := route.overlayNetworks[t.RouteDomainID]; !enabled || t.NetworkMode != rt.NativeNetwork {
				return wc.OverlaySourceFence{}, rt.ErrUnsupported
			}
			if t.SourceWorkerID != s.authority.WorkerID || t.TargetWorkerID == t.SourceWorkerID ||
				!nodeproto.ValidID(t.MachineID) || !nodeproto.ValidID(t.MigrationID) || !nodeproto.ValidID(t.TargetWorkerID) {
				return wc.OverlaySourceFence{}, rt.ErrInvalid
			}
			return route.Worker.FenceTransferSource(ctx, in)
		})

}

func (s *Server) applyOverlaySnapshot(ctx context.Context, scope nodeproto.Route, route Route, in wc.OverlaySnapshot) (wc.OverlayReceipt, error) {
	status, err := s.overlayStatus(ctx, route, wc.OverlayStatusRequest{RouteDomainID: in.RouteDomainID}, false)
	if err != nil {
		return wc.OverlayReceipt{}, err
	}
	if !status.Configured || !status.Ready {
		return wc.OverlayReceipt{}, rt.ErrUnsupported
	}
	expires := time.UnixMilli(in.ExpiresAtUnixMS)
	now := time.Now()
	if in.Revision <= 0 || in.LeaseSeconds != wc.OverlayLeaseSeconds || in.Routes == nil ||
		!expires.After(now) || expires.After(now.Add(time.Duration(in.LeaseSeconds+1)*time.Second)) {
		return wc.OverlayReceipt{}, rt.ErrInvalid
	}
	for _, item := range in.Routes {
		if !validOverlayRoute(item, status.CIDR) {
			return wc.OverlayReceipt{}, rt.ErrInvalid
		}
		if item.WorkerID == s.authority.WorkerID {
			if !nodeproto.OwnsManagedInstance(scope.LocalInstanceID, item.InstanceID) {
				return wc.OverlayReceipt{}, &nodeproto.Failure{Code: nodeproto.CodeRoute}
			}
		} else if !slices.Contains(status.PeerWorkerIDs, item.WorkerID) {
			return wc.OverlayReceipt{}, &nodeproto.Failure{Code: nodeproto.CodeAuthority}
		}
	}
	return route.Worker.ApplyOverlaySnapshot(ctx, in)
}

func validOverlayRoute(item wc.OverlayRoute, cidr netip.Prefix) bool {
	labels, err := networklabels.Canonical(item.Networks)
	return err == nil && item.Networks != nil && slices.Equal(item.Networks, labels) &&
		nodeproto.ValidID(item.MachineID) && nodeproto.ValidID(item.WorkerID) &&
		nodeproto.ValidID(item.InstanceID) && nodeproto.ValidID(item.IncarnationID) && nodeproto.ValidID(item.AttachmentID) &&
		item.OwnerEpoch > 0 && item.Epoch > 0 && item.AttachmentRevision > 0 && item.PolicyRevision > 0 &&
		item.PrivateAddress.Is4() && cidr.Contains(item.PrivateAddress) && len(item.DNSName) > 0
}

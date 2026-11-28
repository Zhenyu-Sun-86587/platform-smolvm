// Package managedoverlay publishes short-lived routes to explicitly enrolled
// Workers using the registry's current owner and authenticated Worker evidence.
package managedoverlay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"sandbox-platform/internal/config"
	"sandbox-platform/internal/networklabels"
	"sandbox-platform/internal/registry"
	rt "sandbox-platform/internal/runtime"
	wc "sandbox-platform/internal/runtime/workerclient"
)

const (
	refreshInterval = 2 * time.Second
	publishTimeout  = 8 * time.Second
)

type Endpoint interface {
	wc.OverlayControl
	wc.OverlayFenceControl
	LookupAttachment(context.Context, wc.Execution) (wc.NetworkAttachment, error)
}

type Member struct {
	Config   config.ManagedRouteMember
	Endpoint Endpoint
}

type Controller struct {
	db      *registry.Store
	domains map[string]*domain
}

type domain struct {
	config.ManagedRouteDomain
	members []Member
	// Background publication and migration withdrawal never run concurrently.
	publish chan struct{}
}

func New(db *registry.Store, definitions []config.ManagedRouteDomain, resolve func(config.ManagedRouteMember) Endpoint) (*Controller, error) {
	c := &Controller{db: db, domains: make(map[string]*domain, len(definitions))}
	for _, definition := range definitions {
		d := &domain{ManagedRouteDomain: definition, publish: make(chan struct{}, 1)}
		for _, member := range definition.Members {
			endpoint := resolve(member)
			if endpoint == nil {
				return nil, fmt.Errorf("managed route domain %s has no admitted Node route %s on %s", definition.ID, member.RuntimeInstanceID, member.WorkerID)
			}
			d.members = append(d.members, Member{Config: member, Endpoint: endpoint})
		}
		c.domains[definition.ID] = d
	}
	return c, nil
}

func (c *Controller) Run(ctx context.Context) {
	var group sync.WaitGroup
	for _, d := range c.domains {
		group.Go(func() {
			ticker := time.NewTicker(refreshInterval)
			defer ticker.Stop()
			for {
				call, cancel := context.WithTimeout(ctx, publishTimeout)
				err := d.lock(call)
				if err == nil {
					err = c.publishRoutes(call, d, "", nil)
					d.unlock()
				}
				cancel()
				if err != nil && ctx.Err() == nil {
					slog.Debug("reconcile managed route domain", "domain", d.ID, "error", err)
				}
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
				}
			}
		})
	}
	group.Wait()
}

func (d *domain) lock(ctx context.Context) error {
	select {
	case d.publish <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (d *domain) unlock() {
	<-d.publish
}

type routeEvidence struct {
	candidate  registry.OverlayCandidate
	route      wc.OverlayRoute
	attachment wc.NetworkAttachment
}

type publicationMember struct {
	member Member
	status wc.OverlayStatus
	err    error
}

func (d *domain) member(worker string) (Member, bool) {
	for _, member := range d.members {
		if member.Config.WorkerID == worker {
			return member, true
		}
	}
	return Member{}, false
}

func (d *domain) status(ctx context.Context, member Member) (wc.OverlayStatus, error) {
	status, err := member.Endpoint.OverlayStatus(ctx, wc.OverlayStatusRequest{RouteDomainID: d.ID})
	if err != nil {
		return wc.OverlayStatus{}, err
	}
	peerIDs := make([]string, 0, len(d.members)-1)
	for _, peer := range d.members {
		if peer.Config.WorkerID != member.Config.WorkerID {
			peerIDs = append(peerIDs, peer.Config.WorkerID)
		}
	}
	slices.Sort(peerIDs)
	observedPeers := slices.Clone(status.PeerWorkerIDs)
	slices.Sort(observedPeers)
	if !status.Configured || !status.Ready || status.WorkerID != member.Config.WorkerID ||
		status.RouteDomainID != d.ID || status.NetworkID != d.NetworkID || status.CIDR != d.CIDR ||
		status.AllocationCIDR != member.Config.AllocationCIDR || !slices.Equal(peerIDs, observedPeers) || status.Revision < 0 || status.AcceptedRevision < 0 {
		return wc.OverlayStatus{}, fmt.Errorf("%w: Worker overlay capability or peer membership differs", rt.ErrUnsupported)
	}
	return status, nil
}

func (d *domain) publicationMembers(ctx context.Context) []publicationMember {
	proofs := make([]publicationMember, len(d.members))
	probeEach(ctx, len(d.members), func(i int) {
		member := d.members[i]
		status, err := d.status(ctx, member)
		proofs[i] = publicationMember{member: member, status: status, err: err}
	})
	return proofs
}

func workerExecution(candidate registry.OverlayCandidate) wc.Execution {
	return wc.Execution{InstanceID: candidate.InstanceID, IncarnationID: candidate.IncarnationID, Epoch: candidate.ExecutionEpoch}
}

func (d *domain) lookup(ctx context.Context, member Member, candidate registry.OverlayCandidate) (routeEvidence, bool) {
	if candidate.RuntimeInstanceID != member.Config.RuntimeInstanceID || candidate.WorkerID != member.Config.WorkerID {
		return routeEvidence{}, false
	}
	execution := workerExecution(candidate)
	attachment, err := member.Endpoint.LookupAttachment(ctx, execution)
	a := attachment.Lease.Attachment
	if err != nil || a.ID == "" || attachment.Lease.Execution != execution || attachment.Lease.Bundle != candidate.BundleDigest ||
		attachment.Lease.State != "attached" || attachment.Lease.Gate != "open" || attachment.Lease.Revision < 1 ||
		attachment.NetworkID != d.NetworkID || a.RouteDomain != d.ID || a.Mode != rt.NativeNetwork ||
		!a.Address.Is4() || !d.CIDR.Contains(a.Address) || a.Address != a.GuestAddress || attachment.DNSName == "" ||
		candidate.PolicyRevision != attachment.PolicyRevision {
		return routeEvidence{}, false
	}
	var labels []string
	if err := json.Unmarshal([]byte(candidate.NetworksJSON), &labels); err != nil || labels == nil {
		return routeEvidence{}, false
	}
	canonical, err := networklabels.Canonical(labels)
	if err != nil || !slices.Equal(canonical, labels) {
		return routeEvidence{}, false
	}
	return routeEvidence{candidate: candidate, attachment: attachment, route: wc.OverlayRoute{
		Execution: execution, MachineID: candidate.MachineID, WorkerID: candidate.WorkerID, OwnerEpoch: candidate.OwnerEpoch,
		AttachmentID: a.ID, AttachmentRevision: attachment.Lease.Revision, PolicyRevision: attachment.PolicyRevision,
		Networks: labels, PrivateAddress: a.Address, DNSName: attachment.DNSName,
	}}, true
}

func (c *Controller) eligibleEvidence(ctx context.Context, d *domain, members map[string]Member) ([]routeEvidence, error) {
	candidates, err := c.db.OverlayCandidates(ctx)
	if err != nil {
		return nil, err
	}
	proofs := make([]routeEvidence, len(candidates))
	probeEach(ctx, len(candidates), func(i int) {
		candidate := candidates[i]
		if member, ok := members[candidate.WorkerID]; ok {
			proofs[i], _ = d.lookup(ctx, member, candidate)
		}
	})
	current, err := c.db.OverlayCandidates(ctx)
	if err != nil {
		return nil, err
	}
	currentByMachine := make(map[string]registry.OverlayCandidate, len(current))
	for _, candidate := range current {
		currentByMachine[candidate.MachineID] = candidate
	}
	// Omit all conflicting claims for an address or DNS name. Choosing a winner
	// would let an ambiguous attachment inherit another Guest's traffic.
	addresses := make(map[netip.Addr]int)
	names := make(map[string]int)
	proofs = slices.DeleteFunc(proofs, func(p routeEvidence) bool {
		if p.route.MachineID == "" || currentByMachine[p.route.MachineID] != p.candidate {
			return true
		}
		addresses[p.route.PrivateAddress]++
		names[p.route.DNSName]++
		return false
	})
	return slices.DeleteFunc(proofs, func(p routeEvidence) bool {
		return addresses[p.route.PrivateAddress] != 1 || names[p.route.DNSName] != 1
	}), nil
}

func (c *Controller) publishRoutes(ctx context.Context, d *domain, heldMigration string, require func([]routeEvidence) error) error {
	expires := time.Now().Add(wc.OverlayLeaseSeconds * time.Second)
	observations := d.publicationMembers(ctx)
	ready := make(map[string]Member, len(observations))
	var observedRevision int64
	var failures error
	for _, observation := range observations {
		id := observation.member.Config.WorkerID
		if observation.err != nil {
			failures = errors.Join(failures, fmt.Errorf("Worker %s capability: %w", id, observation.err))
			continue
		}
		ready[id] = observation.member
		observedRevision = max(observedRevision, observation.status.Revision, observation.status.AcceptedRevision)
	}
	if len(ready) == 0 {
		if failures != nil {
			return failures
		}
		return rt.ErrUnavailable
	}
	proofs, err := c.eligibleEvidence(ctx, d, ready)
	if err != nil {
		return err
	}
	proofs, err = c.applyWithdrawals(ctx, d, heldMigration, proofs)
	if err != nil {
		return err
	}
	if require != nil {
		if err := require(proofs); err != nil {
			return err
		}
	}
	routes := make([]wc.OverlayRoute, 0, len(proofs))
	for _, proof := range proofs {
		routes = append(routes, proof.route)
	}
	slices.SortFunc(routes, func(a, b wc.OverlayRoute) int { return strings.Compare(a.MachineID, b.MachineID) })
	revision, err := c.db.NextOverlayRevision(ctx, d.ID, observedRevision)
	if err != nil {
		return err
	}
	snapshot := wc.OverlaySnapshot{RouteDomainID: d.ID, Revision: revision, LeaseSeconds: wc.OverlayLeaseSeconds,
		ExpiresAtUnixMS: expires.UnixMilli(), Routes: routes}
	raw, err := json.Marshal(snapshot)
	if err != nil {
		return err
	}
	if len(raw) > wc.MaxOverlaySnapshotBytes {
		return fmt.Errorf("%w: managed route domain %s exceeds Worker snapshot capacity", rt.ErrUnavailable, d.ID)
	}
	probeEach(ctx, len(observations), func(i int) {
		observation := &observations[i]
		if observation.err != nil {
			return
		}
		receipt, err := observation.member.Endpoint.ApplyOverlaySnapshot(ctx, snapshot)
		if err == nil && !snapshot.Matches(receipt) {
			err = rt.ErrUncertain
		}
		observation.err = err
	})
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, observation := range observations {
		if observation.err != nil {
			failures = errors.Join(failures, fmt.Errorf("Worker %s route publication: %w", observation.member.Config.WorkerID, observation.err))
		}
	}
	if !expires.After(time.Now()) {
		failures = errors.Join(failures, rt.ErrUnavailable)
	}
	return failures
}

func probeEach(ctx context.Context, count int, probe func(int)) {
	next := 0
	var mu sync.Mutex
	var group sync.WaitGroup
	for range min(8, count) {
		group.Go(func() {
			for ctx.Err() == nil {
				mu.Lock()
				i := next
				next++
				mu.Unlock()
				if i >= count {
					return
				}
				probe(i)
			}
		})
	}
	group.Wait()
}

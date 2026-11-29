package workerclient

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"slices"
	"sync"
	"time"

	"sandbox-platform/internal/hostbound"
	rt "sandbox-platform/internal/runtime"
)

const (
	HostBoundPrepare = "prepare"
	HostBoundCommit  = "commit"
)

type HostBoundDeliveryRequest struct {
	Expected        Execution           `json:"expected"`
	CatalogRevision int64               `json:"catalog_revision"`
	MachineRevision int64               `json:"machine_revision"`
	Bindings        []hostbound.Binding `json:"bindings"`
	Phase           string              `json:"phase,omitempty"`
	TrustedCA       string              `json:"trusted_ca,omitempty"`
}

type HostBoundDeliveryReceipt struct {
	Expected        Execution  `json:"expected"`
	CatalogRevision int64      `json:"catalog_revision"`
	MachineRevision int64      `json:"machine_revision"`
	CAPEM           string     `json:"ca_pem"`
	ExpiresAt       *time.Time `json:"expires_at,omitempty"`
}

type HostBoundControl interface {
	ApplyHostBoundDelivery(context.Context, HostBoundDeliveryRequest) (HostBoundDeliveryReceipt, error)
}

func HostBoundForAdapter(adapter rt.Adapter, bundle string) HostBoundControl {
	if remote, ok := adapter.(HostBoundControl); ok {
		return remote
	}
	if local, ok := adapter.(interface{ WorkerSocket() string }); ok && local.WorkerSocket() != "" && bundle != "" {
		return Client{Socket: local.WorkerSocket(), Bundle: bundle}
	}
	return nil
}

type deliveryKey struct {
	socket, bundle, instance string
}

type deliveryRecord struct {
	receipt     HostBoundDeliveryReceipt
	fingerprint [32]byte
	proxy       *hostbound.Delivery
	updated     time.Time
	renew       time.Time
}

var activeDeliveries = struct {
	sync.Mutex
	byInstance map[deliveryKey]deliveryRecord
	prepared   map[deliveryKey]deliveryRecord
}{
	byInstance: make(map[deliveryKey]deliveryRecord),
	prepared:   make(map[deliveryKey]deliveryRecord),
}

func VerifyHostBoundReceipt(in HostBoundDeliveryRequest, out HostBoundDeliveryReceipt) bool {
	leaseActive := len(in.Bindings) != 0 && in.Phase != HostBoundPrepare
	return in.Expected == out.Expected && in.CatalogRevision == out.CatalogRevision &&
		in.MachineRevision == out.MachineRevision && (len(in.Bindings) != 0) == (out.CAPEM != "") &&
		leaseActive == (out.ExpiresAt != nil) &&
		(in.TrustedCA == "" || in.TrustedCA == hostBoundCADigest(out.CAPEM))
}

func hostBoundCADigest(certificate string) string {
	block, _ := pem.Decode([]byte(certificate))
	if block == nil {
		return ""
	}
	sum := sha256.Sum256(block.Bytes)
	return hex.EncodeToString(sum[:])
}

func (record deliveryRecord) accepts(in HostBoundDeliveryRequest, fingerprint [32]byte) error {
	if record.receipt.Expected.Epoch > in.Expected.Epoch {
		return &Fault{Code: "E_STALE_REVISION", Message: "host-bound execution changed"}
	}
	if record.receipt.Expected != in.Expected {
		return nil
	}
	if record.receipt.CatalogRevision > in.CatalogRevision || record.receipt.MachineRevision > in.MachineRevision {
		return &Fault{Code: "E_STALE_REVISION", Message: "host-bound delivery revision changed"}
	}
	if record.receipt.CatalogRevision == in.CatalogRevision && record.receipt.MachineRevision == in.MachineRevision &&
		record.fingerprint != fingerprint && (in.Phase == "" || record.proxy != nil && len(in.Bindings) != 0) {
		return &Fault{Code: "E_IDEMPOTENCY_CONFLICT", Message: "host-bound delivery references differ within one revision"}
	}
	return nil
}

func (c Client) ApplyHostBoundDelivery(ctx context.Context, in HostBoundDeliveryRequest) (HostBoundDeliveryReceipt, error) {
	result := HostBoundDeliveryReceipt{Expected: in.Expected, CatalogRevision: in.CatalogRevision, MachineRevision: in.MachineRevision}
	if in.Expected.InstanceID == "" || in.Expected.IncarnationID == "" || in.Expected.Epoch < 1 ||
		in.CatalogRevision < 1 || in.MachineRevision < 1 {
		return HostBoundDeliveryReceipt{}, rt.ErrInvalid
	}
	switch in.Phase {
	case "":
		if in.TrustedCA != "" {
			return HostBoundDeliveryReceipt{}, rt.ErrInvalid
		}
	case HostBoundPrepare:
		if len(in.Bindings) == 0 || in.TrustedCA != "" {
			return HostBoundDeliveryReceipt{}, rt.ErrInvalid
		}
	case HostBoundCommit:
		if (in.TrustedCA != "") != (len(in.Bindings) != 0) {
			return HostBoundDeliveryReceipt{}, rt.ErrInvalid
		}
	default:
		return HostBoundDeliveryReceipt{}, rt.ErrInvalid
	}

	type Relay struct {
		CatalogRevision int64    `json:"catalog_revision"`
		MachineRevision int64    `json:"machine_revision"`
		Hosts           []string `json:"hosts"`
		LeaseSeconds    int64    `json:"lease_seconds"`
		hostbound.Endpoint
	}
	payload := Relay{Hosts: []string{}, CatalogRevision: in.CatalogRevision, MachineRevision: in.MachineRevision}
	key := deliveryKey{socket: c.Socket, bundle: c.Bundle, instance: in.Expected.InstanceID}
	now := time.Now()
	activeDeliveries.Lock()
	defer activeDeliveries.Unlock()
	for candidate, known := range activeDeliveries.byInstance {
		if candidate != key && now.Sub(known.updated) > 24*time.Hour {
			if known.proxy != nil {
				known.proxy.Close()
			}
			delete(activeDeliveries.byInstance, candidate)
		}
	}
	for candidate, known := range activeDeliveries.prepared {
		if now.Sub(known.updated) > 2*hostbound.LeaseDuration {
			known.proxy.Close()
			delete(activeDeliveries.prepared, candidate)
		}
	}

	prior, present := activeDeliveries.byInstance[key]
	pending, prepared := activeDeliveries.prepared[key]
	if !present && !prepared && len(activeDeliveries.byInstance)+len(activeDeliveries.prepared) >= 256 {
		return HostBoundDeliveryReceipt{}, &Fault{Code: "E_HOST_BOUND_UNAVAILABLE", Message: "Worker host-bound delivery capacity is reached"}
	}
	fingerprint, err := deliveryFingerprint(in.Bindings)
	if err != nil {
		return HostBoundDeliveryReceipt{}, rt.ErrInvalid
	}
	for _, record := range []deliveryRecord{prior, pending} {
		if err := record.accepts(in, fingerprint); err != nil {
			return HostBoundDeliveryReceipt{}, err
		}
	}
	var proxy *hostbound.Delivery
	renew := now.Add(6 * 24 * time.Hour)
	if len(in.Bindings) != 0 {
		if err := hostbound.Validate(in.Bindings); err != nil {
			return HostBoundDeliveryReceipt{}, hostBoundFault(err)
		}
		for _, binding := range in.Bindings {
			payload.Hosts = append(payload.Hosts, binding.Domains...)
		}
		slices.Sort(payload.Hosts)
		payload.Hosts = slices.Compact(payload.Hosts)
		for _, record := range []deliveryRecord{prior, pending} {
			if record.proxy == nil || record.receipt.Expected != in.Expected || !record.proxy.HasHosts(payload.Hosts) {
				continue
			}
			if in.Phase == HostBoundCommit && hostBoundCADigest(record.proxy.CA) != in.TrustedCA ||
				in.Phase != HostBoundCommit && !now.Before(record.renew) ||
				in.Phase == "" && record.proxy != prior.proxy {
				continue
			}
			proxy, renew = record.proxy, record.renew
			break
		}
		if proxy == nil {
			if in.Phase == HostBoundCommit {
				return HostBoundDeliveryReceipt{}, &Fault{Code: "E_HOST_BOUND_PREPARATION_CHANGED", Message: "prepare the current CA before publishing the delivery"}
			}
			proxy, err = hostbound.Open(in.Bindings, nil)
			if err != nil {
				return HostBoundDeliveryReceipt{}, hostBoundFault(err)
			}
		}
		result.CAPEM = proxy.CA
		if in.Phase == HostBoundPrepare {
			if proxy != prior.proxy {
				if prepared && pending.proxy != proxy {
					pending.proxy.Close()
				}
				activeDeliveries.prepared[key] = deliveryRecord{receipt: result, fingerprint: fingerprint, proxy: proxy, updated: now, renew: renew}
			}
			return result, nil
		}
		leaseExpiry := now.Add(hostbound.LeaseDuration)
		result.ExpiresAt = &leaseExpiry
		payload.LeaseSeconds = int64(hostbound.LeaseDuration / time.Second)
		payload.Endpoint = proxy.Endpoint
	}

	raw, _, err := c.call(ctx, request{Method: "ApplyHostBoundDelivery", Expected: &in.Expected, Payload: payload}, nil, nil)
	var execution Execution
	if err == nil && (json.Unmarshal(raw, &execution) != nil || execution != in.Expected) {
		err = rt.ErrUncertain
	}
	if err != nil {
		switch {
		case proxy == nil || proxy == prior.proxy:
		case proxy == pending.proxy:
			// A lost commit reply may already have published this trusted
			// proxy. Keep it available through the Worker lease and retry.
			pending.updated = now
			activeDeliveries.prepared[key] = pending
		default:
			proxy.Close()
		}
		return HostBoundDeliveryReceipt{}, err
	}
	if proxy != nil {
		if updated, err := proxy.Update(in.Bindings); !updated || err != nil {
			return HostBoundDeliveryReceipt{}, hostBoundFault(errors.New("host-bound delivery changed during update"))
		}
	}
	if prior.proxy != nil && prior.proxy != proxy {
		prior.proxy.Close()
	}
	if prepared && pending.proxy != proxy {
		pending.proxy.Close()
	}
	delete(activeDeliveries.prepared, key)
	activeDeliveries.byInstance[key] = deliveryRecord{receipt: result, fingerprint: fingerprint, proxy: proxy, updated: now, renew: renew}
	return result, nil
}

func hostBoundFault(err error) error {
	var fault *Fault
	if errors.As(err, &fault) {
		return fault
	}
	return &Fault{Code: "E_HOST_BOUND_UNAVAILABLE", Message: err.Error()}
}

func deliveryFingerprint(bindings []hostbound.Binding) ([32]byte, error) {
	metadata := slices.Clone(bindings)
	for i := range metadata {
		metadata[i].Value = nil
	}
	slices.SortFunc(metadata, func(left, right hostbound.Binding) int {
		if left.Placeholder < right.Placeholder {
			return -1
		}
		if left.Placeholder > right.Placeholder {
			return 1
		}
		return 0
	})
	body, err := json.Marshal(metadata)
	return sha256.Sum256(body), err
}

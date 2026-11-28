package workerclient

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"time"

	"sandbox-platform/internal/hostbound"
	rt "sandbox-platform/internal/runtime"
)

type HostBoundDeliveryRequest struct {
	Expected        Execution           `json:"expected"`
	CatalogRevision int64               `json:"catalog_revision"`
	MachineRevision int64               `json:"machine_revision"`
	Bindings        []hostbound.Binding `json:"bindings"`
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
}{byInstance: make(map[deliveryKey]deliveryRecord)}

func VerifyHostBoundReceipt(in HostBoundDeliveryRequest, out HostBoundDeliveryReceipt) bool {
	return in.Expected == out.Expected && in.CatalogRevision == out.CatalogRevision &&
		in.MachineRevision == out.MachineRevision && (len(in.Bindings) == 0) == (out.CAPEM == "") &&
		(len(in.Bindings) == 0) == (out.ExpiresAt == nil)
}

func (c Client) ApplyHostBoundDelivery(ctx context.Context, in HostBoundDeliveryRequest) (HostBoundDeliveryReceipt, error) {
	result := HostBoundDeliveryReceipt{Expected: in.Expected, CatalogRevision: in.CatalogRevision, MachineRevision: in.MachineRevision}
	if in.Expected.InstanceID == "" || in.Expected.IncarnationID == "" || in.Expected.Epoch < 1 ||
		in.CatalogRevision < 1 || in.MachineRevision < 1 {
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
	prior, present := activeDeliveries.byInstance[key]
	sameExecution := present && prior.receipt.Expected == in.Expected
	if present && prior.receipt.Expected.Epoch > in.Expected.Epoch ||
		sameExecution && (prior.receipt.CatalogRevision > in.CatalogRevision || prior.receipt.MachineRevision > in.MachineRevision) {
		return HostBoundDeliveryReceipt{}, &Fault{Code: "E_STALE_REVISION", Message: "host-bound delivery revision changed"}
	}
	if !present && len(activeDeliveries.byInstance) >= 256 {
		return HostBoundDeliveryReceipt{}, &Fault{Code: "E_HOST_BOUND_UNAVAILABLE", Message: "Worker host-bound delivery capacity is reached"}
	}
	fingerprint, err := deliveryFingerprint(in.Bindings)
	if err != nil {
		return HostBoundDeliveryReceipt{}, rt.ErrInvalid
	}
	if sameExecution && prior.receipt.CatalogRevision == in.CatalogRevision && prior.receipt.MachineRevision == in.MachineRevision &&
		prior.fingerprint != fingerprint {
		return HostBoundDeliveryReceipt{}, &Fault{Code: "E_IDEMPOTENCY_CONFLICT", Message: "host-bound delivery references differ within one revision"}
	}
	var proxy *hostbound.Delivery
	if len(in.Bindings) != 0 {
		for _, binding := range in.Bindings {
			payload.Hosts = append(payload.Hosts, binding.Domains...)
		}
		slices.Sort(payload.Hosts)
		payload.Hosts = slices.Compact(payload.Hosts)
		if sameExecution && prior.proxy != nil && now.Before(prior.renew) && prior.proxy.HasHosts(payload.Hosts) {
			proxy = prior.proxy
			if err := hostbound.Validate(in.Bindings); err != nil {
				return HostBoundDeliveryReceipt{}, hostBoundFault(err)
			}
		}
		if proxy == nil {
			proxy, err = hostbound.Open(in.Bindings, nil)
			if err != nil {
				return HostBoundDeliveryReceipt{}, hostBoundFault(err)
			}
		}
		result.CAPEM = proxy.CA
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
		if proxy != nil && prior.proxy != proxy {
			proxy.Close()
		}
		return HostBoundDeliveryReceipt{}, err
	}
	if proxy != nil && proxy == prior.proxy {
		if updated, err := proxy.Update(in.Bindings); !updated || err != nil {
			return HostBoundDeliveryReceipt{}, hostBoundFault(errors.New("host-bound delivery changed during update"))
		}
	}
	if prior.proxy != nil && prior.proxy != proxy {
		prior.proxy.Close()
	}
	renew := now.Add(6 * 24 * time.Hour)
	if proxy != nil && proxy == prior.proxy {
		renew = prior.renew
	}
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

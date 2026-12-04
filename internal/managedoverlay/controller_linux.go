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
	"sync/atomic"
	"time"

	"sandbox-platform/internal/config"
	"sandbox-platform/internal/networklabels"
	"sandbox-platform/internal/nodeproto"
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
	members     []Member
	runtimeIDs  []string
	probeSlots  chan struct{}
	publication publicationScheduler
	probeOrder  atomic.Uint64
	// The scheduler lock protects the last submitted probe order.
	lastPublication uint64
	cacheMu         sync.RWMutex
	cache           map[string]cachedEvidence
}

func New(db *registry.Store, definitions []config.ManagedRouteDomain, resolve func(config.ManagedRouteMember) Endpoint) (*Controller, error) {
	c := &Controller{db: db, domains: make(map[string]*domain, len(definitions))}
	for _, definition := range definitions {
		d := &domain{ManagedRouteDomain: definition, probeSlots: make(chan struct{}, 8)}
		for _, member := range definition.Members {
			endpoint := resolve(member)
			if endpoint == nil {
				return nil, fmt.Errorf("managed route domain %s has no admitted Node route %s on %s", definition.ID, member.RuntimeInstanceID, member.WorkerID)
			}
			d.members = append(d.members, Member{Config: member, Endpoint: endpoint})
			d.runtimeIDs = append(d.runtimeIDs, member.RuntimeInstanceID)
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
				err := c.publishRoutes(ctx, d, false, "", nil, nil)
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

type routeEvidence struct {
	candidate  registry.OverlayCandidate
	route      wc.OverlayRoute
	attachment wc.NetworkAttachment
}

type cachedEvidence struct {
	proof      routeEvidence
	state      string
	verifiedAt time.Time
}

type publicationPlan struct {
	started       time.Time
	order         uint64
	candidates    []registry.OverlayCandidate
	observations  []publicationMember
	proofs        []routeEvidence
	cache         map[string]cachedEvidence
	cacheHits     int
	memberProbe   time.Duration
	evidenceProbe time.Duration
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
	d.probe(ctx, len(d.members), func(i int) {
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
		candidate.PolicyRevision != attachment.PolicyRevision || candidate.Isolated != attachment.Isolated {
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
		Networks: labels, Isolated: candidate.Isolated, PrivateAddress: a.Address, DNSName: attachment.DNSName, MachineDNSName: attachment.MachineDNSName,
	}}, true
}

func (c *Controller) preparePublication(ctx context.Context, d *domain) (publicationPlan, error) {
	plan := publicationPlan{started: time.Now(), order: d.probeOrder.Add(1)}
	candidates, err := c.db.OverlayCandidates(ctx, d.runtimeIDs)
	if err != nil {
		return publicationPlan{}, err
	}
	plan.candidates = candidates
	probeStarted := time.Now()
	plan.observations = d.publicationMembers(ctx)
	plan.memberProbe = time.Since(probeStarted)
	probeStarted = time.Now()
	if err := d.gatherEvidence(ctx, &plan); err != nil {
		return publicationPlan{}, err
	}
	plan.evidenceProbe = time.Since(probeStarted)
	if err := ctx.Err(); err != nil {
		return publicationPlan{}, err
	}
	return plan, nil
}

func (d *domain) gatherEvidence(ctx context.Context, plan *publicationPlan) error {
	memberIndex := make(map[string]int, len(plan.observations))
	for i, observation := range plan.observations {
		if observation.err == nil {
			memberIndex[observation.member.Config.WorkerID] = i
		}
	}
	evidence := make([]cachedEvidence, len(plan.candidates))
	misses := make([]int, 0)
	d.cacheMu.RLock()
	for i, candidate := range plan.candidates {
		idx, ready := memberIndex[candidate.WorkerID]
		if !ready {
			continue
		}
		state := plan.observations[idx].status.AttachmentStateDigest
		cached := d.cache[candidate.MachineID]
		if nodeproto.ValidDigest(state) && cached.state == state && cached.proof.candidate == candidate &&
			plan.started.Sub(cached.verifiedAt) < wc.OverlayLeaseSeconds*time.Second {
			evidence[i] = cached
			plan.cacheHits++
		} else {
			misses = append(misses, i)
		}
	}
	d.cacheMu.RUnlock()

	d.probe(ctx, len(misses), func(i int) {
		index := misses[i]
		candidate := plan.candidates[index]
		observation := plan.observations[memberIndex[candidate.WorkerID]]
		if proof, ok := d.lookup(ctx, observation.member, candidate); ok {
			evidence[index] = cachedEvidence{proof: proof, state: observation.status.AttachmentStateDigest}
		}
	})
	// Confirm each freshly obtained reusable proof against the same Worker
	// state that preceded the lookup. A legacy Worker never seeds the cache.
	recheck := make([]bool, len(plan.observations))
	for _, i := range misses {
		item := evidence[i]
		if item.proof.route.MachineID != "" && nodeproto.ValidDigest(item.state) {
			recheck[memberIndex[item.proof.route.WorkerID]] = true
		}
	}
	changed := make([]bool, len(plan.observations))
	d.probe(ctx, len(recheck), func(i int) {
		if !recheck[i] {
			return
		}
		observation := &plan.observations[i]
		fresh, err := d.status(ctx, observation.member)
		changed[i] = err == nil && fresh.AttachmentStateDigest != observation.status.AttachmentStateDigest
		observation.err = err
		if err == nil {
			observation.status = fresh
		}
	})
	if slices.Contains(changed, true) {
		return errPublicationChanged
	}

	plan.cache = make(map[string]cachedEvidence, len(evidence))
	proofs := make([]routeEvidence, 0, len(evidence))
	for _, item := range evidence {
		machine := item.proof.route.MachineID
		if machine == "" || plan.observations[memberIndex[item.proof.route.WorkerID]].err != nil {
			continue
		}
		proofs = append(proofs, item.proof)
		if nodeproto.ValidDigest(item.state) {
			if item.verifiedAt.IsZero() {
				item.verifiedAt = plan.started
			}
			plan.cache[machine] = item
		}
	}
	plan.proofs = excludeAmbiguousRoutes(proofs)
	return nil
}

func excludeAmbiguousRoutes(proofs []routeEvidence) []routeEvidence {
	// A duplicate address or name cannot be attributed to either Guest.
	addresses := make(map[netip.Addr]int)
	names := make(map[string]int)
	for _, p := range proofs {
		addresses[p.route.PrivateAddress]++
		names[p.route.DNSName]++
	}
	return slices.DeleteFunc(proofs, func(p routeEvidence) bool {
		return addresses[p.route.PrivateAddress] != 1 || names[p.route.DNSName] != 1
	})
}

var errPublicationChanged = errors.New("managed route publication view changed")

// Probe outside the domain lock. The bounded scheduler protects final
// withdrawal changes, registry revalidation, and the all-member snapshot.
func (c *Controller) publishRoutes(ctx context.Context, d *domain, transfer bool, heldMigration string,
	before func(context.Context, []routeEvidence) error, require func([]routeEvidence) error) error {
	ctx, cancel := context.WithTimeout(ctx, publishTimeout)
	defer cancel()
	for attempt := range 3 {
		plan, err := c.preparePublication(ctx, d)
		if err == nil {
			lockStarted := time.Now()
			if err = d.publication.lock(ctx, transfer); err != nil {
				return err
			}
			lockWait := time.Since(lockStarted)
			applyStarted := time.Now()
			err = c.submitPublication(ctx, d, plan, heldMigration, before, require)
			d.publication.unlock()
			slog.Debug("managed overlay publication", "domain", d.ID, "transfer", transfer, "attempt", attempt+1,
				"lock_wait_ms", float64(lockWait.Microseconds())/1000, "member_probe_ms", float64(plan.memberProbe.Microseconds())/1000,
				"evidence_probe_ms", float64(plan.evidenceProbe.Microseconds())/1000, "snapshot_submit_ms", float64(time.Since(applyStarted).Microseconds())/1000,
				"cache_hits", plan.cacheHits, "candidate_count", len(plan.candidates), "error", err)
		}
		if !errors.Is(err, errPublicationChanged) {
			return err
		}
	}
	return fmt.Errorf("%w: %s", registry.ErrStaleObservation, errPublicationChanged)
}

func (c *Controller) submitPublication(ctx context.Context, d *domain, plan publicationPlan, heldMigration string,
	before func(context.Context, []routeEvidence) error, require func([]routeEvidence) error) error {
	if plan.order < d.lastPublication {
		return errPublicationChanged
	}
	observations := plan.observations
	var observedRevision int64
	var ready bool
	var failures error
	for _, observation := range observations {
		id := observation.member.Config.WorkerID
		if observation.err != nil {
			failures = errors.Join(failures, fmt.Errorf("Worker %s capability: %w", id, observation.err))
			continue
		}
		ready = true
		observedRevision = max(observedRevision, observation.status.Revision, observation.status.AcceptedRevision)
	}
	if before != nil {
		if err := before(ctx, plan.proofs); err != nil {
			return err
		}
	}
	if !ready {
		if failures != nil {
			return failures
		}
		return rt.ErrUnavailable
	}
	proofs, err := c.applyWithdrawals(ctx, d, heldMigration, plan.proofs)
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
	revision, err := c.db.ReserveOverlayRevision(ctx, d.ID, d.runtimeIDs, plan.candidates, observedRevision)
	if errors.Is(err, registry.ErrStaleObservation) {
		return errPublicationChanged
	}
	if err != nil {
		return err
	}
	expires := plan.started.Add(wc.OverlayLeaseSeconds * time.Second)
	snapshot := wc.OverlaySnapshot{RouteDomainID: d.ID, Revision: revision, LeaseSeconds: wc.OverlayLeaseSeconds,
		ExpiresAtUnixMS: expires.UnixMilli(), Routes: routes}
	raw, err := json.Marshal(snapshot)
	if err != nil {
		return err
	}
	if len(raw) > wc.MaxOverlaySnapshotBytes {
		return fmt.Errorf("%w: managed route domain %s exceeds Worker snapshot capacity", rt.ErrUnavailable, d.ID)
	}
	d.lastPublication = plan.order
	d.cacheMu.Lock()
	d.cache = plan.cache
	d.cacheMu.Unlock()
	probeEach(ctx, len(observations), func(i int) {
		observation := &observations[i]
		if observation.err != nil {
			return
		}
		candidate := snapshot
		if !observation.status.IsolatedMembership || !observation.status.MachineDNSNames {
			candidate.Routes = overlayRoutesForWorker(routes, observation.status)
		}
		receipt, err := observation.member.Endpoint.ApplyOverlaySnapshot(ctx, candidate)
		if err == nil && !candidate.Matches(receipt) {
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

func overlayRoutesForWorker(routes []wc.OverlayRoute, status wc.OverlayStatus) []wc.OverlayRoute {
	result := make([]wc.OverlayRoute, 0, len(routes))
	for _, route := range routes {
		if route.Isolated && !status.IsolatedMembership {
			continue
		}
		if !status.MachineDNSNames {
			route.MachineDNSName = ""
		}
		result = append(result, route)
	}
	return result
}

func (d *domain) probe(ctx context.Context, count int, probe func(int)) {
	probeEach(ctx, count, func(i int) {
		select {
		case d.probeSlots <- struct{}{}:
			defer func() { <-d.probeSlots }()
			probe(i)
		case <-ctx.Done():
		}
	})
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

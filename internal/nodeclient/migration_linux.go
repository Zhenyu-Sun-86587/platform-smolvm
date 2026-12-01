package nodeclient

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"slices"
	"sync/atomic"
	"time"

	"sandbox-platform/internal/nodeproto"
	rt "sandbox-platform/internal/runtime"
	wc "sandbox-platform/internal/runtime/workerclient"
	"sandbox-platform/internal/storage"
)

// MigrationControl uses independent authenticated source and target sessions.
type MigrationControl struct {
	Source, Target *Adapter
}

func (a *Adapter) MigrationPair(target rt.Adapter) rt.MigrationControl {
	remote, ok := target.(*Adapter)
	if !ok {
		return nil
	}
	return MigrationControl{Source: a, Target: remote}
}

// MigrationStep observes a single endpoint, including committed retries whose
// original source is no longer reachable. Preparation still uses MigrationPair.
func (a *Adapter) MigrationStep(ctx context.Context, in rt.MigrationStepRequest) (rt.MigrationReceipt, error) {
	if in.Step == rt.MigrationPrepareTarget || in.Step == rt.MigrationPrewarmTarget || in.Step == rt.MigrationPrecopyTarget || in.Endpoint().WorkerID != a.client.authority.WorkerID {
		return rt.MigrationReceipt{}, rt.ErrInvalid
	}
	return (MigrationControl{Source: a, Target: a}).MigrationStep(ctx, in)
}

func migrationWire(in rt.MigrationStepRequest) nodeproto.MigrationStep {
	return nodeproto.MigrationStep{Request: in, TicketDigest: in.Ticket.Digest()}
}

func (m MigrationControl) MigrationStep(ctx context.Context, in rt.MigrationStepRequest) (rt.MigrationReceipt, error) {
	return m.migrationStep(ctx, in, true)
}

// FinalizeMigrationSource observes only the source Worker finalization. The
// lifecycle journal persists that receipt before it releases the backup pin.
func (a *Adapter) FinalizeMigrationSource(ctx context.Context, in rt.MigrationStepRequest) (rt.MigrationReceipt, error) {
	if in.Step != rt.MigrationFinalizeSource || !a.ownsMigrationSource(in.Ticket) {
		return rt.MigrationReceipt{}, rt.ErrInvalid
	}
	return (MigrationControl{Source: a, Target: a}).migrationStep(ctx, in, false)
}

func (a *Adapter) ReleaseMigrationBackup(ctx context.Context, ticket rt.MigrationTicket) error {
	if !a.ownsMigrationSource(ticket) || !nodeproto.ValidID(ticket.ID) {
		return rt.ErrInvalid
	}
	err := a.ReleaseBackup(ctx, nodeproto.MigrationBackupID(ticket))
	var fault *wc.Fault
	if errors.As(err, &fault) && fault.Code == "E_NOT_FOUND" {
		return nil
	}
	return err
}

func (a *Adapter) ownsMigrationSource(ticket rt.MigrationTicket) bool {
	source := ticket.Source
	return source.WorkerID == a.client.authority.WorkerID && source.RuntimeInstanceID == a.scope.RuntimeInstanceID &&
		source.LocalInstanceID == a.scope.LocalInstanceID && source.BundleDigest == a.scope.BundleDigest
}

func (m MigrationControl) migrationStep(ctx context.Context, in rt.MigrationStepRequest, releaseFinalizedBackup bool) (rt.MigrationReceipt, error) {
	if m.Source == nil || m.Target == nil {
		return rt.MigrationReceipt{}, rt.ErrUnsupported
	}
	wire := migrationWire(in)
	if !wire.Valid() {
		return rt.MigrationReceipt{}, rt.ErrInvalid
	}
	if in.Step == rt.MigrationInspectSource {
		for _, peer := range []*Adapter{m.Source, m.Target} {
			hello, err := peer.client.Handshake(ctx)
			if err != nil {
				return rt.MigrationReceipt{}, err
			}
			if !hello.ScopedMigration {
				return rt.MigrationReceipt{}, &rt.Error{Code: "NOT_SUPPORTED",
					Message: "Node does not support scoped migration receipts", Cause: rt.ErrUnsupported}
			}
		}
	}
	if in.Step == rt.MigrationPrepareTarget || in.Step == rt.MigrationPrewarmTarget {
		ready, err := call[nodeproto.MigrationStep, nodeproto.MigrationStepResult](ctx, m.Target, nodeproto.MigrationStepPath, wire)
		if err == nil && ready.Fault == nil && in.Matches(ready.Value) {
			return ready.Value, nil
		}
		if err != nil {
			return rt.MigrationReceipt{}, err
		}
		if ready.Fault == nil || ready.Fault.Code != "E_MIGRATION_TRANSFER_REQUIRED" {
			if ready.Fault != nil {
				return rt.MigrationReceipt{}, migrationFault(ready.Fault)
			}
			return rt.MigrationReceipt{}, rt.ErrConflict
		}
		if in.Step == rt.MigrationPrewarmTarget {
			return m.prewarm(ctx, wire)
		}
		return m.transfer(ctx, wire, ready.Reuse)
	}
	side := m.Source
	if in.Endpoint() == in.Ticket.Target {
		side = m.Target
	}
	out, err := call[nodeproto.MigrationStep, nodeproto.WorkerResult[rt.MigrationReceipt]](ctx, side, nodeproto.MigrationStepPath, wire)
	if err != nil {
		return rt.MigrationReceipt{}, err
	}
	if out.Fault != nil {
		return rt.MigrationReceipt{}, migrationFault(out.Fault)
	}
	if !in.Matches(out.Value) {
		return rt.MigrationReceipt{}, rt.ErrConflict
	}
	if in.Step == rt.MigrationResumeSource || in.Step == rt.MigrationFinalizeSource && releaseFinalizedBackup {
		if err := m.Source.ReleaseMigrationBackup(ctx, in.Ticket); err != nil {
			return rt.MigrationReceipt{}, err
		}
	}
	return out.Value, nil
}

type migrationSource struct {
	*Adapter
	input nodeproto.MigrationExport
}

func (s migrationSource) BackupManifest(ctx context.Context, _ wc.BackupSelection) (io.ReadCloser, string, error) {
	body, count, digest, err := backupStream(ctx, s.Adapter, nodeproto.MigrationManifestPath, s.input)
	if err == nil && (count > 16<<20 || !nodeproto.ValidDigest(digest)) {
		body.Close()
		return nil, "", rt.ErrConflict
	}
	return body, digest, err
}

func (m MigrationControl) transfer(ctx context.Context, wire nodeproto.MigrationStep, reuse *nodeproto.MigrationReuseOffer) (rt.MigrationReceipt, error) {
	in := wire.Request
	if in.Hold == nil {
		return rt.MigrationReceipt{}, rt.ErrInvalid
	}
	var details nodeproto.MigrationSourceDetails
	if err := json.Unmarshal(in.Hold.Details, &details); err != nil {
		return rt.MigrationReceipt{}, rt.ErrInvalid
	}
	selection := wc.BackupSelection{ID: nodeproto.MigrationBackupID(in.Ticket), Reader: in.Ticket.Source.ReaderID,
		Generations: details.GenerationIDs}
	if in.Ticket.Mode == rt.MigrationLive {
		selection.Captures = []wc.BackupCapture{{CaptureID: in.Hold.CaptureID, OperationID: details.CaptureOp, ManifestDigest: in.Hold.ManifestDigest}}
	}
	source := migrationSource{Adapter: m.Source, input: nodeproto.MigrationExport{Hold: migrationWire(rt.MigrationStepRequest{
		Ticket: in.Ticket, Step: rt.MigrationHoldSource, Hold: in.Hold, Network: in.Network,
	})}}
	pin, err := storage.PinClosure(ctx, source, selection, in.Ticket.Source.BundleDigest)
	if err != nil {
		return rt.MigrationReceipt{}, err
	}
	archive := migrationArchive{pin.Manifest, pin.WorkerManifestDigest, pin}
	receipt, err := m.Target.receiveMigration(ctx, wire, archive, reuse)
	var failure *nodeproto.Failure
	if reuse != nil && errors.As(err, &failure) &&
		(failure.Code == nodeproto.CodeMigrationRootUnavailable || failure.Code == nodeproto.CodeMigrationPrecopyUnavailable) {
		// The target has not imported the closure. Keep the original
		// identity and send its complete body.
		return m.Target.receiveMigration(ctx, wire, archive, nil)
	}
	return receipt, err
}

type migrationArchive struct {
	manifest     storage.Manifest
	workerDigest string
	source       storage.Source
}

func (a *Adapter) receiveMigration(ctx context.Context, wire nodeproto.MigrationStep, archive migrationArchive, reuse *nodeproto.MigrationReuseOffer) (rt.MigrationReceipt, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Hour)
	defer cancel()
	node, check, err := a.client.requestIdentity(ctx, nodeproto.MigrationReceivePath, wire)
	if err != nil {
		return rt.MigrationReceipt{}, err
	}
	reusedRoots := migrationRoots(node, reuse, archive.manifest)
	reusedPrecopy, savedPrecopyBytes := migrationPrecopyChunks(node, reuse, archive.manifest)
	if len(reusedPrecopy) > 0 {
		log.Printf("migration %s final transfer: reused_precopy_chunks=%d saved_wire_bytes=%d reused_roots=%d",
			wire.Request.Ticket.ID, len(reusedPrecopy), savedPrecopyBytes, len(reusedRoots))
	}
	header := nodeproto.MigrationReceive[storage.Manifest]{
		Step: wire, Manifest: archive.manifest, WorkerManifestDigest: archive.workerDigest,
		ReusedRoots: reusedRoots, ReusedPrecopyChunks: reusedPrecopy,
	}
	raw, err := json.Marshal(nodeproto.Envelope[nodeproto.MigrationReceive[storage.Manifest]]{
		Protocol: nodeproto.Version, Authority: a.client.authority, Node: node, Route: a.scope, Request: header,
	})
	if err != nil || len(raw) > nodeproto.MigrationHeaderLimit {
		return rt.MigrationReceipt{}, rt.ErrInvalid
	}
	reader, writer := io.Pipe()
	defer reader.Close()
	go func() {
		err := writeMigration(ctx, writer, raw, archive, header.ReusedRoots, header.ReusedPrecopyChunks)
		writer.CloseWithError(err)
	}()
	var sending atomic.Bool
	req, err := http.NewRequestWithContext(tracePeer(ctx, cancel, &sending), http.MethodPost,
		a.client.endpoint+nodeproto.MigrationReceivePath, reader)
	if err != nil {
		return rt.MigrationReceipt{}, err
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	go watchAuthority(ctx.Done(), time.Time{}, cancel, check)
	response, err := a.client.stream.Do(req)
	if err != nil {
		return rt.MigrationReceipt{}, transportError(sending.Load())
	}
	defer response.Body.Close()
	if response.TLS == nil || nodeproto.PeerDeadline(response.TLS.VerifiedChains).IsZero() {
		return rt.MigrationReceipt{}, &nodeproto.Failure{Code: nodeproto.CodeAuthority}
	}
	decoder := json.NewDecoder(io.LimitReader(response.Body, nodeproto.ControlReplyLimit))
	if response.StatusCode != http.StatusOK {
		var failure nodeproto.Failure
		if decoder.Decode(&failure) == nil && failure.Code != "" {
			return rt.MigrationReceipt{}, &failure
		}
		return rt.MigrationReceipt{}, transportError(true)
	}
	var result nodeproto.WorkerResult[rt.MigrationReceipt]
	if err := decoder.Decode(&result); err != nil {
		return rt.MigrationReceipt{}, transportError(true)
	}
	if result.Fault != nil {
		return rt.MigrationReceipt{}, migrationFault(result.Fault)
	}
	if !wire.Request.Matches(result.Value) {
		return rt.MigrationReceipt{}, rt.ErrConflict
	}
	return result.Value, nil
}

func migrationRoots(node nodeproto.NodeIdentity, offer *nodeproto.MigrationReuseOffer, manifest storage.Manifest) []string {
	if offer == nil || offer.Node != node || len(offer.Roots) > nodeproto.MigrationRootLimit {
		return nil
	}
	var reused []string
	for _, root := range offer.Roots {
		if _, found := manifest.Members[nodeproto.MigrationRootMember(root)]; found && nodeproto.ValidID(root) {
			reused = append(reused, root)
		}
	}
	slices.Sort(reused)
	return slices.Compact(reused)
}

func migrationPrecopyChunks(node nodeproto.NodeIdentity, offer *nodeproto.MigrationReuseOffer, manifest storage.Manifest) ([]string, int64) {
	if offer == nil || offer.Node != node || len(offer.PrecopyChunks) == 0 || len(offer.PrecopyChunks) > nodeproto.MigrationPrecopyChunkLimit {
		return nil, 0
	}
	var reused []string
	var saved int64
	for name, member := range manifest.Members {
		hash, ok := nodeproto.MigrationStatePointChunkHash(name)
		if !ok {
			continue
		}
		if digest, present := offer.PrecopyChunks[hash]; present && digest == member.Digest {
			reused = append(reused, hash)
			saved += member.Bytes
		}
	}
	if len(reused) == 0 {
		return nil, 0
	}
	slices.Sort(reused)
	return slices.Compact(reused), saved
}

func writeMigration(ctx context.Context, writer io.Writer, header []byte, archive migrationArchive, reused []string, reusedPrecopy []string) error {
	prefix := binary.BigEndian.AppendUint32(nil, uint32(len(header)))
	if _, err := io.Copy(writer, io.MultiReader(bytes.NewReader(prefix), bytes.NewReader(header))); err != nil {
		return err
	}
	omitted := make(map[string]bool, len(reused))
	for _, generation := range reused {
		omitted[nodeproto.MigrationRootMember(generation)] = true
	}
	omittedPrecopy := make(map[string]bool, len(reusedPrecopy))
	for _, hash := range reusedPrecopy {
		omittedPrecopy[hash] = true
	}
	names := make([]string, 0, len(archive.manifest.Members))
	for name := range archive.manifest.Members {
		if omitted[name] {
			continue
		}
		if hash, ok := nodeproto.MigrationStatePointChunkHash(name); ok && omittedPrecopy[hash] {
			continue
		}
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		file, err := archive.source.OpenMember(ctx, name)
		if err != nil {
			return err
		}
		n, err := io.Copy(writer, file)
		closeErr := file.Close()
		if err != nil {
			return err
		}
		if closeErr != nil {
			return closeErr
		}
		if n != archive.manifest.Members[name].Bytes {
			return fmt.Errorf("%w: %s", storage.ErrDigest, name)
		}
	}
	return nil
}

func migrationFault(fault *wc.Fault) error {
	switch fault.Code {
	case "E_OVERLAY_UNAVAILABLE":
		return &rt.Error{Code: "MIGRATION_ROUTE_DOMAIN_UNAVAILABLE", Message: fault.Message, Cause: rt.ErrUnsupported}
	case "E_CAPABILITY_UNSUPPORTED", "E_BUNDLE_UNAVAILABLE":
		return errors.Join(rt.ErrUnsupported, fault)
	case "E_INVALID_REQUEST", "E_BACKUP_CLOSURE_INVALID":
		return errors.Join(rt.ErrInvalid, fault)
	default:
		return fault
	}
}

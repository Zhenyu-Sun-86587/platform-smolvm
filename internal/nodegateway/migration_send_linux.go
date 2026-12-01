package nodegateway

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"slices"
	"strings"

	"sandbox-platform/internal/nodeproto"
	rt "sandbox-platform/internal/runtime"
	wc "sandbox-platform/internal/runtime/workerclient"
	"sandbox-platform/internal/storage"
)

func (s *Server) sendMigration(ctx context.Context, scope nodeproto.Route, route Route, plan nodeproto.MigrationSend) (json.RawMessage, error) {
	request := plan.Step.Request
	ticket := request.Ticket
	step := rt.MigrationHoldSource
	if plan.Round > 0 || request.Step == rt.MigrationPrewarmTarget {
		step = rt.MigrationInspectSource
	}
	source := nodeproto.MigrationStep{TicketDigest: plan.Step.TicketDigest, Request: rt.MigrationStepRequest{
		Ticket: ticket, Step: step, Hold: request.Hold, Network: request.Network,
	}}
	if err := s.migrationScope(scope, route, source); err != nil {
		return nil, err
	}
	target := request.Endpoint()
	if !plan.Step.Valid() || target != ticket.Target || plan.Target.WorkerID != target.WorkerID ||
		plan.Target.ControlEpoch != s.authority.ControlEpoch || plan.Target.ControllerID != s.authority.ControllerID ||
		!nodeproto.ValidID(plan.Permit.Session) ||
		request.Decision != nil || request.Hold == nil {
		return nil, rt.ErrInvalid
	}
	peer, err := migrationPeerClient(plan, s.migrationTLS)
	if err != nil {
		return nil, err
	}
	if plan.Round > 0 {
		if request.Step != rt.MigrationPreflightTarget || ticket.Mode != rt.MigrationLive {
			return nil, rt.ErrInvalid
		}
		body, err := openMigrationPrecopyRound(ctx, route, nodeproto.MigrationPrecopyRoundRequest{
			Step: source, Round: plan.Round, MaxBytes: plan.MaxBytes,
		})
		if err != nil {
			result, e := workerResult(nodeproto.MigrationPrecopyRoundSummary{}, err)
			if e != nil {
				return nil, e
			}
			return json.Marshal(result)
		}
		defer body.Close()
		stop := context.AfterFunc(ctx, func() { _ = body.Close() })
		defer stop()
		return sendMigrationData(ctx, peer, plan, nodeproto.MigrationPrecopyReceivePath,
			nodeproto.MigrationPrecopyRoundRequest{Step: plan.Step, Round: plan.Round}, body)
	}
	var archive migrationArchive
	switch request.Step {
	case rt.MigrationPrewarmTarget:
		archive, err = openMigrationTemplate(ctx, route, source)
	case rt.MigrationPrepareTarget:
		archive, err = pinMigration(ctx, route, source)
	default:
		return nil, rt.ErrInvalid
	}
	if err != nil {
		result, e := workerResult(rt.MigrationReceipt{}, err)
		if e != nil {
			return nil, e
		}
		return json.Marshal(result)
	}
	if warm, ok := archive.source.(templateSource); ok {
		defer warm.body.Close()
	}
	ref, err := archive.manifest.Ref()
	if err != nil {
		return nil, err
	}
	send := func(offer *nodeproto.MigrationReuseOffer) (json.RawMessage, error) {
		reusedRoots := migrationRoots(plan.Permit.Session, offer, archive.manifest)
		reusedPrecopy, saved := migrationPrecopyChunks(plan.Permit.Session, offer, archive.manifest)
		if len(reusedPrecopy) > 0 {
			log.Printf("migration %s final transfer: reused_precopy_chunks=%d saved_wire_bytes=%d reused_roots=%d",
				ticket.ID, len(reusedPrecopy), saved, len(reusedRoots))
		}
		header := nodeproto.MigrationReceive{Step: plan.Step, ClosureDigest: ref.ClosureDigest, WorkerManifestDigest: archive.workerDigest}
		members := migrationMembers(archive.manifest, reusedRoots, reusedPrecopy)
		reader, writer := io.Pipe()
		defer reader.Close()
		go func() {
			writer.CloseWithError(writeMigration(ctx, writer, archive.source, members))
		}()
		return sendMigrationData(ctx, peer, plan, nodeproto.MigrationReceivePath, header, reader)
	}
	var offered nodeproto.MigrationReuseOffer
	if plan.Reuse != nil {
		offered = *plan.Reuse
	}
	for {
		received, err := send(&offered)
		var failure *nodeproto.Failure
		if !errors.As(err, &failure) {
			return received, err
		}
		switch {
		case failure.Code == nodeproto.CodeMigrationRootUnavailable && len(offered.Roots) != 0:
			offered.Roots = nil
		case failure.Code == nodeproto.CodeMigrationPrecopyUnavailable && len(offered.PrecopyChunks) != 0:
			offered.PrecopyChunks = nil
		default:
			return received, err
		}
	}
}

func pinMigration(ctx context.Context, route Route, source nodeproto.MigrationStep) (migrationArchive, error) {
	hold, err := runMigration(ctx, route, source, nil, nil)
	if err != nil {
		return migrationArchive{}, err
	}
	if hold.Proof != source.Request.Hold.Proof {
		return migrationArchive{}, rt.ErrConflict
	}
	bundle, err := route.LoadManifest()
	if err != nil {
		return migrationArchive{}, err
	}
	var details nodeproto.MigrationSourceDetails
	if err := json.Unmarshal(hold.Details, &details); err != nil || len(details.GenerationIDs) == 0 {
		return migrationArchive{}, rt.ErrConflict
	}
	ticket := source.Request.Ticket
	selection := wc.BackupSelection{ID: nodeproto.MigrationBackupID(ticket), Reader: route.Reader,
		Generations: details.GenerationIDs, BundleManifest: bundle}
	if ticket.Mode == rt.MigrationLive {
		selection.Captures = []wc.BackupCapture{{CaptureID: hold.CaptureID, OperationID: details.CaptureOp, ManifestDigest: hold.ManifestDigest}}
	}
	pin, err := storage.PinClosure(ctx, route.Worker, selection, ticket.Source.BundleDigest)
	if err != nil {
		return migrationArchive{}, err
	}
	return migrationArchive{pin.Manifest, pin.WorkerManifestDigest, pin}, nil
}

func openMigrationTemplate(ctx context.Context, route Route, source nodeproto.MigrationStep) (migrationArchive, error) {
	root, err := migrationTemplateRoot(route, source.Request)
	if err != nil {
		return migrationArchive{}, err
	}
	bundle, err := route.LoadManifest()
	if err != nil {
		return migrationArchive{}, err
	}
	ticket := source.Request.Ticket
	closure, err := templateClosure(ticket, root)
	if err != nil {
		return migrationArchive{}, err
	}
	digest := fmt.Sprintf("sha256:%x", sha256.Sum256(closure))
	member := nodeproto.MigrationRootMember(root.ID)
	manifest, err := storage.NewManifest(ticket.Source.BundleDigest, ticket.Source.ReaderID, []string{root.ID}, map[string]storage.Member{
		storage.WorkerManifestFile: {Digest: digest, Bytes: int64(len(closure))},
		member:                     {Digest: root.Digest, Bytes: root.Bytes},
	})
	if err != nil {
		return migrationArchive{}, err
	}
	file, size, err := route.Worker.OpenMigrationTemplateRoot(ctx, migrationWorkerRequest{MigrationStep: source, BundleManifest: bundle}, root.ID)
	if err != nil {
		return migrationArchive{}, err
	}
	if size != root.Bytes {
		file.Close()
		return migrationArchive{}, rt.ErrConflict
	}
	return migrationArchive{manifest, digest, templateSource{member, file, closure}}, nil
}

type migrationArchive struct {
	manifest     storage.Manifest
	workerDigest string
	source       storage.Source
}

func migrationRoots(session string, offer *nodeproto.MigrationReuseOffer, manifest storage.Manifest) []string {
	if offer == nil || offer.Session != session || len(offer.Roots) > nodeproto.MigrationRootLimit {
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

func migrationPrecopyChunks(session string, offer *nodeproto.MigrationReuseOffer, manifest storage.Manifest) ([]string, int64) {
	if offer == nil || offer.Session != session || len(offer.PrecopyChunks) == 0 || len(offer.PrecopyChunks) > nodeproto.MigrationPrecopyChunkLimit {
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

func writeMigration(ctx context.Context, writer io.Writer, source storage.Source, members []migrationMember) error {
	header := migrationStreamHeader(members)
	if header == nil {
		return rt.ErrInvalid
	}
	if _, err := writer.Write(header); err != nil {
		return err
	}
	for _, member := range members {
		if member.PrecopyHash != "" {
			continue
		}
		file, err := source.OpenMember(ctx, member.Name)
		if err != nil {
			return err
		}
		copyMember := io.Copy
		if strings.HasPrefix(member.Name, "blocks/") {
			copyMember = writeSparseMigrationBlock
		}
		n, err := copyMember(writer, file)
		closeErr := file.Close()
		if err != nil {
			return err
		}
		if closeErr != nil {
			return closeErr
		}
		if n != member.Bytes {
			return fmt.Errorf("%w: %s", storage.ErrDigest, member.Name)
		}
	}
	return nil
}

// A disk frame carries a hole marker or the next 64 KiB of the logical file.
func writeSparseMigrationBlock(dst io.Writer, src io.Reader) (int64, error) {
	const frameBytes = 64 << 10
	var block [1 + frameBytes]byte
	var bytesRead int64
	for {
		n, err := io.ReadFull(src, block[1:])
		if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
			return bytesRead, err
		}
		if n == 0 {
			return bytesRead, nil
		}
		end := n + 1
		block[0] = 1
		if bytes.Count(block[1:end], []byte{0}) == n {
			block[0], end = 0, 1
		}
		if _, writeErr := dst.Write(block[:end]); writeErr != nil {
			return bytesRead, writeErr
		}
		bytesRead += int64(n)
		if err != nil {
			return bytesRead, nil
		}
	}
}

type templateSource struct {
	member  string
	body    io.ReadCloser
	closure []byte
}

func (s templateSource) OpenMember(_ context.Context, name string) (io.ReadCloser, error) {
	switch name {
	case storage.WorkerManifestFile:
		return io.NopCloser(bytes.NewReader(s.closure)), nil
	case s.member:
		return s.body, nil
	default:
		return nil, storage.ErrMissing
	}
}

// Build an immutable native closure with the one block proven by inspection.
func templateClosure(ticket rt.MigrationTicket, root nodeproto.MigrationTemplateRoot) ([]byte, error) {
	type block struct {
		ID     string  `json:"resource_id"`
		Bytes  int64   `json:"capacity_bytes"`
		Volume *string `json:"volume_id"`
		Parent *string `json:"backing_id"`
		Digest string  `json:"content_sha256"`
		Sealed bool    `json:"sealed,omitempty"`
	}
	return json.Marshal(struct {
		Schema      string            `json:"schema"`
		ID          string            `json:"backup_id"`
		Bundle      string            `json:"bundle_digest"`
		Reader      string            `json:"state_reader_id"`
		Captures    []struct{}        `json:"captures"`
		Generations []string          `json:"generations"`
		Blocks      map[string]block  `json:"blocks"`
		Digests     map[string]string `json:"block_digests"`
		Members     map[string]int64  `json:"members"`
	}{
		Schema: "NativeBackupClosure/1", ID: nodeproto.MigrationWarmImportID(ticket),
		Bundle: ticket.Source.BundleDigest, Reader: ticket.Source.ReaderID, Captures: []struct{}{},
		Generations: []string{root.ID},
		Blocks:      map[string]block{root.ID: {ID: root.ID, Bytes: root.Bytes, Digest: root.Digest, Sealed: root.Sealed}},
		Digests:     map[string]string{root.ID: root.Digest},
		Members:     map[string]int64{nodeproto.MigrationRootMember(root.ID): root.Bytes},
	})
}

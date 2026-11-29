package nodegateway

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"time"

	"sandbox-platform/internal/nodeproto"
	rt "sandbox-platform/internal/runtime"
	wc "sandbox-platform/internal/runtime/workerclient"
	"sandbox-platform/internal/storage"
)

func (s *Server) migrationScope(scope nodeproto.Route, route Route, in nodeproto.MigrationStep) error {
	if !in.Valid() {
		return rt.ErrInvalid
	}
	ep := in.Request.Endpoint()
	if ep.WorkerID != s.authority.WorkerID || ep.RuntimeInstanceID != scope.RuntimeInstanceID ||
		ep.LocalInstanceID != scope.LocalInstanceID || ep.BundleDigest != scope.BundleDigest ||
		ep.ReaderID != route.Reader || route.Worker.Socket == "" || route.LoadManifest == nil {
		return &nodeproto.Failure{Code: nodeproto.CodeRoute}
	}
	return nil
}

type migrationWorkerRequest struct {
	nodeproto.MigrationStep
	BundleManifest json.RawMessage       `json:"bundle_manifest"`
	Import         *wc.DiskClosureImport `json:"import,omitempty"`
}

func runMigration(ctx context.Context, route Route, in nodeproto.MigrationStep, spec *wc.DiskClosureImport, directory *os.File) (rt.MigrationReceipt, error) {
	return runMigrationWithClosure(ctx, route, in, spec, directory, false)
}

func runMigrationWithClosure(ctx context.Context, route Route, in nodeproto.MigrationStep, spec *wc.DiskClosureImport, closure *os.File, streaming bool) (rt.MigrationReceipt, error) {
	bundle, err := route.LoadManifest()
	if err != nil {
		return rt.MigrationReceipt{}, err
	}
	id := in.Request.Ticket.ID
	if spec != nil {
		id = spec.ID
	}
	raw, err := route.Worker.MigrationStep(ctx, migrationWorkerRequest{MigrationStep: in, BundleManifest: bundle, Import: spec}, closure, id, streaming)
	if err != nil {
		return rt.MigrationReceipt{}, err
	}
	var out rt.MigrationReceipt
	if err := json.Unmarshal(raw, &out); err != nil || !in.Request.Matches(out) {
		return rt.MigrationReceipt{}, rt.ErrConflict
	}
	return out, nil
}

func (s *Server) registerMigration(mux *http.ServeMux) {
	scopedRPC(s, mux, nodeproto.MigrationStepPath, func(ctx context.Context, scope nodeproto.Route, route Route, in nodeproto.MigrationStep) (nodeproto.MigrationStepResult, error) {
		if err := s.migrationScope(scope, route, in); err != nil {
			return nodeproto.MigrationStepResult{}, err
		}
		if in.Request.Step == rt.MigrationPrewarmTarget {
			if _, err := migrationTemplateRoot(route, in.Request); err != nil {
				return nodeproto.MigrationStepResult{}, err
			}
		}
		result, err := workerResult(runMigration(ctx, route, in, nil, nil))
		reply := nodeproto.MigrationStepResult{WorkerResult: result}
		if err == nil && result.Fault != nil && result.Fault.Code == "E_MIGRATION_TRANSFER_REQUIRED" &&
			in.Request.Step == rt.MigrationPrepareTarget && in.Request.Ticket.Mode == rt.MigrationLive {
			probe, cancel := context.WithTimeout(ctx, time.Second)
			health, probeErr := route.Worker.Health(probe)
			var roots []string
			if probeErr == nil && health.MigrationTemplateRootReuse &&
				len(route.RootGenerations) > 0 && len(route.RootGenerations) <= nodeproto.MigrationRootLimit {
				roots = slices.Sorted(maps.Keys(route.RootGenerations))
			}
			var precopyChunks map[string]string
			if probeErr == nil && health.MigrationRamPrecopy && health.MigrationClosureStream {
				if chunks, qErr := route.Worker.QueryMigrationPrecopy(probe, in.Request.Ticket.ID); qErr == nil && len(chunks) > 0 {
					precopyChunks = chunks
				}
			}
			cancel()
			if len(roots) > 0 || len(precopyChunks) > 0 {
				reply.Reuse = &nodeproto.MigrationReuseOffer{
					Node:          nodeproto.NodeIdentity{JournalID: s.journal.ID(), NodeSession: s.session},
					Roots:         roots,
					PrecopyChunks: precopyChunks,
				}
			}
		}
		return reply, err
	})
	slots := make(chan struct{}, 2)
	backupRPC(s, mux, slots, nodeproto.MigrationManifestPath, func(ctx context.Context, scope nodeproto.Route, route Route, in nodeproto.MigrationExport) (backupSource, error) {
		step := in.Hold
		if err := s.migrationScope(scope, route, step); err != nil {
			return backupSource{}, err
		}
		if step.Request.Step != rt.MigrationHoldSource || step.Request.Hold == nil {
			return backupSource{}, rt.ErrInvalid
		}
		hold, err := runMigration(ctx, route, step, nil, nil)
		if err != nil || hold.Proof != step.Request.Hold.Proof {
			if err != nil {
				return backupSource{}, err
			}
			return backupSource{}, rt.ErrConflict
		}
		manifest, err := route.LoadManifest()
		if err != nil {
			return backupSource{}, err
		}
		var details nodeproto.MigrationSourceDetails
		if err := json.Unmarshal(hold.Details, &details); err != nil || len(details.GenerationIDs) == 0 {
			return backupSource{}, rt.ErrConflict
		}
		selection := wc.BackupSelection{ID: nodeproto.MigrationBackupID(step.Request.Ticket), Reader: route.Reader,
			Generations: details.GenerationIDs, BundleManifest: manifest, RequireMemberDigests: true}
		if step.Request.Ticket.Mode == rt.MigrationLive {
			selection.Captures = []wc.BackupCapture{{CaptureID: hold.CaptureID, OperationID: details.CaptureOp, ManifestDigest: hold.ManifestDigest}}
		}
		file, digest, err := route.Worker.PrepareBackup(ctx, selection)
		if err != nil {
			return backupSource{}, err
		}
		stat, err := file.Stat()
		if err != nil || stat.Size() > 16<<20 || !nodeproto.ValidDigest(digest) {
			file.Close()
			return backupSource{}, rt.ErrConflict
		}
		return backupSource{file: file, size: stat.Size(), manifest: digest}, nil
	})
	backupRPC(s, mux, slots, nodeproto.MigrationTemplateRootPath, func(ctx context.Context, scope nodeproto.Route, route Route, in nodeproto.MigrationStep) (backupSource, error) {
		if err := s.migrationScope(scope, route, in); err != nil {
			return backupSource{}, err
		}
		if in.Request.Step != rt.MigrationInspectSource || in.Request.Decision != nil {
			return backupSource{}, rt.ErrInvalid
		}
		root, err := migrationTemplateRoot(route, in.Request)
		if err != nil {
			return backupSource{}, err
		}
		bundle, err := route.LoadManifest()
		if err != nil {
			return backupSource{}, err
		}
		file, count, err := route.Worker.OpenMigrationTemplateRoot(ctx, migrationWorkerRequest{MigrationStep: in, BundleManifest: bundle}, root.ID)
		if err != nil {
			return backupSource{}, err
		}
		if count != root.Bytes {
			file.Close()
			return backupSource{}, rt.ErrConflict
		}
		return backupSource{file: file, size: count}, nil
	})
	mux.HandleFunc("POST "+nodeproto.MigrationReceivePath, s.receiveMigration)
	s.registerMigrationPrecopy(mux)
}

func migrationTemplateRoot(route Route, request rt.MigrationStepRequest) (nodeproto.MigrationTemplateRoot, error) {
	root, ok := nodeproto.InspectedTemplateRoot(request.Ticket, request.Hold)
	if !ok || !route.RootGenerations[root.ID] || len(route.RootGenerations) > nodeproto.MigrationRootLimit {
		return nodeproto.MigrationTemplateRoot{}, rt.ErrInvalid
	}
	return root, nil
}

type migrationBody struct {
	reader  io.Reader
	members map[string]storage.Member
}

func (b migrationBody) OpenMember(_ context.Context, name string) (io.ReadCloser, error) {
	member, found := b.members[name]
	if !found {
		return nil, storage.ErrMissing
	}
	return io.NopCloser(io.LimitReader(b.reader, member.Bytes)), nil
}

type migrationDeadlineReader struct {
	ctx        context.Context
	controller *http.ResponseController
	body       io.Reader
}

func (r migrationDeadlineReader) Read(buf []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	if err := r.controller.SetReadDeadline(time.Now().Add(45 * time.Second)); err != nil {
		return 0, err
	}
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.body.Read(buf)
}

// Select the bytes that must arrive over the stream. The original manifest
// and its reference still go to Worker, which pins and hashes the reused
// objects while validating the complete import.
func migrationStreamManifest(ctx context.Context, route Route, full storage.Manifest, reused []string) (storage.Manifest, string) {
	if len(reused) == 0 {
		return full, ""
	}
	if len(reused) > nodeproto.MigrationRootLimit || !slices.IsSorted(reused) {
		return storage.Manifest{}, nodeproto.CodeInvalid
	}
	stream := full
	stream.Members = maps.Clone(full.Members)
	for _, generation := range reused {
		name := nodeproto.MigrationRootMember(generation)
		member, found := stream.Members[name]
		if !found || !nodeproto.ValidID(generation) {
			return storage.Manifest{}, nodeproto.CodeInvalid
		}
		if !route.RootGenerations[generation] {
			return storage.Manifest{}, nodeproto.CodeMigrationRootUnavailable
		}
		bytes, err := route.Worker.VerifyRoot(ctx, generation, member.Digest)
		if err != nil || bytes != member.Bytes {
			return storage.Manifest{}, nodeproto.CodeMigrationRootUnavailable
		}
		delete(stream.Members, name)
	}
	return stream, ""
}

func (s *Server) receiveMigration(w http.ResponseWriter, r *http.Request) {
	if r.URL.RawQuery != "" || r.Header.Get("Content-Type") != "application/octet-stream" {
		writeFailure(w, nodeproto.CodeInvalid)
		return
	}
	if !takeSlot(s.storage) {
		writeFailure(w, nodeproto.CodeBusy)
		return
	}
	defer func() { <-s.storage }()
	ctx, cancel := context.WithTimeout(r.Context(), time.Hour)
	defer cancel()
	controller := http.NewResponseController(w)
	body := migrationDeadlineReader{ctx: ctx, controller: controller, body: r.Body}
	var prefix [4]byte
	if _, err := io.ReadFull(body, prefix[:]); err != nil {
		writeFailure(w, nodeproto.CodeInvalid)
		return
	}
	n := binary.BigEndian.Uint32(prefix[:])
	var env nodeproto.Envelope[nodeproto.MigrationReceive[storage.Manifest]]
	if n == 0 || n > nodeproto.MigrationHeaderLimit {
		writeFailure(w, nodeproto.CodeInvalid)
		return
	}
	raw := make([]byte, n)
	if _, err := io.ReadFull(body, raw); err != nil || json.Unmarshal(raw, &env) != nil {
		writeFailure(w, nodeproto.CodeInvalid)
		return
	}
	in := env.Request
	route, err := s.checkScope(nodeproto.MigrationReceivePath, env.Protocol, env.Authority, env.Node, env.Route, true)
	if err == nil {
		err = s.migrationScope(env.Route, route, in.Step)
	}
	if err != nil {
		writeFailure(w, nodeproto.FailureCode(err))
		return
	}
	request := in.Step.Request
	ref, err := in.Manifest.Ref()
	rawMember := in.Manifest.Members[storage.WorkerManifestFile]
	warm := request.Step == rt.MigrationPrewarmTarget
	if (!warm && request.Step != rt.MigrationPrepareTarget) || request.Hold == nil || err != nil ||
		(len(in.ReusedRoots) > 0 || len(in.ReusedPrecopyChunks) > 0) && request.Ticket.Mode != rt.MigrationLive ||
		warm && len(in.ReusedPrecopyChunks) > 0 ||
		ref.BundleDigest != env.Route.BundleDigest || ref.ReaderID != route.Reader ||
		!nodeproto.ValidDigest(in.WorkerManifestDigest) || rawMember.Digest != in.WorkerManifestDigest {
		writeFailure(w, nodeproto.CodeInvalid)
		return
	}
	spec := wc.DiskClosureImport{ID: request.Ticket.ID, ClosureDigest: ref.ClosureDigest,
		WorkerManifestDigest: in.WorkerManifestDigest, ReaderID: route.Reader}
	if warm {
		root, err := migrationTemplateRoot(route, request)
		member := in.Manifest.Members[nodeproto.MigrationRootMember(root.ID)]
		if err != nil || len(in.ReusedRoots) != 0 || len(in.Manifest.Members) != 2 ||
			!slices.Equal(ref.DiskGenerations, []string{root.ID}) ||
			member != (storage.Member{Bytes: root.Bytes, Digest: root.Digest}) {
			writeFailure(w, nodeproto.CodeInvalid)
			return
		}
		spec.ID = nodeproto.MigrationWarmImportID(request.Ticket)
		spec.GenerationIDs = ref.DiskGenerations
	} else {
		var details nodeproto.MigrationSourceDetails
		if err := json.Unmarshal(request.Hold.Details, &details); err != nil || len(details.GenerationIDs) == 0 {
			writeFailure(w, nodeproto.CodeInvalid)
			return
		}
		spec.GenerationIDs = details.GenerationIDs
	}
	probe, stopProbe := context.WithTimeout(ctx, time.Second)
	var health wc.Health
	var healthErr error
	if !warm {
		health, healthErr = route.Worker.Health(probe)
	}
	if len(in.ReusedRoots) > 0 && (healthErr != nil || !health.MigrationTemplateRootReuse) {
		stopProbe()
		writeFailure(w, nodeproto.CodeMigrationRootUnavailable)
		return
	}
	if len(in.ReusedPrecopyChunks) > 0 && (healthErr != nil || !health.MigrationRamPrecopy || !health.MigrationClosureStream) {
		stopProbe()
		writeFailure(w, nodeproto.CodeMigrationPrecopyUnavailable)
		return
	}
	stream, fault := migrationStreamManifest(probe, route, in.Manifest, in.ReusedRoots)
	if fault != "" {
		stopProbe()
		writeFailure(w, fault)
		return
	}
	var precopyMembers map[string]string
	if len(in.ReusedPrecopyChunks) > 0 {
		precopyMembers, fault = migrationStreamPrecopy(probe, route, request.Ticket.ID, stream, in.ReusedPrecopyChunks)
		if fault != "" {
			stopProbe()
			writeFailure(w, fault)
			return
		}
	}
	stopProbe()
	var receipt rt.MigrationReceipt
	var header []byte
	var total int64
	if healthErr == nil && health.MigrationClosureStream {
		header, total = migrationStreamHeader(stream, precopyMembers)
	}
	if len(in.ReusedPrecopyChunks) > 0 && header == nil {
		writeFailure(w, nodeproto.CodeMigrationPrecopyUnavailable)
		return
	}
	if header != nil {
		receipt, err = receiveMigrationStream(ctx, route, in.Step, &spec, body, header, total)
	} else {
		receipt, err = receiveMigrationDirectory(ctx, route, in.Step, &spec, body, stream, filepath.Dir(s.journal.lock.Name()))
	}
	value, err := workerResult(receipt, err)
	if err != nil {
		writeFailure(w, nodeproto.FailureCode(err))
		return
	}
	if len(in.ReusedRoots) > 0 && value.Fault != nil && value.Fault.Code == "E_MIGRATION_TEMPLATE_ROOT_UNAVAILABLE" {
		writeFailure(w, nodeproto.CodeMigrationRootUnavailable)
		return
	}
	if len(in.ReusedPrecopyChunks) > 0 && value.Fault != nil && value.Fault.Code == "E_MIGRATION_PRECOPY_UNAVAILABLE" {
		writeFailure(w, nodeproto.CodeMigrationPrecopyUnavailable)
		return
	}
	if ctx.Err() != nil {
		return
	}
	_ = controller.SetWriteDeadline(time.Now().Add(15 * time.Second))
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(value)
}

func receiveMigrationDirectory(ctx context.Context, route Route, in nodeproto.MigrationStep, spec *wc.DiskClosureImport, body io.Reader, manifest storage.Manifest, parent string) (rt.MigrationReceipt, error) {
	stage, err := os.MkdirTemp(parent, ".migration-")
	if err != nil {
		return rt.MigrationReceipt{}, err
	}
	defer os.RemoveAll(stage)
	destination := filepath.Join(stage, "closure")
	source := migrationBody{reader: body, members: manifest.Members}
	if err := storage.MaterializeClosure(ctx, manifest, source, destination, func(string) error { return migrationBodyEOF(body) }, nil); err != nil {
		return rt.MigrationReceipt{}, rt.ErrInvalid
	}
	directory, err := os.Open(destination)
	if err != nil {
		return rt.MigrationReceipt{}, err
	}
	defer directory.Close()
	return runMigration(ctx, route, in, spec, directory)
}

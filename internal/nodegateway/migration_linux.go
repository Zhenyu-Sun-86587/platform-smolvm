package nodegateway

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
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
	bundle, err := route.LoadManifest()
	if err != nil {
		return rt.MigrationReceipt{}, err
	}
	raw, err := route.Worker.MigrationStep(ctx, migrationWorkerRequest{MigrationStep: in, BundleManifest: bundle, Import: spec}, directory, in.Request.Ticket.ID)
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
	scopedRPC(s, mux, nodeproto.MigrationStepPath, func(ctx context.Context, scope nodeproto.Route, route Route, in nodeproto.MigrationStep) (nodeproto.WorkerResult[rt.MigrationReceipt], error) {
		if err := s.migrationScope(scope, route, in); err != nil {
			return workerResult(rt.MigrationReceipt{}, err)
		}
		return workerResult(runMigration(ctx, route, in, nil, nil))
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
	mux.HandleFunc("POST "+nodeproto.MigrationReceivePath, s.receiveMigration)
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
	controller *http.ResponseController
	body       io.Reader
}

func (r migrationDeadlineReader) Read(buf []byte) (int, error) {
	if err := r.controller.SetReadDeadline(time.Now().Add(45 * time.Second)); err != nil {
		return 0, err
	}
	return r.body.Read(buf)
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
	body := migrationDeadlineReader{controller: controller, body: r.Body}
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
	if request.Step != rt.MigrationPrepareTarget || request.Hold == nil || err != nil ||
		ref.BundleDigest != env.Route.BundleDigest || ref.ReaderID != route.Reader ||
		!nodeproto.ValidDigest(in.WorkerManifestDigest) || rawMember.Digest != in.WorkerManifestDigest {
		writeFailure(w, nodeproto.CodeInvalid)
		return
	}
	stage, err := os.MkdirTemp(filepath.Dir(s.journal.lock.Name()), ".migration-")
	if err != nil {
		writeFailure(w, nodeproto.CodeUnavailable)
		return
	}
	defer os.RemoveAll(stage)
	destination := filepath.Join(stage, "closure")
	verify := func(string) error {
		var extra [1]byte
		if n, err := body.Read(extra[:]); n != 0 || err != io.EOF {
			return storage.ErrInvalid
		}
		return nil
	}
	source := migrationBody{reader: body, members: in.Manifest.Members}
	if err := storage.MaterializeClosure(ctx, in.Manifest, source, destination, verify, nil); err != nil {
		writeFailure(w, nodeproto.CodeInvalid)
		return
	}
	directory, err := os.Open(destination)
	if err != nil {
		writeFailure(w, nodeproto.CodeUnavailable)
		return
	}
	defer directory.Close()
	var details nodeproto.MigrationSourceDetails
	if err := json.Unmarshal(request.Hold.Details, &details); err != nil || len(details.GenerationIDs) == 0 {
		writeFailure(w, nodeproto.CodeInvalid)
		return
	}
	spec := wc.DiskClosureImport{ID: request.Ticket.ID, ClosureDigest: ref.ClosureDigest,
		WorkerManifestDigest: in.WorkerManifestDigest, ReaderID: route.Reader, GenerationIDs: details.GenerationIDs}
	value, err := workerResult(runMigration(ctx, route, in.Step, &spec, directory))
	if err != nil {
		writeFailure(w, nodeproto.FailureCode(err))
		return
	}
	if ctx.Err() != nil {
		return
	}
	_ = controller.SetWriteDeadline(time.Now().Add(15 * time.Second))
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(value)
}

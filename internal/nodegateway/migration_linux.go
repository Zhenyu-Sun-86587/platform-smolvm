package nodegateway

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"os"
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

func runMigration(ctx context.Context, route Route, in nodeproto.MigrationStep, spec *wc.DiskClosureImport, stream *os.File) (rt.MigrationReceipt, error) {
	bundle, err := route.LoadManifest()
	if err != nil {
		return rt.MigrationReceipt{}, err
	}
	id := in.Request.Ticket.ID
	if spec != nil {
		id = spec.ID
	}
	raw, err := route.Worker.MigrationStep(ctx, migrationWorkerRequest{MigrationStep: in, BundleManifest: bundle, Import: spec}, stream, id)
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
			var roots []string
			if len(route.RootGenerations) > 0 && len(route.RootGenerations) <= nodeproto.MigrationRootLimit {
				roots = slices.Sorted(maps.Keys(route.RootGenerations))
			}
			precopyChunks, _ := route.Worker.QueryMigrationPrecopy(probe, in.Request.Ticket.ID)
			cancel()
			if len(roots) > 0 || len(precopyChunks) > 0 {
				reply.Reuse = &nodeproto.MigrationReuseOffer{
					Session:       s.session,
					Roots:         roots,
					PrecopyChunks: precopyChunks,
				}
			}
		}
		return reply, err
	})
	scopedRPC(s, mux, nodeproto.MigrationPermitPath, s.issueMigrationPermit)
	serverRPC(s, mux, nodeproto.MigrationSendPath, s.streams, time.Hour, true, s.sendMigration)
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
	return r.body.Read(buf)
}

func handleMigrationStream[In, Out any](s *Server, w http.ResponseWriter, r *http.Request, timeout time.Duration,
	headerLimit uint32, scopeOf func(In) (nodeproto.MigrationStep, uint32),
	run func(context.Context, nodeproto.Route, Route, In, migrationDeadlineReader) (nodeproto.WorkerResult[Out], string, error)) {
	if r.URL.RawQuery != "" || r.Header.Get("Content-Type") != "application/octet-stream" {
		writeFailure(w, nodeproto.CodeInvalid)
		return
	}
	grant, expiry, err := s.migrationPeer(r)
	if err != nil {
		writeFailure(w, nodeproto.CodeAuthority)
		return
	}
	if !takeSlot(s.storage) {
		writeFailure(w, nodeproto.CodeBusy)
		return
	}
	defer func() { <-s.storage }()
	deadline := time.Now().Add(timeout)
	if expiry.Before(deadline) {
		deadline = expiry
	}
	ctx, cancel := context.WithDeadline(r.Context(), deadline)
	defer cancel()
	controller := http.NewResponseController(w)
	body := migrationDeadlineReader{ctx: ctx, controller: controller, body: r.Body}
	var prefix [4]byte
	if _, err := io.ReadFull(body, prefix[:]); err != nil {
		writeFailure(w, nodeproto.CodeInvalid)
		return
	}
	n := binary.BigEndian.Uint32(prefix[:])
	var input In
	if n == 0 || n > headerLimit {
		writeFailure(w, nodeproto.CodeInvalid)
		return
	}
	raw := make([]byte, n)
	if _, err := io.ReadFull(body, raw); err != nil || decodeJSON(bytes.NewReader(raw), &input) != nil {
		writeFailure(w, nodeproto.CodeInvalid)
		return
	}
	step, round := scopeOf(input)
	if grant.Round != round || grant.Step != migrationStepDigest(step) {
		writeFailure(w, nodeproto.CodeAuthority)
		return
	}
	endpoint := step.Request.Endpoint()
	scope := nodeproto.Route{RuntimeInstanceID: endpoint.RuntimeInstanceID, LocalInstanceID: endpoint.LocalInstanceID, BundleDigest: endpoint.BundleDigest}
	route := s.routes[scope]
	if err := s.migrationScope(scope, route, step); err != nil {
		writeFailure(w, nodeproto.FailureCode(err))
		return
	}
	value, code, err := run(ctx, scope, route, input, body)
	if code != "" {
		writeFailure(w, code)
		return
	}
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

// Select the bytes that must arrive over the stream. The original manifest
// and its reference still go to Worker, which pins and hashes the reused
// objects while validating the complete import.
func migrationStreamManifest(route Route, full storage.Manifest, reused []string) (storage.Manifest, string) {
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
		_, found := stream.Members[name]
		if !found || !nodeproto.ValidID(generation) {
			return storage.Manifest{}, nodeproto.CodeInvalid
		}
		if !route.RootGenerations[generation] {
			return storage.Manifest{}, nodeproto.CodeMigrationRootUnavailable
		}
		delete(stream.Members, name)
	}
	return stream, ""
}

func (s *Server) receiveMigration(w http.ResponseWriter, r *http.Request) {
	handleMigrationStream(s, w, r, time.Hour, nodeproto.MigrationHeaderLimit,
		func(in nodeproto.MigrationReceive[storage.Manifest]) (nodeproto.MigrationStep, uint32) {
			return in.Step, 0
		},
		func(ctx context.Context, scope nodeproto.Route, route Route, in nodeproto.MigrationReceive[storage.Manifest], body migrationDeadlineReader) (nodeproto.WorkerResult[rt.MigrationReceipt], string, error) {
			var none nodeproto.WorkerResult[rt.MigrationReceipt]
			request := in.Step.Request
			ref, err := in.Manifest.Ref()
			rawMember := in.Manifest.Members[storage.WorkerManifestFile]
			warm := request.Step == rt.MigrationPrewarmTarget
			if (!warm && request.Step != rt.MigrationPrepareTarget) || request.Hold == nil || err != nil ||
				(len(in.ReusedRoots) > 0 || len(in.ReusedPrecopyChunks) > 0) && request.Ticket.Mode != rt.MigrationLive ||
				warm && len(in.ReusedPrecopyChunks) > 0 ||
				ref.BundleDigest != scope.BundleDigest || ref.ReaderID != route.Reader ||
				!nodeproto.ValidDigest(in.WorkerManifestDigest) || rawMember.Digest != in.WorkerManifestDigest {
				return none, nodeproto.CodeInvalid, nil
			}
			spec := wc.DiskClosureImport{ID: request.Ticket.ID, ClosureDigest: ref.ClosureDigest,
				WorkerManifestDigest: in.WorkerManifestDigest, ReaderID: route.Reader}
			if warm {
				root, err := migrationTemplateRoot(route, request)
				member := in.Manifest.Members[nodeproto.MigrationRootMember(root.ID)]
				if err != nil || len(in.ReusedRoots) != 0 || len(in.Manifest.Members) != 2 ||
					!slices.Equal(ref.DiskGenerations, []string{root.ID}) ||
					member != (storage.Member{Bytes: root.Bytes, Digest: root.Digest}) {
					return none, nodeproto.CodeInvalid, nil
				}
				spec.ID = nodeproto.MigrationWarmImportID(request.Ticket)
				spec.GenerationIDs = ref.DiskGenerations
			} else {
				var details nodeproto.MigrationSourceDetails
				if err := json.Unmarshal(request.Hold.Details, &details); err != nil || len(details.GenerationIDs) == 0 {
					return none, nodeproto.CodeInvalid, nil
				}
				spec.GenerationIDs = details.GenerationIDs
			}
			stream, fault := migrationStreamManifest(route, in.Manifest, in.ReusedRoots)
			var precopyMembers map[string]string
			if fault == "" && len(in.ReusedPrecopyChunks) > 0 {
				precopyMembers, fault = migrationStreamPrecopy(stream, in.ReusedPrecopyChunks)
			}
			if fault != "" {
				return none, fault, nil
			}
			header, total := migrationStreamHeader(stream, precopyMembers)
			if header == nil {
				return none, nodeproto.CodeInvalid, nil
			}
			receipt, err := receiveMigrationStream(ctx, route, in.Step, &spec, body, header, total)
			value, err := workerResult(receipt, err)
			if err != nil {
				return none, "", err
			}
			if len(in.ReusedRoots) > 0 && value.Fault != nil && value.Fault.Code == "E_MIGRATION_TEMPLATE_ROOT_UNAVAILABLE" {
				return none, nodeproto.CodeMigrationRootUnavailable, nil
			}
			if len(in.ReusedPrecopyChunks) > 0 && value.Fault != nil && value.Fault.Code == "E_MIGRATION_PRECOPY_UNAVAILABLE" {
				return none, nodeproto.CodeMigrationPrecopyUnavailable, nil
			}
			return value, "", nil
		})
}

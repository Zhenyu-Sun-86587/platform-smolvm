package nodegateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"time"

	"sandbox-platform/internal/nodeproto"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/storage"
)

type sourcePrecopyRoundPayload struct {
	migrationWorkerRequest
	Round    uint32 `json:"round"`
	MaxBytes uint64 `json:"max_bytes,omitempty"`
}

func (s *Server) registerMigrationPrecopy(mux *http.ServeMux) {
	mux.HandleFunc("POST "+nodeproto.MigrationPrecopyReceivePath, s.migrationPrecopyReceive)
	scopedRPC(s, mux, nodeproto.MigrationPrecopyAbortPath, func(ctx context.Context, scope nodeproto.Route, route Route, step nodeproto.MigrationStep) (nodeproto.WorkerResult[nodeproto.Empty], error) {
		var none nodeproto.WorkerResult[nodeproto.Empty]
		if err := s.migrationScope(scope, route, step); err != nil {
			return none, err
		}
		if step.Request.Ticket.Mode != rt.MigrationLive || step.Request.Step != rt.MigrationInspectSource {
			return none, rt.ErrInvalid
		}
		bundle, err := route.LoadManifest()
		if err != nil {
			return none, err
		}
		return workerResult(nodeproto.Empty{}, route.Worker.MigrationPrecopyAbort(ctx,
			migrationWorkerRequest{MigrationStep: step, BundleManifest: bundle}))
	})
}

func migrationStreamPrecopy(manifest storage.Manifest, reused []string) (map[string]string, string) {
	if len(reused) > nodeproto.MigrationPrecopyChunkLimit {
		return nil, nodeproto.CodeInvalid
	}
	want := make(map[string]bool, len(reused))
	for i, hash := range reused {
		if !nodeproto.ValidPrecopyChunkHash(hash) || (i > 0 && reused[i-1] >= hash) {
			return nil, nodeproto.CodeInvalid
		}
		want[hash] = true
	}
	matched := make(map[string]bool, len(reused))
	members := make(map[string]string, len(reused))
	for name := range manifest.Members {
		hash, ok := nodeproto.MigrationStatePointChunkHash(name)
		if !ok || !want[hash] {
			continue
		}
		members[name] = hash
		matched[hash] = true
	}
	if len(matched) != len(want) {
		return nil, nodeproto.CodeInvalid
	}
	return members, ""
}

func openMigrationPrecopyRound(ctx context.Context, route Route, in nodeproto.MigrationPrecopyRoundRequest) (io.ReadCloser, error) {
	bundle, err := route.LoadManifest()
	if err != nil {
		return nil, err
	}
	writer, reader, err := migrationPipe()
	if err != nil {
		return nil, err
	}
	_, err = route.Worker.MigrationPrecopyRound(ctx, sourcePrecopyRoundPayload{
		migrationWorkerRequest: migrationWorkerRequest{MigrationStep: in.Step, BundleManifest: bundle},
		Round:                  in.Round, MaxBytes: in.MaxBytes,
	}, writer, in.Step.Request.Ticket.ID)
	writer.Close()
	if err != nil {
		reader.Close()
		return nil, err
	}
	return reader, nil
}

func (s *Server) migrationPrecopyReceive(w http.ResponseWriter, r *http.Request) {
	handleMigrationStream(s, w, r, 2*time.Minute, nodeproto.ControlRequestLimit,
		func(in nodeproto.MigrationPrecopyRoundRequest) (nodeproto.MigrationStep, uint32) {
			return in.Step, in.Round
		},
		func(ctx context.Context, _ nodeproto.Route, route Route, request nodeproto.MigrationPrecopyRoundRequest, body migrationDeadlineReader) (nodeproto.WorkerResult[nodeproto.MigrationPrecopyRoundSummary], string, error) {
			var none nodeproto.WorkerResult[nodeproto.MigrationPrecopyRoundSummary]
			in := request.Step
			if request.Round == 0 || in.Request.Step != rt.MigrationPreflightTarget || in.Request.Ticket.Mode != rt.MigrationLive || in.Request.Decision != nil {
				return none, nodeproto.CodeInvalid, nil
			}
			bundle, err := route.LoadManifest()
			if err != nil {
				return none, "", err
			}
			summary, err := receiveMigrationPipe(ctx, body, func(sink *os.File) (nodeproto.MigrationPrecopyRoundSummary, error) {
				rawOut, err := route.Worker.ReceiveMigrationPrecopy(ctx, sourcePrecopyRoundPayload{
					migrationWorkerRequest: migrationWorkerRequest{MigrationStep: in, BundleManifest: bundle},
					Round:                  request.Round,
				}, sink, in.Request.Ticket.ID)
				var summary nodeproto.MigrationPrecopyRoundSummary
				if err == nil && json.Unmarshal(rawOut, &summary) != nil {
					err = rt.ErrConflict
				}
				return summary, err
			}, func(local io.Writer, body io.Reader) { _, _ = io.Copy(local, body) })
			value, err := workerResult(summary, err)
			return value, "", err
		})
}

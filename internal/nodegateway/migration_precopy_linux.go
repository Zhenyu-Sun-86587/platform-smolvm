package nodegateway

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"time"

	"golang.org/x/sys/unix"
	"sandbox-platform/internal/nodeproto"
	rt "sandbox-platform/internal/runtime"
	"sandbox-platform/internal/storage"
)

type sourcePrecopyRoundPayload struct {
	migrationWorkerRequest
	Round    uint32 `json:"round"`
	MaxBytes uint64 `json:"max_bytes,omitempty"`
}

type precopyAbortPayload struct {
	migrationWorkerRequest
	Side string `json:"side"`
}

func (s *Server) registerMigrationPrecopy(mux *http.ServeMux) {
	mux.HandleFunc("POST "+nodeproto.MigrationPrecopyRoundPath, s.migrationPrecopyRound)
	mux.HandleFunc("POST "+nodeproto.MigrationPrecopyReceivePath, s.migrationPrecopyReceive)
	scopedRPC(s, mux, nodeproto.MigrationPrecopyAbortPath, func(ctx context.Context, scope nodeproto.Route, route Route, in nodeproto.MigrationPrecopyAbortRequest) (nodeproto.WorkerResult[nodeproto.Empty], error) {
		if err := s.migrationScope(scope, route, in.Step); err != nil {
			return nodeproto.WorkerResult[nodeproto.Empty]{}, err
		}
		if in.Step.Request.Ticket.Mode != rt.MigrationLive ||
			(in.Side == "source" && in.Step.Request.Step != rt.MigrationInspectSource) ||
			(in.Side == "target" && in.Step.Request.Step != rt.MigrationPreflightTarget) ||
			(in.Side != "source" && in.Side != "target") {
			return nodeproto.WorkerResult[nodeproto.Empty]{}, rt.ErrInvalid
		}
		bundle, err := route.LoadManifest()
		if err != nil {
			return nodeproto.WorkerResult[nodeproto.Empty]{}, err
		}
		err = route.Worker.MigrationPrecopyAbort(ctx, precopyAbortPayload{
			migrationWorkerRequest: migrationWorkerRequest{MigrationStep: in.Step, BundleManifest: bundle},
			Side:                   in.Side,
		})
		return workerResult(nodeproto.Empty{}, err)
	})
}

func migrationStreamPrecopy(ctx context.Context, route Route, migrationID string, manifest storage.Manifest, reused []string) (map[string]string, string) {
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
	available, err := route.Worker.QueryMigrationPrecopy(ctx, migrationID)
	if err != nil {
		return nil, nodeproto.CodeMigrationPrecopyUnavailable
	}
	matched := make(map[string]bool, len(reused))
	members := make(map[string]string, len(reused))
	for name, item := range manifest.Members {
		hash, ok := nodeproto.MigrationStatePointChunkHash(name)
		if !ok || !want[hash] {
			continue
		}
		digest, present := available[hash]
		if !present || digest != item.Digest {
			return nil, nodeproto.CodeMigrationPrecopyUnavailable
		}
		members[name] = hash
		matched[hash] = true
	}
	if len(matched) != len(want) {
		return nil, nodeproto.CodeInvalid
	}
	return members, ""
}

func (s *Server) migrationPrecopyRound(w http.ResponseWriter, r *http.Request) {
	if r.URL.RawQuery != "" {
		writeFailure(w, nodeproto.CodeInvalid)
		return
	}
	if !takeSlot(s.storage) {
		writeFailure(w, nodeproto.CodeBusy)
		return
	}
	defer func() { <-s.storage }()

	var env nodeproto.Envelope[nodeproto.MigrationPrecopyRoundRequest]
	if err := decodeJSON(http.MaxBytesReader(w, r.Body, nodeproto.ControlRequestLimit), &env); err != nil {
		writeFailure(w, nodeproto.CodeInvalid)
		return
	}
	route, err := s.checkScope(nodeproto.MigrationPrecopyRoundPath, env.Protocol, env.Authority, env.Node, env.Route, true)
	if err == nil {
		err = s.migrationScope(env.Route, route, env.Request.Step)
	}
	if err != nil {
		writeFailure(w, nodeproto.FailureCode(err))
		return
	}
	in := env.Request
	if in.Step.Request.Step != rt.MigrationInspectSource ||
		in.Step.Request.Ticket.Mode != rt.MigrationLive ||
		in.Step.Request.Decision != nil || in.Round == 0 {
		writeFailure(w, nodeproto.CodeInvalid)
		return
	}
	bundle, err := route.LoadManifest()
	if err != nil {
		writeFailure(w, nodeproto.FailureCode(err))
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()

	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		writeFailure(w, nodeproto.CodeUnavailable)
		return
	}
	readerFile := os.NewFile(uintptr(fds[0]), "precopy-src-reader")
	writerFile := os.NewFile(uintptr(fds[1]), "precopy-src-writer")
	readerConn, err := net.FileConn(readerFile)
	_ = readerFile.Close()
	if err != nil {
		_ = writerFile.Close()
		writeFailure(w, nodeproto.CodeUnavailable)
		return
	}
	defer readerConn.Close()

	_, workerErr := route.Worker.MigrationPrecopyRound(ctx, sourcePrecopyRoundPayload{
		migrationWorkerRequest: migrationWorkerRequest{MigrationStep: in.Step, BundleManifest: bundle},
		Round:                  in.Round,
		MaxBytes:               in.MaxBytes,
	}, writerFile, in.Step.Request.Ticket.ID)
	_ = writerFile.Close()
	if workerErr != nil {
		log.Printf("precopy source round=%d migration=%s worker error: %v", in.Round, in.Step.Request.Ticket.ID, workerErr)
		writeFailure(w, nodeproto.FailureCode(workerErr))
		return
	}

	stop := context.AfterFunc(ctx, func() {
		_ = readerConn.SetReadDeadline(time.Now())
		_ = readerConn.Close()
	})
	defer stop()

	controller := http.NewResponseController(w)
	w.Header().Set("Content-Type", "application/octet-stream")
	w.WriteHeader(http.StatusOK)
	_ = controller.Flush()

	buf := make([]byte, 128<<10)
	for ctx.Err() == nil {
		_ = readerConn.SetReadDeadline(time.Now().Add(45 * time.Second))
		n, readErr := readerConn.Read(buf)
		if n > 0 {
			_ = controller.SetWriteDeadline(time.Now().Add(45 * time.Second))
			if _, writeErr := w.Write(buf[:n]); writeErr != nil {
				return
			}
		}
		if readErr != nil {
			return
		}
	}
}

func (s *Server) migrationPrecopyReceive(w http.ResponseWriter, r *http.Request) {
	if r.URL.RawQuery != "" || r.Header.Get("Content-Type") != "application/octet-stream" {
		writeFailure(w, nodeproto.CodeInvalid)
		return
	}
	if !takeSlot(s.storage) {
		writeFailure(w, nodeproto.CodeBusy)
		return
	}
	defer func() { <-s.storage }()

	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	controller := http.NewResponseController(w)
	body := migrationDeadlineReader{ctx: ctx, controller: controller, body: r.Body}

	var prefix [4]byte
	if _, err := io.ReadFull(body, prefix[:]); err != nil {
		writeFailure(w, nodeproto.CodeInvalid)
		return
	}
	n := binary.BigEndian.Uint32(prefix[:])
	if n == 0 || n > nodeproto.ControlRequestLimit {
		writeFailure(w, nodeproto.CodeInvalid)
		return
	}
	raw := make([]byte, n)
	if _, err := io.ReadFull(body, raw); err != nil {
		writeFailure(w, nodeproto.CodeInvalid)
		return
	}
	var env nodeproto.Envelope[nodeproto.MigrationStep]
	if err := json.Unmarshal(raw, &env); err != nil {
		writeFailure(w, nodeproto.CodeInvalid)
		return
	}
	in := env.Request
	route, err := s.checkScope(nodeproto.MigrationPrecopyReceivePath, env.Protocol, env.Authority, env.Node, env.Route, true)
	if err == nil {
		err = s.migrationScope(env.Route, route, in)
	}
	if err != nil {
		writeFailure(w, nodeproto.FailureCode(err))
		return
	}
	if in.Request.Step != rt.MigrationPreflightTarget ||
		in.Request.Ticket.Mode != rt.MigrationLive ||
		in.Request.Decision != nil {
		writeFailure(w, nodeproto.CodeInvalid)
		return
	}
	bundle, err := route.LoadManifest()
	if err != nil {
		writeFailure(w, nodeproto.FailureCode(err))
		return
	}

	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		writeFailure(w, nodeproto.CodeUnavailable)
		return
	}
	sink := os.NewFile(uintptr(fds[0]), "precopy-dst-reader")
	defer sink.Close()
	writerFile := os.NewFile(uintptr(fds[1]), "precopy-dst-writer")
	local, err := net.FileConn(writerFile)
	_ = writerFile.Close()
	if err != nil {
		writeFailure(w, nodeproto.CodeUnavailable)
		return
	}
	defer local.Close()

	pump, cancelPump := context.WithCancel(ctx)
	defer cancelPump()
	body.ctx = pump
	pumped := make(chan struct{})
	stopPump := func() {
		cancelPump()
		select {
		case <-pumped:
		default:
			_ = local.Close()
			_ = body.controller.SetReadDeadline(time.Now())
		}
	}
	stop := context.AfterFunc(ctx, stopPump)
	defer stop()

	type result struct {
		summary nodeproto.MigrationPrecopyRoundSummary
		err     error
	}
	completed := make(chan result, 1)
	go func() {
		rawOut, err := route.Worker.ReceiveMigrationPrecopy(ctx, migrationWorkerRequest{
			MigrationStep:  in,
			BundleManifest: bundle,
		}, sink, in.Request.Ticket.ID)
		stopPump()
		var summary nodeproto.MigrationPrecopyRoundSummary
		if err == nil {
			if uErr := json.Unmarshal(rawOut, &summary); uErr != nil {
				err = rt.ErrConflict
			}
		}
		completed <- result{summary, err}
	}()

	func() {
		defer local.Close()
		defer close(pumped)
		_, _ = io.Copy(local, body)
	}()

	res := <-completed
	value, err := workerResult(res.summary, res.err)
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

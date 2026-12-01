package nodegateway

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"os"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"
	"sandbox-platform/internal/nodeproto"
	rt "sandbox-platform/internal/runtime"
	wc "sandbox-platform/internal/runtime/workerclient"
	"sandbox-platform/internal/storage"
)

func migrationBodyEOF(body io.Reader) error {
	var extra [1]byte
	if n, err := body.Read(extra[:]); n != 0 || err != io.EOF {
		return storage.ErrInvalid
	}
	return nil
}

// The Controller already sends members in name order; the local frame
// carries the same lengths and digests without changing the remote protocol.
func migrationStreamHeader(manifest storage.Manifest, precopy map[string]string) ([]byte, int64) {
	type member struct {
		Name string `json:"name"`
		storage.Member
		PrecopyHash string `json:"precopy_hash,omitempty"`
	}
	members := make([]member, 0, len(manifest.Members))
	var total int64
	for name, item := range manifest.Members {
		precopyHash := precopy[name]
		members = append(members, member{Name: name, Member: item, PrecopyHash: precopyHash})
		if precopyHash == "" {
			total += item.Bytes
		}
	}
	slices.SortFunc(members, func(a, b member) int {
		return strings.Compare(a.Name, b.Name)
	})
	header, err := json.Marshal(members)
	if err != nil || len(header) > nodeproto.MigrationHeaderLimit {
		return nil, 0
	}
	return append(binary.BigEndian.AppendUint32(nil, uint32(len(header))), header...), total
}

func migrationPipe() (*os.File, net.Conn, error) {
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, nil, err
	}
	worker := os.NewFile(uintptr(fds[0]), "migration-worker")
	node := os.NewFile(uintptr(fds[1]), "migration-node")
	connection, err := net.FileConn(node)
	_ = node.Close()
	if err != nil {
		_ = worker.Close()
		return nil, nil, err
	}
	return worker, connection, nil
}

func receiveMigrationPipe[T any](ctx context.Context, body migrationDeadlineReader, receive func(*os.File) (T, error), transfer func(io.Writer, io.Reader)) (T, error) {
	sink, local, err := migrationPipe()
	if err != nil {
		var empty T
		return empty, err
	}
	defer sink.Close()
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
		value T
		err   error
	}
	completed := make(chan result, 1)
	go func() {
		value, err := receive(sink)
		stopPump()
		completed <- result{value, err}
	}()
	func() {
		defer local.Close()
		defer close(pumped)
		transfer(local, body)
	}()
	value := <-completed
	return value.value, value.err
}

func receiveMigrationStream(ctx context.Context, route Route, in nodeproto.MigrationStep, spec *wc.DiskClosureImport, body migrationDeadlineReader, header []byte, total int64) (rt.MigrationReceipt, error) {
	return receiveMigrationPipe(ctx, body, func(sink *os.File) (rt.MigrationReceipt, error) {
		return runMigration(ctx, route, in, spec, sink)
	}, func(local io.Writer, body io.Reader) {
		if _, err := local.Write(header); err != nil {
			return
		}
		if _, err := io.CopyN(local, body, total); err != nil || migrationBodyEOF(body) != nil {
			return
		}
		// A clean remote EOF is distinct from a disconnect after the last
		// member. The Worker requires this local end marker and socket EOF.
		_, _ = local.Write([]byte{0xa5})
	})
}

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
		Name        string `json:"name"`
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

func receiveMigrationStream(ctx context.Context, route Route, in nodeproto.MigrationStep, spec *wc.DiskClosureImport, body migrationDeadlineReader, header []byte, total int64) (rt.MigrationReceipt, error) {
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return rt.MigrationReceipt{}, err
	}
	sink := os.NewFile(uintptr(fds[0]), "migration-reader")
	defer sink.Close()
	writer := os.NewFile(uintptr(fds[1]), "migration-writer")
	local, err := net.FileConn(writer)
	_ = writer.Close()
	if err != nil {
		return rt.MigrationReceipt{}, err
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
		receipt rt.MigrationReceipt
		err     error
	}
	completed := make(chan result, 1)
	go func() {
		receipt, err := runMigrationWithClosure(ctx, route, in, spec, sink, true)
		stopPump()
		completed <- result{receipt, err}
	}()
	func() {
		defer local.Close()
		defer close(pumped)
		if _, err := local.Write(header); err != nil {
			return
		}
		if _, err := io.CopyN(local, body, total); err != nil || migrationBodyEOF(body) != nil {
			return
		}
		// A clean remote EOF is distinct from a disconnect after the last
		// member. The Worker requires this local end marker and socket EOF.
		_, _ = local.Write([]byte{0xa5})
	}()
	value := <-completed
	return value.receipt, value.err
}

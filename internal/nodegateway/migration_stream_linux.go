package nodegateway

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"log"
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

type migrationMember struct {
	Name string `json:"name"`
	storage.Member
	PrecopyHash string `json:"precopy_hash,omitempty"`
}

func migrationMembers(operation string, rootsOffered, precopied []string, manifest storage.Manifest) []migrationMember {
	roots := make(map[string]bool)
	if len(rootsOffered) <= nodeproto.MigrationRootLimit {
		for _, id := range rootsOffered {
			if nodeproto.ValidID(id) {
				roots[nodeproto.MigrationRootMember(id)] = true
			}
		}
	}
	cached := make(map[string]bool, len(precopied))
	for _, hash := range precopied {
		cached[hash] = true
	}

	members := make([]migrationMember, 0, len(manifest.Members))
	var omitted, chunks int
	var saved int64
	for name, value := range manifest.Members {
		if roots[name] {
			omitted++
			continue
		}
		item := migrationMember{Name: name, Member: value}
		if hash, ok := nodeproto.MigrationStatePointChunkHash(name); ok && cached[hash] {
			item.PrecopyHash = hash
			chunks++
			saved += value.Bytes
		}
		members = append(members, item)
	}
	if chunks > 0 {
		log.Printf("migration %s final transfer: reused_precopy_chunks=%d saved_wire_bytes=%d reused_roots=%d", operation, chunks, saved, omitted)
	}
	slices.SortFunc(members, func(a, b migrationMember) int { return strings.Compare(a.Name, b.Name) })
	return members
}

func migrationStreamHeader(members []migrationMember) []byte {
	header, err := json.Marshal(members)
	if err != nil || len(header) > nodeproto.MigrationHeaderLimit {
		return nil
	}
	return append(binary.BigEndian.AppendUint32(nil, uint32(len(header))), header...)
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

func receiveMigrationStream(ctx context.Context, route Route, in nodeproto.MigrationStep, spec *wc.DiskClosureImport, body migrationDeadlineReader) (rt.MigrationReceipt, error) {
	return receiveMigrationPipe(ctx, body, func(sink *os.File) (rt.MigrationReceipt, error) {
		return runMigration(ctx, route, in, spec, sink)
	}, func(local io.Writer, body io.Reader) {
		// The Worker requires an end marker after a clean HTTP body EOF.
		if _, err := io.Copy(local, body); err == nil {
			_, _ = local.Write([]byte{0xa5})
		}
	})
}

package nodegateway

import (
	"context"
	"io"
	"net"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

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

func receiveMigrationPipe[T any](ctx context.Context, body migrationDeadlineReader, receive func(*os.File) (T, error)) (T, error) {
	sink, local, err := migrationPipe()
	if err != nil {
		var empty T
		return empty, err
	}
	defer sink.Close()
	defer local.Close()
	pump, cancel := context.WithCancel(ctx)
	body.ctx = pump
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer local.Close()
		_, _ = io.Copy(local, body)
	}()
	result, err := receive(sink)
	cancel()
	local.Close()
	_ = body.controller.SetReadDeadline(time.Now())
	<-done
	return result, err
}

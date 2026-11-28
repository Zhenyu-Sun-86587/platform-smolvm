package storage

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
)

const bucketReadMagic = "SMOLBR1\x00"

// ListenBucketBase starts a read-only broker bound to one verified base. Each
// Worker attachment opens a fresh connection. The caller supplies a private
// local socket directory and a context that outlives provisioning.
func (p *Provider) ListenBucketBase(ctx context.Context, base *VerifiedBucketBase, socketPath, cacheDir string) (*net.UnixListener, error) {
	if base == nil || !filepath.IsAbs(socketPath) || filepath.Clean(socketPath) != socketPath {
		return nil, ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	parent, err := os.Lstat(filepath.Dir(socketPath))
	if err != nil {
		return nil, err
	}
	owner, ok := parent.Sys().(*syscall.Stat_t)
	if !ok || !parent.IsDir() || parent.Mode().Perm()&0077 != 0 || owner.Uid != uint32(os.Geteuid()) {
		return nil, ErrInvalid
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: socketPath, Net: "unix"})
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(socketPath, 0600); err != nil {
		_ = listener.Close()
		return nil, err
	}
	go func() {
		defer listener.Close()
		stop := context.AfterFunc(ctx, func() { _ = listener.Close() })
		defer stop()
		for {
			stream, err := listener.AcceptUnix()
			if err != nil {
				return
			}
			go p.serveBucketRange(ctx, stream, base, cacheDir)
		}
	}()
	return listener, nil
}

func (p *Provider) serveBucketRange(ctx context.Context, stream net.Conn, base *VerifiedBucketBase, cacheDir string) {
	defer stream.Close()
	stop := context.AfterFunc(ctx, func() { _ = stream.Close() })
	defer stop()
	var request [20]byte
	for {
		if _, err := io.ReadFull(stream, request[:]); err != nil || string(request[:8]) != bucketReadMagic {
			return
		}
		offset := binary.BigEndian.Uint64(request[8:16])
		length := binary.BigEndian.Uint32(request[16:20])
		data, err := p.bucketRange(ctx, base, offset, length, cacheDir)
		var header [8]byte
		if err != nil {
			code := unix.EIO
			if errors.Is(err, ErrRange) {
				code = unix.EINVAL
			}
			binary.BigEndian.PutUint32(header[:], ^uint32(0))
			binary.BigEndian.PutUint32(header[4:], uint32(code))
			if _, err := io.Copy(stream, bytes.NewReader(header[:])); err != nil {
				return
			}
			continue
		}
		binary.BigEndian.PutUint32(header[:], uint32(len(data)))
		if _, err := io.Copy(stream, io.MultiReader(bytes.NewReader(header[:4]), bytes.NewReader(data))); err != nil {
			return
		}
	}
}

func (p *Provider) bucketRange(ctx context.Context, base *VerifiedBucketBase, offset uint64, length uint32, cacheDir string) ([]byte, error) {
	size := uint64(base.Size())
	if offset > size || uint64(length) > size-offset || length > maxVerifiedSpan {
		return nil, ErrRange
	}
	output := make([]byte, 0, length)
	end := offset + uint64(length)
	for offset < end {
		index := offset / BucketChunkBytes
		chunk, err := p.readBucketChunk(ctx, base, index, cacheDir)
		if err != nil {
			return nil, err
		}
		start := offset % BucketChunkBytes
		count := min(end-offset, uint64(len(chunk))-start)
		output = append(output, chunk[start:start+count]...)
		offset += count
	}
	return output, nil
}

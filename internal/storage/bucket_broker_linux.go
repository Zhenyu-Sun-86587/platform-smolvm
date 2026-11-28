package storage

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"

	"golang.org/x/sys/unix"
)

const bucketReadMagic = "SMOLBR1\x00"

// OpenBucketRangeFD starts a read-only block range broker bound to the
// verified base. The context controls the lifetime of the broker and should
// outlive the provisioning request. The caller owns the returned descriptor.
func (p *Provider) OpenBucketRangeFD(ctx context.Context, base *VerifiedBucketBase, cacheDir string) (*os.File, error) {
	if base == nil {
		return nil, ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	server := os.NewFile(uintptr(fds[0]), "bucket-range-broker")
	client := os.NewFile(uintptr(fds[1]), "bucket-range-client")
	conn, err := net.FileConn(server)
	_ = server.Close()
	if err != nil {
		_ = client.Close()
		return nil, err
	}
	go p.serveBucketRange(ctx, conn, base, cacheDir)
	return client, nil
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

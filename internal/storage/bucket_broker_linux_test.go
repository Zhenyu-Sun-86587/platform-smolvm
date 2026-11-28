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
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestBucketBaseRangeCacheAndSiloOutage(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	provider, silo := startSilo(t)
	source := t.TempDir()
	const generation = "disk-cut"
	const name = "blocks/" + generation + "/data"
	image := make([]byte, BucketChunkBytes+13)
	for index := range image {
		image[index] = byte(index % 251)
	}
	path := filepath.Join(source, name)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, image, 0600); err != nil {
		t.Fatal(err)
	}
	object := Member{Bytes: int64(len(image)), Digest: digest(image)}
	manifest, err := NewManifest(digest([]byte("bundle")), "reader:fixture", []string{generation}, map[string]Member{name: object})
	if err != nil {
		t.Fatal(err)
	}
	committed, err := provider.UploadClosure(ctx, manifest, DirectorySource(source), nil)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := provider.PublishBucketBase(ctx, committed.Ref, generation)
	if err != nil {
		t.Fatal(err)
	}
	base, err := provider.OpenBucketBase(ctx, ref)
	if err != nil || base.Ref() != ref || base.Size() != int64(len(image)) {
		t.Fatalf("open committed Bucket base: %+v %v", base, err)
	}
	setRangeState := func(unavailable, wrongTotal bool) {
		t.Helper()
		silo.mu.Lock()
		defer silo.mu.Unlock()
		silo.failRange = unavailable
		silo.wrongRange = wrongTotal
	}
	setRangeState(false, true)
	if chunk, err := provider.ReadBucketChunk(ctx, base, 0); chunk != nil || !errors.Is(err, ErrDigest) {
		t.Fatalf("mismatched Content-Range returned %d bytes and %v", len(chunk), err)
	}
	setRangeState(true, false)
	if chunk, err := provider.ReadBucketChunk(ctx, base, 1); chunk != nil || !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Silo outage returned %d bytes and %v", len(chunk), err)
	}
	setRangeState(false, false)

	cache := t.TempDir()
	socketDir := t.TempDir()
	if err := os.Chmod(socketDir, 0700); err != nil {
		t.Fatal(err)
	}
	socketPath := filepath.Join(socketDir, "base.sock")
	listener, err := provider.ListenBucketBase(ctx, base, socketPath, cache)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	connection, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: socketPath, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	if err := connection.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	const readStart = BucketChunkBytes - 12
	const readEnd = BucketChunkBytes + 13
	read := func() ([]byte, error) {
		t.Helper()
		var request [20]byte
		copy(request[:8], bucketReadMagic)
		binary.BigEndian.PutUint64(request[8:16], readStart)
		binary.BigEndian.PutUint32(request[16:20], readEnd-readStart)
		if _, err := connection.Write(request[:]); err != nil {
			return nil, err
		}
		var response [4]byte
		if _, err := io.ReadFull(connection, response[:]); err != nil {
			return nil, err
		}
		length := binary.BigEndian.Uint32(response[:])
		if length == ^uint32(0) {
			if _, err := io.ReadFull(connection, response[:]); err != nil {
				return nil, err
			}
			return nil, unix.Errno(binary.BigEndian.Uint32(response[:]))
		}
		if length != readEnd-readStart {
			t.Fatalf("unexpected broker response length %d", length)
		}
		result := make([]byte, length)
		_, err := io.ReadFull(connection, result)
		return result, err
	}
	if result, err := read(); err != nil || !bytes.Equal(result, image[readStart:readEnd]) {
		t.Fatalf("remote cross-chunk read: %x %v", result, err)
	}
	setRangeState(true, false)
	if result, err := read(); err != nil || !bytes.Equal(result, image[readStart:readEnd]) {
		t.Fatalf("cached cross-chunk read: %x %v", result, err)
	}
	entries, err := os.ReadDir(cache)
	if err != nil || len(entries) != 2 {
		t.Fatalf("expected two disposable cache chunks, got %v %v", entries, err)
	}
	for _, entry := range entries {
		if err := os.Remove(filepath.Join(cache, entry.Name())); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := read(); !errors.Is(err, unix.EIO) {
		t.Fatalf("uncached range while offline: %v", err)
	}
	setRangeState(false, false)
	if result, err := read(); err != nil || !bytes.Equal(result, image[readStart:readEnd]) {
		t.Fatalf("recreated cache from committed data: %x %v", result, err)
	}

	silo.mu.Lock()
	silo.objects[objectKey(object.Digest)][readEnd-1] ^= 1
	silo.mu.Unlock()
	if result, err := provider.ReadBucketChunk(ctx, base, 1); result != nil || !errors.Is(err, ErrDigest) {
		t.Fatalf("modified remote range returned %x %v", result, err)
	}
}

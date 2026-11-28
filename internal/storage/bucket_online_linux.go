package storage

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"sandbox-platform/internal/runtime/workerclient"
)

// BucketWorker is one enrolled local Bundle whose Worker owns the block files.
type BucketWorker struct {
	Client       workerclient.Client
	Reader       string
	LoadManifest func() (json.RawMessage, error)
}

type bucketCommand struct {
	Method      string        `json:"method"`
	Bundle      string        `json:"bundle_digest,omitempty"`
	Attempt     string        `json:"attempt_id,omitempty"`
	Generations []string      `json:"generation_ids,omitempty"`
	Indexed     []string      `json:"indexed,omitempty"`
	Base        BucketBaseRef `json:"base,omitempty"`
}

type bucketReply struct {
	OK     bool          `json:"ok"`
	Error  string        `json:"error,omitempty"`
	Commit *Commit       `json:"commit,omitempty"`
	Bases  []bucketIndex `json:"bases,omitempty"`
}

type bucketIndex struct {
	BucketBaseRef
	MemberDigest string `json:"member_digest"`
	MemberBytes  int64  `json:"member_bytes"`
}

type bucketManager struct {
	provider  *Provider
	cache     string
	workers   map[string]BucketWorker
	lock      sync.RWMutex
	bases     map[BucketBaseRef]*VerifiedBucketBase
	transfers chan struct{}
}

// ListenBucketManager ties the privileged range/upload broker to the lifetime
// of the Node or local platform. Only the Worker administrator can connect.
func ListenBucketManager(ctx context.Context, provider *Provider, socketPath, cacheDir string, workers map[string]BucketWorker) (*net.UnixListener, error) {
	if provider == nil || len(workers) == 0 || !absolutePrivatePath(socketPath) || !absolutePrivatePath(cacheDir) || socketPath == cacheDir {
		return nil, ErrInvalid
	}
	if err := privateBucketDirectory(filepath.Dir(socketPath)); err != nil {
		return nil, err
	}
	if err := os.Mkdir(cacheDir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	if err := privateBucketDirectory(cacheDir); err != nil {
		return nil, err
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: socketPath, Net: "unix"})
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(socketPath, 0600); err != nil {
		listener.Close()
		return nil, err
	}
	manager := &bucketManager{provider: provider, cache: cacheDir, workers: workers, bases: make(map[BucketBaseRef]*VerifiedBucketBase), transfers: make(chan struct{}, 2)}
	go func() {
		defer listener.Close()
		stop := context.AfterFunc(ctx, func() { _ = listener.Close() })
		defer stop()
		for {
			stream, err := listener.AcceptUnix()
			if err != nil {
				return
			}
			go manager.serve(ctx, stream)
		}
	}()
	return listener, nil
}

func absolutePrivatePath(path string) bool {
	return filepath.IsAbs(path) && filepath.Clean(path) == path && path != "/"
}

func privateBucketDirectory(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm() != 0700 {
		return ErrInvalid
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil || resolved != path {
		return ErrInvalid
	}
	return nil
}

func (m *bucketManager) serve(ctx context.Context, stream *net.UnixConn) {
	defer stream.Close()
	stop := context.AfterFunc(ctx, func() { _ = stream.Close() })
	defer stop()
	_ = stream.SetReadDeadline(time.Now().Add(5 * time.Second))
	command, err := bufio.NewReader(io.LimitReader(stream, 256<<10)).ReadBytes('\n')
	if err != nil {
		return
	}
	var request bucketCommand
	if err := json.Unmarshal(command, &request); err != nil {
		return
	}
	_ = stream.SetReadDeadline(time.Time{})
	send := json.NewEncoder(stream).Encode
	switch request.Method {
	case "ready":
		_ = send(bucketReply{OK: true})
	case "read":
		base, err := m.openBase(ctx, request.Base)
		if err != nil {
			_ = send(bucketReply{Error: "immutable Bucket index unavailable"})
			return
		}
		if err := send(bucketReply{OK: true}); err == nil {
			m.provider.serveBucketRange(ctx, stream, base, m.cache)
		}
	case "commit":
		if !validID(request.Attempt) || len(request.Generations) == 0 || len(request.Generations) > 1024 {
			_ = send(bucketReply{Error: "invalid immutable Bucket closure selection"})
			return
		}
		transfer, cancel := context.WithTimeout(ctx, 30*time.Minute)
		defer cancel()
		// A discarded or timed out Worker request should release network and
		// file handles and leave the original pin available to the next retry.
		go func() { _, _ = io.Copy(io.Discard, stream); cancel() }()
		select {
		case m.transfers <- struct{}{}:
			defer func() { <-m.transfers }()
		case <-transfer.Done():
			return
		}
		reply, err := m.commit(transfer, request)
		if err != nil {
			_ = send(bucketReply{Error: "immutable Bucket closure could not be committed"})
			return
		}
		_ = send(reply)
	}
}

func (m *bucketManager) openBase(ctx context.Context, ref BucketBaseRef) (*VerifiedBucketBase, error) {
	m.lock.RLock()
	base := m.bases[ref]
	m.lock.RUnlock()
	if base != nil {
		return base, nil
	}
	read, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	base, err := m.provider.OpenBucketBase(read, ref)
	if err != nil {
		return nil, err
	}
	m.lock.Lock()
	m.bases[ref] = base
	m.lock.Unlock()
	return base, nil
}

func (m *bucketManager) commit(ctx context.Context, in bucketCommand) (bucketReply, error) {
	worker, ok := m.workers[in.Bundle]
	if !ok || worker.LoadManifest == nil {
		return bucketReply{}, ErrIncompatible
	}
	manifest, err := worker.LoadManifest()
	if err != nil {
		return bucketReply{}, err
	}
	pin, err := PinClosure(ctx, worker.Client, workerclient.BackupSelection{
		ID: in.Attempt, Reader: worker.Reader, Generations: in.Generations, BundleManifest: manifest,
	}, in.Bundle)
	if err != nil {
		return bucketReply{}, err
	}
	commit, err := m.provider.UploadClosure(ctx, pin.Manifest, pin, nil)
	if err != nil {
		return bucketReply{}, err
	}
	reply := bucketReply{OK: true, Commit: &commit, Bases: make([]bucketIndex, 0)}
	for name, member := range pin.Manifest.Members {
		if name == WorkerManifestFile {
			continue
		}
		generation, ok := strings.CutPrefix(name, "blocks/")
		generation, suffix := strings.CutSuffix(generation, "/data")
		if !ok || !suffix || !validID(generation) {
			return bucketReply{}, ErrInvalid
		}
		if slices.Contains(in.Indexed, generation) {
			continue
		}
		ref, err := m.provider.PublishBucketBase(ctx, commit.Ref, generation)
		if err != nil {
			return bucketReply{}, err
		}
		base, err := m.openBase(ctx, ref)
		if err != nil || base.Member() != member {
			return bucketReply{}, errors.Join(err, ErrDigest)
		}
		reply.Bases = append(reply.Bases, bucketIndex{BucketBaseRef: ref, MemberDigest: member.Digest, MemberBytes: member.Bytes})
	}
	return reply, nil
}

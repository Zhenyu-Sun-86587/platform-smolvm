package storage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// Backend stores a scoped set of immutable objects. PutIfAbsent must never
// replace an existing key and returns ErrConflict when a key already exists.
type Backend interface {
	PutIfAbsent(context.Context, string, io.Reader, int64, string) error
	Open(context.Context, string) (io.ReadCloser, int64, error)
}

type Source interface {
	OpenMember(context.Context, string) (io.ReadCloser, error)
}

type Commit struct {
	Ref
	RemoteCommittedAt time.Time `json:"remote_committed_at"`
}

// Progress reports bytes reconciled during the current transfer. A retry can
// reconcile already verified objects and cumulative bytes can jump forward.
type Progress func(bytes int64) error

type Provider struct {
	backend  Backend
	stageDir string
}

func NewProvider(backend Backend) *Provider {
	return &Provider{backend: backend}
}

func (p *Provider) UploadClosure(ctx context.Context, manifest Manifest, source Source, progress Progress) (Commit, error) {
	raw, err := manifest.encode()
	if err != nil {
		return Commit{}, err
	}
	ref := manifest.reference(digest(raw))
	var total int64
	for _, name := range memberNames(manifest) {
		member := manifest.Members[name]
		key := objectKey(member.Digest)
		// A retry or another closure can already own this content object.
		err := p.verifyObject(ctx, key, member, io.Discard)
		if errors.Is(err, ErrMissing) {
			err = p.uploadMember(ctx, key, name, member, source)
		}
		if err != nil {
			return Commit{}, fmt.Errorf("transfer member %q: %w", name, err)
		}
		total += member.Bytes
		if progress != nil {
			if err := progress(total); err != nil {
				return Commit{}, err
			}
		}
	}
	// The remote commit marker is immutable and is uploaded only once all
	// member bytes have been read back and verified.
	if err := ctx.Err(); err != nil {
		return Commit{}, err
	}
	marker := Member{Bytes: int64(len(raw)), Digest: ref.ClosureDigest}
	if err := p.putVerified(ctx, manifestKey(ref.ClosureDigest), marker, bytes.NewReader(raw)); err != nil {
		return Commit{}, fmt.Errorf("transfer manifest: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return Commit{}, err
	}
	return Commit{Ref: ref, RemoteCommittedAt: time.Now().UTC()}, nil
}

func (p *Provider) uploadMember(ctx context.Context, key, name string, member Member, source Source) error {
	if pinned, ok := source.(*PinnedClosure); ok && name != WorkerManifestFile {
		// The Worker keeps this immutable member pinned for the whole
		// transfer. Reuse the verified descriptor without spooling a full disk.
		in, err := pinned.OpenMember(ctx, name)
		if err != nil {
			return err
		}
		defer in.Close()
		if file, ok := in.(*os.File); ok {
			if err := copyVerified(ctx, io.Discard, file, member); err != nil {
				return err
			}
			if _, err := file.Seek(0, io.SeekStart); err != nil {
				return err
			}
			return p.putVerified(ctx, key, member, file)
		}
	}
	file, err := os.CreateTemp(p.stageDir, ".closure-upload-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	defer file.Close()
	in, err := source.OpenMember(ctx, name)
	if err != nil {
		return err
	}
	err = copyVerified(ctx, file, in, member)
	if err := errors.Join(err, in.Close()); err != nil {
		return err
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	return p.putVerified(ctx, key, member, file)
}

func (p *Provider) putVerified(ctx context.Context, key string, member Member, in io.Reader) error {
	err := p.backend.PutIfAbsent(ctx, key, in, member.Bytes, member.Digest)
	if err != nil && !errors.Is(err, ErrConflict) {
		return err
	}
	verify := p.verifyObject(ctx, key, member, io.Discard)
	if errors.Is(err, ErrConflict) && verify != nil {
		return errors.Join(ErrConflict, verify)
	}
	return verify
}

func (p *Provider) readManifest(ctx context.Context, expected Ref) (Manifest, error) {
	if !validDigest(expected.ClosureDigest) {
		return Manifest{}, ErrInvalid
	}
	in, size, err := p.backend.Open(ctx, manifestKey(expected.ClosureDigest))
	if err != nil {
		return Manifest{}, err
	}
	defer in.Close()
	if size < 1 || size > manifestLimit {
		return Manifest{}, fmt.Errorf("%w: manifest length", ErrDigest)
	}
	var raw bytes.Buffer
	if err := copyVerified(ctx, &raw, in, Member{size, expected.ClosureDigest}); err != nil {
		return Manifest{}, err
	}
	return decodeManifest(raw.Bytes(), expected)
}

// EnsureLocal stages and verifies a copy before publishing it at destination.
// verify can enforce a local reader or signature check on the complete stage.
func (p *Provider) EnsureLocal(ctx context.Context, ref Ref, destination string, verify func(string) error, progress Progress) (Manifest, error) {
	manifest, err := p.readManifest(ctx, ref)
	if err != nil {
		return Manifest{}, err
	}
	err = materializeClosure(ctx, manifest, destination, verify, progress, func(name string, member Member, out io.Writer) error {
		return p.verifyObject(ctx, objectKey(member.Digest), member, out)
	})
	return manifest, err
}

// MaterializeClosure stages a pinned closure directly from its source. It
// verifies every member before publishing the directory. A retry verifies and
// reuses an existing destination, and a conflict preserves the prior copy.
func MaterializeClosure(ctx context.Context, manifest Manifest, source Source, destination string, verify func(string) error, progress Progress) error {
	if _, err := manifest.Ref(); err != nil {
		return err
	}
	return materializeClosure(ctx, manifest, destination, verify, progress, func(name string, member Member, out io.Writer) error {
		in, err := source.OpenMember(ctx, name)
		if err != nil {
			return err
		}
		return errors.Join(copyVerified(ctx, out, in, member), in.Close())
	})
}

func materializeClosure(ctx context.Context, manifest Manifest, destination string, verify func(string) error, progress Progress, copyMember func(string, Member, io.Writer) error) error {
	if destination == "" {
		return ErrInvalid
	}
	destination = filepath.Clean(destination)
	parent := filepath.Dir(destination)
	if _, err := os.Lstat(destination); err == nil {
		return verifyLocal(ctx, destination, manifest, verify, progress)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	stage, err := os.MkdirTemp(parent, ".closure-download-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	var total int64
	for _, name := range memberNames(manifest) {
		path := filepath.Join(stage, name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return err
		}
		out, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0400)
		if err != nil {
			return err
		}
		member := manifest.Members[name]
		var destination io.Writer = out
		isBlock := strings.HasPrefix(name, "blocks/")
		if isBlock {
			destination = sparseClosureFile{out}
		}
		err = copyMember(name, member, destination)
		if err == nil && isBlock {
			err = out.Truncate(member.Bytes)
		}
		if err == nil {
			err = out.Sync()
		}
		if err := errors.Join(err, out.Close()); err != nil {
			return fmt.Errorf("retrieve member %q: %w", name, err)
		}
		total += member.Bytes
		if progress != nil {
			if err := progress(total); err != nil {
				return err
			}
		}
	}
	if verify != nil {
		if err := verify(stage); err != nil {
			return err
		}
	}
	if err := syncDirectories(stage); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	err = publishDirectory(stage, destination)
	if errors.Is(err, os.ErrExist) {
		return verifyLocal(ctx, destination, manifest, verify, nil)
	}
	if err != nil {
		return err
	}
	return syncDirectory(parent)
}

type sparseClosureFile struct{ *os.File }

func (file sparseClosureFile) Write(data []byte) (int, error) {
	for _, value := range data {
		if value != 0 {
			return file.File.Write(data)
		}
	}
	if _, err := file.Seek(int64(len(data)), io.SeekCurrent); err != nil {
		return 0, err
	}
	return len(data), nil
}

func verifyLocal(ctx context.Context, destination string, manifest Manifest, verify func(string) error, progress Progress) error {
	var total int64
	for _, name := range memberNames(manifest) {
		in, err := DirectorySource(destination).OpenMember(ctx, name)
		if err != nil {
			return errors.Join(ErrConflict, err)
		}
		member := manifest.Members[name]
		err = copyVerified(ctx, io.Discard, in, member)
		if err := errors.Join(err, in.Close()); err != nil {
			return errors.Join(ErrConflict, err)
		}
		total += member.Bytes
		if progress != nil {
			if err := progress(total); err != nil {
				return err
			}
		}
	}
	if verify != nil {
		if err := verify(destination); err != nil {
			return errors.Join(ErrConflict, err)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return syncDirectory(filepath.Dir(destination))
}

// ReadObjectRange authenticates the entire immutable member and only retains
// the requested span. A failed or interrupted validation returns no bytes.
func (p *Provider) ReadObjectRange(ctx context.Context, ref Ref, name string, offset, length int64) (io.ReadCloser, error) {
	manifest, err := p.readManifest(ctx, ref)
	if err != nil {
		return nil, err
	}
	member, ok := manifest.Members[name]
	if !ok {
		return nil, ErrMissing
	}
	if offset < 0 || length < 0 || offset > member.Bytes || length > member.Bytes-offset {
		return nil, ErrRange
	}
	out, err := os.CreateTemp(p.stageDir, ".closure-range-")
	if err != nil {
		return nil, err
	}
	if err := os.Remove(out.Name()); err != nil {
		out.Close()
		return nil, err
	}
	span := &spanWriter{out: out, start: offset, end: offset + length}
	if err := p.verifyObject(ctx, objectKey(member.Digest), member, span); err != nil {
		out.Close()
		return nil, err
	}
	if _, err := out.Seek(0, io.SeekStart); err != nil {
		out.Close()
		return nil, err
	}
	return out, nil
}

type spanWriter struct {
	out              io.Writer
	read, start, end int64
}

func (s *spanWriter) Write(data []byte) (int, error) {
	low := max(s.start-s.read, 0)
	high := min(s.end-s.read, int64(len(data)))
	s.read += int64(len(data))
	if low < high {
		if _, err := s.out.Write(data[low:high]); err != nil {
			return 0, err
		}
	}
	return len(data), nil
}

func memberNames(manifest Manifest) []string {
	names := make([]string, 0, len(manifest.Members))
	for name := range manifest.Members {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

func (p *Provider) verifyObject(ctx context.Context, key string, member Member, out io.Writer) error {
	in, size, err := p.backend.Open(ctx, key)
	if err != nil {
		return err
	}
	defer in.Close()
	if size != member.Bytes {
		return ErrDigest
	}
	return copyVerified(ctx, out, in, member)
}

func copyVerified(ctx context.Context, out io.Writer, in io.Reader, member Member) error {
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(out, hash), io.LimitReader(contextReader{ctx, in}, member.Bytes+1))
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, io.ErrUnexpectedEOF) {
		return errors.Join(ErrDigest, err)
	}
	if err != nil {
		return err
	}
	if n != member.Bytes || fmt.Sprintf("sha256:%x", hash.Sum(nil)) != member.Digest {
		return ErrDigest
	}
	return nil
}

type contextReader struct {
	context.Context
	io.Reader
}

func (r contextReader) Read(data []byte) (int, error) {
	if err := r.Err(); err != nil {
		return 0, err
	}
	return r.Reader.Read(data)
}

type directorySource string

func DirectorySource(dir string) Source {
	return directorySource(dir)
}

func (d directorySource) OpenMember(ctx context.Context, name string) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !validMemberName(name) {
		return nil, ErrInvalid
	}
	info, err := os.Lstat(string(d))
	if err != nil {
		return nil, classifyMissing(err)
	}
	if !info.IsDir() {
		return nil, ErrConflict
	}
	root, err := os.OpenRoot(string(d))
	if err != nil {
		return nil, classifyMissing(err)
	}
	defer root.Close()
	info, err = root.Lstat(name)
	if err != nil {
		return nil, classifyMissing(err)
	}
	if !info.Mode().IsRegular() {
		return nil, ErrConflict
	}
	f, err := root.OpenFile(name, os.O_RDONLY|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, classifyMissing(err)
	}
	opened, err := f.Stat()
	if err != nil || !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		f.Close()
		return nil, errors.Join(ErrConflict, err)
	}
	return f, nil
}

func classifyMissing(err error) error {
	if errors.Is(err, os.ErrNotExist) {
		return errors.Join(ErrMissing, err)
	}
	return err
}

func ScanMembers(ctx context.Context, dir string, names []string) (map[string]Member, error) {
	members := make(map[string]Member, len(names))
	for _, name := range names {
		if _, exists := members[name]; exists {
			return nil, ErrInvalid
		}
		in, err := DirectorySource(dir).OpenMember(ctx, name)
		if err != nil {
			return nil, err
		}
		hash := sha256.New()
		size, err := io.Copy(hash, io.LimitReader(contextReader{ctx, in}, maxObjectBytes+1))
		if err := errors.Join(err, in.Close()); err != nil {
			return nil, err
		}
		if size > maxObjectBytes {
			return nil, ErrInvalid
		}
		members[name] = Member{Bytes: size, Digest: fmt.Sprintf("sha256:%x", hash.Sum(nil))}
	}
	return members, ctx.Err()
}

func syncDirectories(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.IsDir() {
			if err := syncDirectories(filepath.Join(dir, entry.Name())); err != nil {
				return err
			}
		}
	}
	return syncDirectory(dir)
}

func syncDirectory(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

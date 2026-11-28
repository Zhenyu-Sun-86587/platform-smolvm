package storage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const (
	BucketChunkBytes    = 1 << 20
	bucketBaseSchema    = "BucketBase/1"
	maxBucketBaseChunks = manifestLimit/68 - 16
)

// BucketBaseRef fixes one generation's verified range index. Persist this
// receipt together with the generation before admitting it for online reads.
type BucketBaseRef struct {
	ClosureDigest  string `json:"closure_digest"`
	GenerationID   string `json:"generation_id"`
	ManifestDigest string `json:"manifest_digest"`
}

type bucketBaseManifest struct {
	Schema        string   `json:"schema"`
	ClosureDigest string   `json:"closure_digest"`
	GenerationID  string   `json:"generation_id"`
	ObjectKey     string   `json:"object_key"`
	MemberBytes   int64    `json:"member_bytes"`
	ChunkBytes    int64    `json:"chunk_bytes"`
	ChunkSHA256   []string `json:"chunk_sha256"`
}

type VerifiedBucketBase struct {
	ref    BucketBaseRef
	object Member
	chunks []string
}

func (b *VerifiedBucketBase) Ref() BucketBaseRef { return b.ref }
func (b *VerifiedBucketBase) Size() int64        { return b.object.Bytes }
func (b *VerifiedBucketBase) Member() Member     { return b.object }

// PublishBucketBase indexes one immutable block member of an already
// committed closure. It authenticates the full content before publishing the
// index and keeps the original storage object and closure identity.
func (p *Provider) PublishBucketBase(ctx context.Context, ref Ref, generation string) (BucketBaseRef, error) {
	if !validID(generation) {
		return BucketBaseRef{}, ErrInvalid
	}
	closure, err := p.readManifest(ctx, ref)
	if err != nil {
		return BucketBaseRef{}, err
	}
	member, ok := closure.Members["blocks/"+generation+"/data"]
	if !ok {
		return BucketBaseRef{}, ErrMissing
	}
	if member.Bytes < 1 || bucketChunkCount(member.Bytes) > maxBucketBaseChunks {
		return BucketBaseRef{}, ErrRange
	}
	key := objectKey(member.Digest)
	in, size, err := p.backend.Open(ctx, key)
	if err != nil {
		return BucketBaseRef{}, err
	}
	defer in.Close()
	if size != member.Bytes {
		return BucketBaseRef{}, ErrDigest
	}
	base := bucketBaseManifest{
		Schema: bucketBaseSchema, ClosureDigest: ref.ClosureDigest, GenerationID: generation,
		ObjectKey: key, MemberBytes: member.Bytes, ChunkBytes: BucketChunkBytes,
		ChunkSHA256: make([]string, 0, bucketChunkCount(member.Bytes)),
	}
	if err := copyVerified(ctx, &bucketIndexer{base: &base}, in, member); err != nil {
		return BucketBaseRef{}, err
	}
	raw, err := json.Marshal(base)
	if err != nil || len(raw) > manifestLimit {
		return BucketBaseRef{}, ErrInvalid
	}
	marker := Member{Bytes: int64(len(raw)), Digest: digest(raw)}
	if err := p.putVerified(ctx, bucketBaseKey(marker.Digest), marker, bytes.NewReader(raw)); err != nil {
		return BucketBaseRef{}, err
	}
	if err := ctx.Err(); err != nil {
		return BucketBaseRef{}, err
	}
	return BucketBaseRef{ClosureDigest: ref.ClosureDigest, GenerationID: generation, ManifestDigest: marker.Digest}, nil
}

type bucketIndexer struct {
	base  *bucketBaseManifest
	chunk [BucketChunkBytes]byte
	used  int
	total int64
}

func (i *bucketIndexer) Write(data []byte) (int, error) {
	written := 0
	for len(data) > 0 {
		if i.total == i.base.MemberBytes {
			return written, ErrDigest
		}
		count := min(len(data), len(i.chunk)-i.used, int(min(BucketChunkBytes, i.base.MemberBytes-i.total)))
		copy(i.chunk[i.used:], data[:count])
		i.used += count
		i.total += int64(count)
		written += count
		data = data[count:]
		if i.used == len(i.chunk) || i.total == i.base.MemberBytes {
			i.base.ChunkSHA256 = append(i.base.ChunkSHA256, fmt.Sprintf("%x", sha256.Sum256(i.chunk[:i.used])))
			i.used = 0
		}
	}
	return written, nil
}

func (p *Provider) OpenBucketBase(ctx context.Context, ref BucketBaseRef) (*VerifiedBucketBase, error) {
	if !validDigest(ref.ClosureDigest) || !validDigest(ref.ManifestDigest) || !validID(ref.GenerationID) {
		return nil, ErrInvalid
	}
	in, size, err := p.backend.Open(ctx, bucketBaseKey(ref.ManifestDigest))
	if err != nil {
		return nil, err
	}
	defer in.Close()
	if size < 1 || size > manifestLimit {
		return nil, ErrDigest
	}
	var raw bytes.Buffer
	if err := copyVerified(ctx, &raw, in, Member{Bytes: size, Digest: ref.ManifestDigest}); err != nil {
		return nil, err
	}
	var base bucketBaseManifest
	if err := json.Unmarshal(raw.Bytes(), &base); err != nil {
		return nil, ErrInvalid
	}
	nativeDigest := "sha256:" + strings.TrimPrefix(base.ObjectKey, objectKey("sha256:"))
	if base.Schema != bucketBaseSchema || base.ClosureDigest != ref.ClosureDigest || base.GenerationID != ref.GenerationID ||
		!validDigest(nativeDigest) || base.ObjectKey != objectKey(nativeDigest) || base.MemberBytes < 1 ||
		base.ChunkBytes != BucketChunkBytes || bucketChunkCount(base.MemberBytes) != int64(len(base.ChunkSHA256)) ||
		len(base.ChunkSHA256) > maxBucketBaseChunks {
		return nil, ErrInvalid
	}
	for _, sum := range base.ChunkSHA256 {
		if !validDigest("sha256:" + sum) {
			return nil, ErrInvalid
		}
	}
	return &VerifiedBucketBase{ref: ref, object: Member{Bytes: base.MemberBytes, Digest: nativeDigest}, chunks: base.ChunkSHA256}, nil
}

func (p *Provider) ReadBucketChunk(ctx context.Context, base *VerifiedBucketBase, index uint64) ([]byte, error) {
	return p.readBucketChunk(ctx, base, index, "")
}

func (p *Provider) readBucketChunk(ctx context.Context, base *VerifiedBucketBase, index uint64, cacheDir string) ([]byte, error) {
	if base == nil || index >= uint64(len(base.chunks)) {
		return nil, ErrRange
	}
	offset := int64(index) * BucketChunkBytes
	span := Member{Bytes: min(BucketChunkBytes, base.object.Bytes-offset), Digest: "sha256:" + base.chunks[index]}
	name := base.chunks[index]
	if cacheDir != "" {
		if in, err := DirectorySource(cacheDir).OpenMember(ctx, name); err == nil {
			var data bytes.Buffer
			err = copyVerified(ctx, &data, in, span)
			_ = in.Close()
			if err == nil {
				return data.Bytes(), nil
			}
		}
	}
	data, err := p.ReadVerifiedRange(ctx, base.object, offset, span)
	if err == nil && cacheDir != "" {
		cacheBucketChunk(cacheDir, name, data)
	}
	return data, err
}

func cacheBucketChunk(directory, name string, data []byte) {
	file, err := os.CreateTemp(directory, ".chunk-")
	if err != nil {
		return
	}
	defer os.Remove(file.Name())
	_, err = file.Write(data)
	closeErr := file.Close()
	if err == nil && closeErr == nil {
		_ = os.Rename(file.Name(), filepath.Join(directory, name))
	}
}

func bucketChunkCount(bytes int64) int64 { return 1 + (bytes-1)/BucketChunkBytes }

func bucketBaseKey(digest string) string {
	return "bucket/v1/bases/" + strings.TrimPrefix(digest, "sha256:") + ".json"
}

package handoff

import (
	"bufio"
	"compress/gzip"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

var streamMagic = [8]byte{'P', 'H', 'S', 'F', '0', '1', 0x01, 0x00}

const (
	tagPlanJSON     byte = 0x01
	tagBlobChunk    byte = 0x02
	tagStreamEnd    byte = 0x04
	maxPlanFrameLen      = 64 << 20
	maxBlobFrameLen      = 1 << 20
)

func writeFrame(w io.Writer, tag byte, payload []byte) error {
	var hdr [5]byte
	hdr[0] = tag
	binary.BigEndian.PutUint32(hdr[1:], uint32(len(payload)))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	if len(payload) > 0 {
		_, err := w.Write(payload)
		return err
	}
	return nil
}

func readFrame(r io.Reader) (byte, []byte, bool, error) {
	var hdr [5]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		if errors.Is(err, io.EOF) {
			return 0, nil, false, nil
		}
		return 0, nil, false, err
	}
	tag := hdr[0]
	n := binary.BigEndian.Uint32(hdr[1:])
	var limit uint32
	switch tag {
	case tagPlanJSON:
		limit = maxPlanFrameLen
	case tagBlobChunk:
		limit = maxBlobFrameLen
	case tagStreamEnd:
		limit = 0
	default:
		return 0, nil, false, fmt.Errorf("unknown handoff frame tag %d", tag)
	}
	if n > limit {
		return 0, nil, false, errors.New("handoff stream frame exceeds limit")
	}
	payload := make([]byte, n)
	if n > 0 {
		if _, err := io.ReadFull(r, payload); err != nil {
			return 0, nil, false, err
		}
	}
	return tag, payload, true, nil
}

type countingWriter struct {
	w io.Writer
	n uint64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += uint64(n)
	return n, err
}

// EncodeApplyStream encodes ApplyPlan + deduplicated source blobs into a single gzip PHSF01 stream.
func EncodeApplyStream(plan ApplyPlan, sourceRoot string, blobs []FetchBlob, out io.Writer) (uint64, string, error) {
	hasher := sha256.New()
	cw := &countingWriter{w: io.MultiWriter(out, hasher)}
	if _, err := cw.Write(streamMagic[:]); err != nil {
		return 0, "", err
	}
	gz, err := gzip.NewWriterLevel(cw, gzip.BestSpeed)
	if err != nil {
		return 0, "", err
	}
	planBytes, err := json.Marshal(plan)
	if err != nil {
		return 0, "", err
	}
	if len(planBytes) > maxPlanFrameLen {
		return 0, "", fmt.Errorf("apply plan (%d bytes) exceeds maximum frame size (%d bytes)", len(planBytes), maxPlanFrameLen)
	}
	if err := writeFrame(gz, tagPlanJSON, planBytes); err != nil {
		return 0, "", err
	}

	sent := make(map[string]struct{}, len(blobs))
	buf := make([]byte, 256*1024)
	for _, blob := range blobs {
		if _, dup := sent[blob.SHA256]; dup {
			continue
		}
		sent[blob.SHA256] = struct{}{}
		if err := ValidateRelPath(blob.Path); err != nil {
			return 0, "", err
		}
		rawDigest, err := hex.DecodeString(blob.SHA256)
		if err != nil || len(rawDigest) != 32 {
			return 0, "", fmt.Errorf("invalid blob sha256 %q", blob.SHA256)
		}
		full := filepath.Join(sourceRoot, filepath.FromSlash(blob.Path))
		f, err := os.Open(full)
		if err != nil {
			return 0, "", err
		}
		if blob.Offset > 0 {
			if _, err := f.Seek(int64(blob.Offset), io.SeekStart); err != nil {
				f.Close()
				return 0, "", err
			}
		}
		check := sha256.New()
		remaining := blob.Size
		if remaining == 0 {
			if err := writeFrame(gz, tagBlobChunk, rawDigest); err != nil {
				f.Close()
				return 0, "", err
			}
		}
		for remaining > 0 {
			take := int(min(remaining, uint64(len(buf))))
			if _, err := io.ReadFull(f, buf[:take]); err != nil {
				f.Close()
				return 0, "", fmt.Errorf("read %q during handoff: %w", blob.Path, err)
			}
			_, _ = check.Write(buf[:take])
			frame := make([]byte, 32+take)
			copy(frame[:32], rawDigest)
			copy(frame[32:], buf[:take])
			if err := writeFrame(gz, tagBlobChunk, frame); err != nil {
				f.Close()
				return 0, "", err
			}
			remaining -= uint64(take)
		}
		f.Close()
		if got := hex.EncodeToString(check.Sum(nil)); got != blob.SHA256 {
			return 0, "", fmt.Errorf("file %q changed while encoding handoff stream", blob.Path)
		}
	}

	if err := writeFrame(gz, tagStreamEnd, nil); err != nil {
		return 0, "", err
	}
	if err := gz.Close(); err != nil {
		return 0, "", err
	}
	return cw.n, hex.EncodeToString(hasher.Sum(nil)), nil
}

// ApplyHandbackOptions configures local handback safety checks.
type ApplyHandbackOptions struct {
	// AllowGitMetadata permits writing inside .git (disabled by default to prevent Guest-injected hooks/config).
	AllowGitMetadata bool
}

// ApplyHandbackStream decodes one or more pre-verified PHSF01 blob streams, validates the full plan
// and every blob/file SHA-256 inside a same-filesystem staging directory, and atomically transitions.
func ApplyHandbackStream(plan ApplyPlan, localRoot string, stream io.Reader) (ApplyReceipt, error) {
	var streams []io.Reader
	if stream != nil {
		streams = []io.Reader{stream}
	}
	return ApplyHandbackStreams(plan, localRoot, streams, ApplyHandbackOptions{})
}

func ApplyHandbackStreams(plan ApplyPlan, localRoot string, streams []io.Reader, opts ApplyHandbackOptions) (ApplyReceipt, error) {
	if len(plan.Ops) > MaxEntries {
		return ApplyReceipt{}, errors.New("handback plan exceeds maximum entry limit")
	}

	// Pre-validate entire plan BEFORE touching disk or accepting blobs.
	expectedBlobs := make(map[string]struct{})
	plannedLinks := make(map[string]string)
	var plannedBytes uint64
	for _, op := range plan.Ops {
		if err := ValidateRelPath(op.Path); err != nil {
			return ApplyReceipt{}, err
		}
		// P0 security invariant: never allow a Guest to write .git/hooks or .git/config into local repos,
		// and refuse all .git metadata writes unless explicitly opted in.
		if IsGitMetadataPath(op.Path) {
			if !opts.AllowGitMetadata || strings.HasPrefix(op.Path, ".git/hooks/") || op.Path == ".git/hooks" || op.Path == ".git/config" {
				return ApplyReceipt{}, fmt.Errorf("refusing to write Guest-supplied Git metadata path %q to local workspace", op.Path)
			}
		}
		switch op.Op {
		case "mkdir", "delete", "chmod":
		case "symlink":
			if err := ValidateSymlinkTarget(op.Path, op.Target); err != nil {
				return ApplyReceipt{}, err
			}
			plannedLinks[op.Path] = op.Target
		case "put_file":
			if !isValidHexSHA256(op.SHA256) {
				return ApplyReceipt{}, errors.New("put_file requires valid sha256")
			}
			plannedBytes += op.Size
			if plannedBytes > MaxBytes {
				return ApplyReceipt{}, errors.New("planned handback output exceeds 4 GiB")
			}
			expectedBlobs[op.SHA256] = struct{}{}
		case "copy_local":
			if !isValidHexSHA256(op.SHA256) {
				return ApplyReceipt{}, errors.New("copy_local requires valid sha256")
			}
			if err := ValidateRelPath(op.SourcePath); err != nil {
				return ApplyReceipt{}, err
			}
			plannedBytes += op.Size
			if plannedBytes > MaxBytes {
				return ApplyReceipt{}, errors.New("planned handback output exceeds 4 GiB")
			}
		case "assemble_chunks":
			if !isValidHexSHA256(op.SHA256) {
				return ApplyReceipt{}, errors.New("assemble_chunks requires valid sha256")
			}
			var sum uint64
			for _, c := range op.Chunks {
				if !isValidHexSHA256(c.SHA256) || int(c.Size) > CDCMaxChunk {
					return ApplyReceipt{}, errors.New("invalid or oversized assemble chunk")
				}
				sum += uint64(c.Size)
				switch c.Source {
				case "remote":
					if err := ValidateRelPath(c.SourcePath); err != nil {
						return ApplyReceipt{}, err
					}
				case "stream":
					expectedBlobs[c.SHA256] = struct{}{}
				default:
					return ApplyReceipt{}, fmt.Errorf("unknown chunk source %q", c.Source)
				}
			}
			if sum != op.Size {
				return ApplyReceipt{}, errors.New("assemble_chunks sizes do not match file size")
			}
			plannedBytes += op.Size
			if plannedBytes > MaxBytes {
				return ApplyReceipt{}, errors.New("planned handback output exceeds 4 GiB")
			}
		default:
			return ApplyReceipt{}, fmt.Errorf("unknown handback op %q", op.Op)
		}
	}
	if err := ValidateSymlinkChains(plannedLinks); err != nil {
		return ApplyReceipt{}, err
	}

	absRoot, err := filepath.Abs(localRoot)
	if err != nil {
		return ApplyReceipt{}, err
	}
	if err := os.MkdirAll(absRoot, 0o755); err != nil {
		return ApplyReceipt{}, err
	}
	rootInfo, err := os.Lstat(absRoot)
	if err != nil {
		return ApplyReceipt{}, err
	}
	if !rootInfo.IsDir() {
		return ApplyReceipt{}, fmt.Errorf("%q is not a directory", absRoot)
	}
	rootDev, _, _, hasDev := fileDevInoCtime(rootInfo)

	stage, err := os.MkdirTemp(absRoot, ".pock-stage-")
	if err != nil {
		return ApplyReceipt{}, err
	}
	defer os.RemoveAll(stage)

	blobsDir := filepath.Join(stage, "blobs")
	filesDir := filepath.Join(stage, "files")
	if err := os.Mkdir(blobsDir, 0o700); err != nil {
		return ApplyReceipt{}, err
	}
	if err := os.Mkdir(filesDir, 0o700); err != nil {
		return ApplyReceipt{}, err
	}

	streamHash := sha256.New()
	received := make(map[string]struct{})
	var totalDecoded uint64

	for _, stream := range streams {
		if stream == nil {
			continue
		}
		tee := io.TeeReader(stream, streamHash)
		br := bufio.NewReader(tee)
		var magic [8]byte
		if _, err := io.ReadFull(br, magic[:]); err != nil {
			return ApplyReceipt{}, fmt.Errorf("read handback stream header: %w", err)
		}
		if magic != streamMagic {
			return ApplyReceipt{}, errors.New("unsupported handback delta stream header")
		}
		gz, err := gzip.NewReader(br)
		if err != nil {
			return ApplyReceipt{}, err
		}
		sawEnd := false
		for {
			tag, payload, ok, rerr := readFrame(gz)
			if rerr != nil {
				gz.Close()
				return ApplyReceipt{}, rerr
			}
			if !ok {
				break
			}
			switch tag {
			case tagBlobChunk:
				if len(payload) < 32 {
					gz.Close()
					return ApplyReceipt{}, errors.New("truncated blob chunk in handback stream")
				}
				key := hex.EncodeToString(payload[:32])
				if _, want := expectedBlobs[key]; !want {
					gz.Close()
					return ApplyReceipt{}, fmt.Errorf("unrequested blob %s in handback stream", key)
				}
				data := payload[32:]
				totalDecoded += uint64(len(data))
				if totalDecoded > MaxBytes {
					gz.Close()
					return ApplyReceipt{}, errors.New("handback payload exceeds 4 GiB limit")
				}
				f, err := os.OpenFile(filepath.Join(blobsDir, key), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
				if err != nil {
					gz.Close()
					return ApplyReceipt{}, err
				}
				_, werr := f.Write(data)
				cerr := f.Close()
				if werr != nil {
					gz.Close()
					return ApplyReceipt{}, werr
				}
				if cerr != nil {
					gz.Close()
					return ApplyReceipt{}, cerr
				}
				received[key] = struct{}{}
			case tagStreamEnd:
				sawEnd = true
			default:
				gz.Close()
				return ApplyReceipt{}, fmt.Errorf("unexpected handback frame tag %d", tag)
			}
			if sawEnd {
				break
			}
		}
		if !sawEnd {
			gz.Close()
			return ApplyReceipt{}, errors.New("handback stream ended without STREAM_END")
		}
		// Ensure no trailing uncompressed bytes after STREAM_END AND verify gzip CRC32/ISIZE trailer!
		var extra [1]byte
		n, rerr := gz.Read(extra[:])
		if n > 0 {
			gz.Close()
			return ApplyReceipt{}, errors.New("unexpected trailing bytes after STREAM_END")
		}
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			gz.Close()
			return ApplyReceipt{}, rerr
		}
		if err := gz.Close(); err != nil {
			return ApplyReceipt{}, fmt.Errorf("handback gzip integrity verification failed: %w", err)
		}
		if _, err := io.Copy(io.Discard, br); err != nil {
			return ApplyReceipt{}, err
		}
	}

	for key := range received {
		f, err := os.Open(filepath.Join(blobsDir, key))
		if err != nil {
			return ApplyReceipt{}, err
		}
		h := sha256.New()
		_, cerr := io.Copy(h, f)
		f.Close()
		if cerr != nil {
			return ApplyReceipt{}, cerr
		}
		if hex.EncodeToString(h.Sum(nil)) != key {
			return ApplyReceipt{}, fmt.Errorf("handback blob %s failed SHA-256 verification", key)
		}
	}

	type stagedFile struct {
		stagedPath string
		destRel    string
	}
	var staged []stagedFile
	var deletes []string
	var mkdirs []ApplyOp
	var symlinks []ApplyOp
	var chmods []ApplyOp
	receipt := ApplyReceipt{
		Root:          absRoot,
		AppliedOps:    len(plan.Ops),
		BytesReceived: totalDecoded,
		StreamSHA256:  hex.EncodeToString(streamHash.Sum(nil)),
	}

	ensureNoSymlinkPath := func(rel string, allowMissingLeaf bool) error {
		cur := absRoot
		parts := strings.Split(rel, "/")
		for idx, part := range parts {
			cur = filepath.Join(cur, part)
			isLast := idx+1 == len(parts)
			info, err := os.Lstat(cur)
			if errors.Is(err, os.ErrNotExist) && allowMissingLeaf {
				return nil
			}
			if err != nil {
				return err
			}
			if dev, _, _, ok := fileDevInoCtime(info); hasDev && ok && dev != rootDev {
				return fmt.Errorf("path %q crosses filesystem boundary", rel)
			}
			if !isLast && (!info.IsDir() || info.Mode()&fs.ModeSymlink != 0) {
				return fmt.Errorf("intermediate component in %q is not a directory", rel)
			}
			if isLast && !allowMissingLeaf && info.Mode()&fs.ModeSymlink != 0 {
				return fmt.Errorf("path %q traverses a symlink", rel)
			}
		}
		return nil
	}

	var safeRemoveEntry func(full string, depth int) error
	safeRemoveEntry = func(full string, depth int) error {
		if depth > MaxDepth+2 {
			return errors.New("recursive delete exceeds depth limit")
		}
		info, err := os.Lstat(full)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if dev, _, _, ok := fileDevInoCtime(info); hasDev && ok && dev != rootDev {
			return fmt.Errorf("refusing to delete %q across mount boundary", full)
		}
		if info.Mode()&fs.ModeSymlink != 0 || !info.IsDir() {
			return os.Remove(full)
		}
		entries, err := os.ReadDir(full)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if err := safeRemoveEntry(filepath.Join(full, e.Name()), depth+1); err != nil {
				return err
			}
		}
		return os.Remove(full)
	}

	// Phase A (Stage): construct and verify every file inside stage BEFORE modifying absRoot.
	for idx, op := range plan.Ops {
		switch op.Op {
		case "mkdir":
			mkdirs = append(mkdirs, op)
		case "delete":
			deletes = append(deletes, op.Path)
		case "chmod":
			chmods = append(chmods, op)
		case "symlink":
			symlinks = append(symlinks, op)
		case "put_file":
			blobPath := filepath.Join(blobsDir, op.SHA256)
			info, err := os.Stat(blobPath)
			if err != nil || uint64(info.Size()) != op.Size {
				return ApplyReceipt{}, fmt.Errorf("missing or mismatched blob for %q", op.Path)
			}
			stagedPath := filepath.Join(filesDir, fmt.Sprintf("f-%d", idx))
			if err := copyFileExact(blobPath, stagedPath, defaultFileMode(op.Mode)); err != nil {
				return ApplyReceipt{}, err
			}
			staged = append(staged, stagedFile{stagedPath: stagedPath, destRel: op.Path})
			receipt.FilesWritten++
		case "copy_local":
			if err := ensureNoSymlinkPath(op.SourcePath, false); err != nil {
				return ApplyReceipt{}, err
			}
			srcPath := filepath.Join(absRoot, filepath.FromSlash(op.SourcePath))
			stagedPath := filepath.Join(filesDir, fmt.Sprintf("f-%d", idx))
			got, err := copyFileVerified(srcPath, stagedPath, op.Size, defaultFileMode(op.Mode))
			if err != nil {
				return ApplyReceipt{}, err
			}
			if got != op.SHA256 {
				return ApplyReceipt{}, fmt.Errorf("local copy source %q hash mismatch", op.SourcePath)
			}
			staged = append(staged, stagedFile{stagedPath: stagedPath, destRel: op.Path})
			receipt.FilesCopiedLocal++
		case "assemble_chunks":
			stagedPath := filepath.Join(filesDir, fmt.Sprintf("f-%d", idx))
			dst, err := os.OpenFile(stagedPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, defaultFileMode(op.Mode))
			if err != nil {
				return ApplyReceipt{}, err
			}
			whole := sha256.New()
			var written uint64
			buf := make([]byte, CDCMaxChunk)
			for _, c := range op.Chunks {
				slice := buf[:c.Size]
				switch c.Source {
				case "remote":
					if err := ensureNoSymlinkPath(c.SourcePath, false); err != nil {
						dst.Close()
						return ApplyReceipt{}, err
					}
					sf, err := os.Open(filepath.Join(absRoot, filepath.FromSlash(c.SourcePath)))
					if err != nil {
						dst.Close()
						return ApplyReceipt{}, err
					}
					_, serr := sf.Seek(int64(c.Offset), io.SeekStart)
					var rerr error
					if serr == nil {
						_, rerr = io.ReadFull(sf, slice)
					}
					sf.Close()
					if serr != nil || rerr != nil {
						dst.Close()
						return ApplyReceipt{}, fmt.Errorf("read local chunk %q: %v %v", c.SourcePath, serr, rerr)
					}
					ch := sha256.Sum256(slice)
					if hex.EncodeToString(ch[:]) != c.SHA256 {
						dst.Close()
						return ApplyReceipt{}, fmt.Errorf("local chunk in %q changed concurrently", c.SourcePath)
					}
					receipt.ChunksReused++
				case "stream":
					bf, err := os.Open(filepath.Join(blobsDir, c.SHA256))
					if err != nil {
						dst.Close()
						return ApplyReceipt{}, fmt.Errorf("missing streamed chunk %s", c.SHA256)
					}
					_, rerr := io.ReadFull(bf, slice)
					bf.Close()
					if rerr != nil {
						dst.Close()
						return ApplyReceipt{}, rerr
					}
					receipt.ChunksStreamed++
				}
				if _, err := dst.Write(slice); err != nil {
					dst.Close()
					return ApplyReceipt{}, err
				}
				_, _ = whole.Write(slice)
				written += uint64(c.Size)
			}
			if err := dst.Close(); err != nil {
				return ApplyReceipt{}, err
			}
			if written != op.Size || hex.EncodeToString(whole.Sum(nil)) != op.SHA256 {
				return ApplyReceipt{}, fmt.Errorf("assembled file %q failed SHA-256 verification", op.Path)
			}
			staged = append(staged, stagedFile{stagedPath: stagedPath, destRel: op.Path})
			receipt.FilesWritten++
		}
	}

	// Phase B (Transition): atomically apply verified changes within absRoot (no symlink traversal).
	sort.Slice(deletes, func(i, j int) bool {
		di, dj := strings.Count(deletes[i], "/"), strings.Count(deletes[j], "/")
		if di != dj {
			return di > dj
		}
		return deletes[i] > deletes[j]
	})
	for _, rel := range deletes {
		if err := ensureNoSymlinkPath(rel, true); err != nil {
			return ApplyReceipt{}, err
		}
		full := filepath.Join(absRoot, filepath.FromSlash(rel))
		if _, err := os.Lstat(full); err == nil {
			if err := safeRemoveEntry(full, 0); err != nil {
				return ApplyReceipt{}, err
			}
			receipt.Deleted++
		}
	}

	sort.Slice(mkdirs, func(i, j int) bool {
		di, dj := strings.Count(mkdirs[i].Path, "/"), strings.Count(mkdirs[j].Path, "/")
		if di != dj {
			return di < dj
		}
		return mkdirs[i].Path < mkdirs[j].Path
	})
	for _, op := range mkdirs {
		if err := ensureNoSymlinkPath(op.Path, true); err != nil {
			return ApplyReceipt{}, err
		}
		full := filepath.Join(absRoot, filepath.FromSlash(op.Path))
		if info, err := os.Lstat(full); err == nil && !info.IsDir() {
			if err := os.Remove(full); err != nil {
				return ApplyReceipt{}, err
			}
		}
		if _, err := os.Lstat(full); errors.Is(err, os.ErrNotExist) {
			mode := fs.FileMode(op.Mode & 0o777)
			if mode == 0 {
				mode = 0o755
			}
			if err := os.MkdirAll(full, mode); err != nil {
				return ApplyReceipt{}, err
			}
			receipt.DirsCreated++
		}
	}

	for _, sf := range staged {
		if parentRel := filepath.ToSlash(filepath.Dir(filepath.FromSlash(sf.destRel))); parentRel != "." {
			if err := ensureNoSymlinkPath(parentRel, true); err != nil {
				return ApplyReceipt{}, err
			}
			if err := os.MkdirAll(filepath.Join(absRoot, filepath.FromSlash(parentRel)), 0o755); err != nil {
				return ApplyReceipt{}, err
			}
		}
		if err := ensureNoSymlinkPath(sf.destRel, true); err != nil {
			return ApplyReceipt{}, err
		}
		full := filepath.Join(absRoot, filepath.FromSlash(sf.destRel))
		if info, err := os.Lstat(full); err == nil && info.IsDir() {
			if err := safeRemoveEntry(full, 0); err != nil {
				return ApplyReceipt{}, err
			}
		}
		if err := os.Rename(sf.stagedPath, full); err != nil {
			return ApplyReceipt{}, err
		}
	}

	for idx, op := range symlinks {
		if parentRel := filepath.ToSlash(filepath.Dir(filepath.FromSlash(op.Path))); parentRel != "." {
			if err := ensureNoSymlinkPath(parentRel, true); err != nil {
				return ApplyReceipt{}, err
			}
			if err := os.MkdirAll(filepath.Join(absRoot, filepath.FromSlash(parentRel)), 0o755); err != nil {
				return ApplyReceipt{}, err
			}
		}
		if err := ensureNoSymlinkPath(op.Path, true); err != nil {
			return ApplyReceipt{}, err
		}
		full := filepath.Join(absRoot, filepath.FromSlash(op.Path))
		if info, err := os.Lstat(full); err == nil && info.IsDir() {
			if err := safeRemoveEntry(full, 0); err != nil {
				return ApplyReceipt{}, err
			}
		}
		tmpLink := filepath.Join(filesDir, fmt.Sprintf("l-%d", idx))
		if err := os.Symlink(filepath.FromSlash(op.Target), tmpLink); err != nil {
			return ApplyReceipt{}, err
		}
		if err := os.Rename(tmpLink, full); err != nil {
			return ApplyReceipt{}, err
		}
		receipt.SymlinksWritten++
	}

	for _, op := range chmods {
		if err := ensureNoSymlinkPath(op.Path, false); err != nil {
			return ApplyReceipt{}, err
		}
		full := filepath.Join(absRoot, filepath.FromSlash(op.Path))
		if info, err := os.Lstat(full); err == nil && info.Mode().IsRegular() {
			if err := os.Chmod(full, fs.FileMode(op.Mode&0o777)); err != nil {
				return ApplyReceipt{}, err
			}
		}
	}

	return receipt, nil
}

func defaultFileMode(mode uint32) fs.FileMode {
	if mode&0o777 == 0 {
		return 0o644
	}
	return fs.FileMode(mode & 0o777)
}

func copyFileExact(src, dst string, mode fs.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	_, cerr := io.Copy(out, in)
	if err := out.Close(); err != nil {
		return err
	}
	return cerr
}

func copyFileVerified(src, dst string, expectedSize uint64, mode fs.FileMode) (string, error) {
	in, err := os.Open(src)
	if err != nil {
		return "", err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil || !info.Mode().IsRegular() || uint64(info.Size()) != expectedSize {
		return "", fmt.Errorf("source %q changed or is not a regular file", src)
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	n, cerr := io.Copy(io.MultiWriter(out, h), io.LimitReader(in, int64(expectedSize)+1))
	if err := out.Close(); err != nil {
		return "", err
	}
	if cerr != nil {
		return "", cerr
	}
	if uint64(n) != expectedSize {
		return "", fmt.Errorf("source %q size changed during copy", src)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

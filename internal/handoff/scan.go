package handoff

import (
	"context"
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

const maxIgnoreFileBytes = 1 << 20

type statCacheRecord struct {
	Size    uint64     `json:"size"`
	MtimeNS int64      `json:"mtime_ns"`
	CtimeNS int64      `json:"ctime_ns"`
	Dev     uint64     `json:"dev"`
	Ino     uint64     `json:"ino"`
	SHA256  string     `json:"sha256"`
	Chunks  []ChunkRef `json:"chunks,omitempty"`
}

func loadStatCache(path string) map[string]statCacheRecord {
	if path == "" {
		return nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var out map[string]statCacheRecord
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil
	}
	return out
}

func saveStatCache(path string, cache map[string]statCacheRecord) {
	if path == "" {
		return
	}
	raw, err := json.Marshal(cache)
	if err != nil {
		return
	}
	_ = os.MkdirAll(filepath.Dir(path), 0o700)
	tmp, err := os.CreateTemp(filepath.Dir(path), ".cache-*")
	if err != nil {
		return
	}
	tmpName := tmp.Name()
	_, werr := tmp.Write(raw)
	cerr := tmp.Close()
	if werr == nil && cerr == nil {
		_ = os.Chmod(tmpName, 0o600)
		_ = os.Rename(tmpName, path)
	} else {
		_ = os.Remove(tmpName)
	}
}

func readIgnoreFileBounded(full string, rootDev uint64, hasDev bool) string {
	info, err := os.Lstat(full)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxIgnoreFileBytes {
		return ""
	}
	if dev, _, _, ok := fileDevInoCtime(info); hasDev && ok && dev != rootDev {
		return ""
	}
	f, err := os.Open(full)
	if err != nil {
		return ""
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) || !opened.Mode().IsRegular() {
		return ""
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxIgnoreFileBytes))
	if err != nil {
		return ""
	}
	return string(raw)
}

// ScanWorkspace scans root with Stat-Cache acceleration and gitignore/default exclusions.
func ScanWorkspace(ctx context.Context, root string, opts ScanOptions) (TreeSnapshot, error) {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return TreeSnapshot{}, err
	}
	info, err := os.Lstat(absRoot)
	if errors.Is(err, os.ErrNotExist) {
		return TreeSnapshot{Root: absRoot, Exists: false}, nil
	}
	if err != nil {
		return TreeSnapshot{}, err
	}
	if !info.IsDir() {
		return TreeSnapshot{}, fmt.Errorf("%q is not a directory", absRoot)
	}

	rootDev, _, _, hasDev := fileDevInoCtime(info)
	oldCache := loadStatCache(opts.CachePath)
	newCache := make(map[string]statCacheRecord, len(oldCache))

	var rules []ignoreRule
	if !opts.All {
		for _, pat := range DefaultExcludes {
			rules = append(rules, parseIgnoreLines("", pat)...)
		}
	}
	var hardExcludes []ignoreRule
	if !opts.IncludeGit {
		hardExcludes = append(hardExcludes, parseIgnoreLines("", ".git/")...)
	}
	for _, pat := range opts.Excludes {
		hardExcludes = append(hardExcludes, parseIgnoreLines("", pat)...)
	}

	var entries []TreeEntry
	var totalBytes uint64

	var walk func(dir, relDir string, insideGit bool, depth int) error
	walk = func(dir, relDir string, insideGit bool, depth int) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if depth > MaxDepth {
			return errors.New("workspace exceeds maximum directory depth")
		}
		prevLen := len(rules)
		defer func() { rules = rules[:prevLen] }()

		if !opts.All && !insideGit {
			for _, name := range []string{".gitignore", ".pockignore"} {
				if text := readIgnoreFileBounded(filepath.Join(dir, name), rootDev, hasDev); text != "" {
					rules = append(rules, parseIgnoreLines(relDir, text)...)
				}
			}
		}

		items, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		sort.Slice(items, func(i, j int) bool { return items[i].Name() < items[j].Name() })

		for _, item := range items {
			name := item.Name()
			if strings.HasPrefix(name, ".pock-stage-") {
				continue
			}
			rel := name
			if relDir != "" {
				rel = relDir + "/" + name
			}
			full := filepath.Join(dir, name)
			linfo, err := os.Lstat(full)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return err
			}
			dev, ino, ctimeNS, okDev := fileDevInoCtime(linfo)
			if hasDev && okDev && dev != rootDev {
				continue
			}
			isDir := linfo.IsDir()
			isGitDir := isDir && rel == ".git"
			if !insideGit && isIgnored(rules, hardExcludes, rel, isDir) {
				continue
			}
			if len(entries) >= MaxEntries {
				return errors.New("workspace exceeds maximum handoff entry limit")
			}

			mode := uint32(linfo.Mode().Perm())
			mtimeNS := linfo.ModTime().UnixNano()

			switch {
			case isDir:
				entries = append(entries, TreeEntry{
					Path:    rel,
					Kind:    "dir",
					Mode:    mode,
					MtimeNS: mtimeNS,
				})
				if err := walk(full, rel, insideGit || isGitDir, depth+1); err != nil {
					return err
				}
			case linfo.Mode()&fs.ModeSymlink != 0:
				target, err := os.Readlink(full)
				if err != nil {
					return err
				}
				target = filepath.ToSlash(target)
				if ValidateSymlinkTarget(rel, target) != nil {
					continue
				}
				entries = append(entries, TreeEntry{
					Path:    rel,
					Kind:    "symlink",
					Mode:    0o777,
					MtimeNS: mtimeNS,
					Target:  target,
				})
			case linfo.Mode().IsRegular():
				size := uint64(linfo.Size())
				totalBytes += size
				if totalBytes > MaxBytes {
					return errors.New("workspace exceeds the 4 GiB handoff limit")
				}
				var digest string
				var chunks []ChunkRef
				if rec, found := oldCache[rel]; found &&
					okDev && rec.Size == size && rec.MtimeNS == mtimeNS && rec.CtimeNS == ctimeNS &&
					rec.Dev == dev && rec.Ino == ino && isValidHexSHA256(rec.SHA256) {
					digest, chunks = rec.SHA256, rec.Chunks
				} else {
					digest, chunks, err = HashFileWithCDC(full, size)
					if err != nil {
						return err
					}
				}
				if okDev {
					newCache[rel] = statCacheRecord{
						Size:    size,
						MtimeNS: mtimeNS,
						CtimeNS: ctimeNS,
						Dev:     dev,
						Ino:     ino,
						SHA256:  digest,
						Chunks:  chunks,
					}
				}
				entries = append(entries, TreeEntry{
					Path:    rel,
					Kind:    "file",
					Mode:    mode,
					Size:    size,
					MtimeNS: mtimeNS,
					SHA256:  digest,
					Chunks:  chunks,
				})
			}
		}
		return nil
	}

	if err := walk(absRoot, "", false, 0); err != nil {
		return TreeSnapshot{}, err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
	saveStatCache(opts.CachePath, newCache)
	return TreeSnapshot{Root: absRoot, Exists: true, Entries: entries}, nil
}

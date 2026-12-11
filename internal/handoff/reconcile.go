package handoff

import (
	"sort"
	"strings"
)

type ReconcileOptions struct {
	DestRoot      string
	Owner         string
	CreateParents bool
	Clean         bool // Mirror deletions of destination-only files even if absent from ancestor
	Force         bool // Overwrite two-sided conflicts in favor of source
}

func sameEntry(a, b TreeEntry) bool {
	if a.Kind != b.Kind {
		return false
	}
	switch a.Kind {
	case "dir":
		return true
	case "symlink":
		return a.Target == b.Target
	case "file":
		return a.Size == b.Size && a.SHA256 == b.SHA256 && (a.Mode&0o111) == (b.Mode&0o111)
	default:
		return false
	}
}

func sameContent(a, b TreeEntry) bool {
	return a.Kind == "file" && b.Kind == "file" && a.Size == b.Size && a.SHA256 == b.SHA256
}

// Reconcile performs a Mutagen-inspired three-way merge from source -> dest using ancestor V0,
// planning two-level incremental transfers (file-level SHA-256 + FastCDC chunk delta + zero-byte copy_local).
// Only paths that truly converge between source and dest are advanced into NextBase.
func Reconcile(source, dest TreeSnapshot, ancestor *TreeSnapshot, opts ReconcileOptions) ReconcileResult {
	srcMap := make(map[string]TreeEntry, len(source.Entries))
	for _, e := range source.Entries {
		srcMap[e.Path] = e
	}
	dstMap := make(map[string]TreeEntry, len(dest.Entries))
	dstBySHA := make(map[string]string, len(dest.Entries))
	type chunkLoc struct {
		path   string
		offset uint64
		size   uint32
	}
	dstChunks := make(map[string]chunkLoc)
	for _, e := range dest.Entries {
		dstMap[e.Path] = e
		if e.Kind == "file" && isValidHexSHA256(e.SHA256) {
			if _, ok := dstBySHA[e.SHA256]; !ok {
				dstBySHA[e.SHA256] = e.Path
			}
			for _, c := range e.Chunks {
				if _, ok := dstChunks[c.SHA256]; !ok {
					dstChunks[c.SHA256] = chunkLoc{path: e.Path, offset: c.Offset, size: c.Size}
				}
			}
		}
	}

	ancMap := make(map[string]TreeEntry)
	if ancestor != nil {
		for _, e := range ancestor.Entries {
			ancMap[e.Path] = e
		}
	}

	pathSet := make(map[string]struct{}, len(srcMap)+len(dstMap)+len(ancMap))
	for p := range srcMap {
		pathSet[p] = struct{}{}
	}
	for p := range dstMap {
		pathSet[p] = struct{}{}
	}
	for p := range ancMap {
		pathSet[p] = struct{}{}
	}
	allPaths := make([]string, 0, len(pathSet))
	for p := range pathSet {
		allPaths = append(allPaths, p)
	}
	sort.Strings(allPaths)

	// Precompute directories on destination that contain any modified or newly added descendant
	// so deleting or replacing a directory on source never silently wipes modified destination children.
	dirtyDstParents := make(map[string]bool)
	for _, p := range allPaths {
		dst, hasDst := dstMap[p]
		anc, hasAnc := ancMap[p]
		dstModified := (!hasAnc && hasDst) || (hasAnc && hasDst && !sameEntry(dst, anc))
		if !dstModified {
			continue
		}
		for idx := strings.LastIndexByte(p, '/'); idx > 0; idx = strings.LastIndexByte(p[:idx], '/') {
			dirtyDstParents[p[:idx]] = true
		}
	}

	result := ReconcileResult{
		Plan: ApplyPlan{
			Root:          opts.DestRoot,
			Owner:         opts.Owner,
			CreateParents: opts.CreateParents,
		},
		NeedsRootCreate: !dest.Exists,
		NextBase: TreeSnapshot{
			Root:   opts.DestRoot,
			Exists: true,
		},
	}

	seenNeed := make(map[string]struct{})
	addNeed := func(blob FetchBlob) {
		if _, dup := seenNeed[blob.SHA256]; !dup {
			seenNeed[blob.SHA256] = struct{}{}
			result.NeedBlobs = append(result.NeedBlobs, blob)
			result.Summary.BytesToTransfer += blob.Size
		}
	}

	for _, p := range allPaths {
		src, hasSrc := srcMap[p]
		dst, hasDst := dstMap[p]
		anc, hasAnc := ancMap[p]

		if hasSrc && src.Kind == "file" {
			result.Summary.TotalBytes += src.Size
		}

		// Case 0: Both sides deleted an ancestor entry -> converged deleted (not a conflict!).
		if !hasSrc && !hasDst {
			continue
		}

		// Case 1: Both source and dest already match -> converged!
		if hasSrc && hasDst && sameEntry(src, dst) {
			result.Summary.Unchanged++
			result.NextBase.Entries = append(result.NextBase.Entries, src)
			continue
		}

		// Determine three-way change flags relative to ancestor V0.
		srcChanged := (!hasAnc && hasSrc) || (hasAnc && !hasSrc) || (hasAnc && hasSrc && !sameEntry(src, anc))
		dstChanged := (!hasAnc && hasDst) || (hasAnc && !hasDst) || (hasAnc && hasDst && !sameEntry(dst, anc))

		// Subtree conflict check: if dest has a directory with modified/new children, and source
		// deletes it or flips it to a non-directory, mark dstChanged to guard against silent subtree loss.
		if hasDst && dst.Kind == "dir" && dirtyDstParents[p] && (!hasSrc || src.Kind != "dir") {
			dstChanged = true
		}

		// Case 2: Source did not change since V0, only dest changed -> preserve dest, do NOT advance NextBase!
		if hasAnc && !srcChanged && dstChanged && !opts.Clean {
			result.Summary.Unchanged++
			result.NextBase.Entries = append(result.NextBase.Entries, anc)
			continue
		}

		// Case 3: Both sides changed in incompatible ways -> Conflict!
		// Note: --clean mirrors deletions of untracked dest files, but NEVER silently overrides two-sided conflicts without --force!
		if srcChanged && dstChanged && !opts.Force {
			if hasSrc && hasDst && src.Kind == "dir" && dst.Kind == "dir" {
				result.Summary.Unchanged++
				result.NextBase.Entries = append(result.NextBase.Entries, src)
				continue
			}
			reason := "modified on both sides since last sync"
			if !hasAnc {
				reason = "exists with different content on destination without prior baseline"
			} else if !hasSrc {
				reason = "deleted on source but modified on destination"
			} else if !hasDst {
				reason = "modified on source but deleted on destination"
			}
			result.Conflicts = append(result.Conflicts, Conflict{Path: p, Reason: reason})
			result.Changes = append(result.Changes, DiffEntry{Path: p, Action: "conflict", Size: src.Size})
			if hasAnc {
				result.NextBase.Entries = append(result.NextBase.Entries, anc)
			}
			continue
		}

		// Case 4: Entry absent on source.
		if !hasSrc {
			if hasDst && (hasAnc || opts.Clean) {
				result.Plan.Ops = append(result.Plan.Ops, ApplyOp{Op: "delete", Path: p})
				result.Changes = append(result.Changes, DiffEntry{Path: p, Action: "delete", Size: dst.Size})
				result.Summary.Deleted++
				// Converged deleted: omitted from NextBase.
			} else if hasDst {
				// Destination-only untracked file preserved in merge mode: do NOT put into NextBase!
				result.Summary.Unchanged++
			}
			continue
		}

		// Case 5: Entry present on source -> propagate to dest (will converge to src).
		result.NextBase.Entries = append(result.NextBase.Entries, src)
		switch src.Kind {
		case "dir":
			if hasDst && dst.Kind == "dir" {
				result.Summary.Unchanged++
				continue
			}
			result.Plan.Ops = append(result.Plan.Ops, ApplyOp{Op: "mkdir", Path: p, Mode: src.Mode})
			if !hasDst {
				result.Changes = append(result.Changes, DiffEntry{Path: p, Action: "add"})
				result.Summary.Added++
			} else {
				result.Changes = append(result.Changes, DiffEntry{Path: p, Action: "modify"})
				result.Summary.Modified++
			}

		case "symlink":
			result.Plan.Ops = append(result.Plan.Ops, ApplyOp{Op: "symlink", Path: p, Target: src.Target})
			action := "modify"
			if !hasDst {
				action = "add"
				result.Summary.Added++
			} else {
				result.Summary.Modified++
			}
			result.Changes = append(result.Changes, DiffEntry{Path: p, Action: action})

		case "file":
			if hasDst && sameContent(src, dst) {
				result.Plan.Ops = append(result.Plan.Ops, ApplyOp{Op: "chmod", Path: p, Mode: src.Mode})
				result.Changes = append(result.Changes, DiffEntry{Path: p, Action: "chmod", Size: src.Size})
				result.Summary.Modified++
				continue
			}

			// Zero-byte copy_local if another path on destination already has the exact same SHA-256.
			if existingPath, ok := dstBySHA[src.SHA256]; ok {
				result.Plan.Ops = append(result.Plan.Ops, ApplyOp{
					Op:         "copy_local",
					Path:       p,
					SourcePath: existingPath,
					Mode:       src.Mode,
					Size:       src.Size,
					SHA256:     src.SHA256,
				})
				result.Changes = append(result.Changes, DiffEntry{Path: p, Action: "copy_local", Size: src.Size})
				result.Summary.CopiedLocal++
				continue
			}

			// Level 2: Large file with FastCDC chunks -> reuse matching chunks on destination.
			if len(src.Chunks) > 0 {
				reused := 0
				for _, c := range src.Chunks {
					if _, ok := dstChunks[c.SHA256]; ok {
						reused++
					}
				}
				if reused > 0 {
					assemble := make([]AssembleChunk, 0, len(src.Chunks))
					for _, c := range src.Chunks {
						if loc, ok := dstChunks[c.SHA256]; ok {
							assemble = append(assemble, AssembleChunk{
								Source:     "remote",
								SourcePath: loc.path,
								Offset:     loc.offset,
								Size:       c.Size,
								SHA256:     c.SHA256,
							})
							result.Summary.ChunksReused++
						} else {
							assemble = append(assemble, AssembleChunk{
								Source: "stream",
								Size:   c.Size,
								SHA256: c.SHA256,
							})
							addNeed(FetchBlob{
								Path:   p,
								Offset: c.Offset,
								Size:   uint64(c.Size),
								SHA256: c.SHA256,
							})
							result.Summary.ChunksToTransfer++
						}
					}
					result.Plan.Ops = append(result.Plan.Ops, ApplyOp{
						Op:     "assemble_chunks",
						Path:   p,
						Mode:   src.Mode,
						Size:   src.Size,
						SHA256: src.SHA256,
						Chunks: assemble,
					})
					if !hasDst {
						result.Summary.Added++
						result.Changes = append(result.Changes, DiffEntry{Path: p, Action: "add", Size: src.Size})
					} else {
						result.Summary.Modified++
						result.Changes = append(result.Changes, DiffEntry{Path: p, Action: "modify", Size: src.Size})
					}
					continue
				}
			}

			// Level 1: Whole file transfer (deduplicated by SHA-256 across the stream).
			result.Plan.Ops = append(result.Plan.Ops, ApplyOp{
				Op:     "put_file",
				Path:   p,
				Mode:   src.Mode,
				Size:   src.Size,
				SHA256: src.SHA256,
			})
			addNeed(FetchBlob{
				Path:   p,
				Offset: 0,
				Size:   src.Size,
				SHA256: src.SHA256,
			})
			if !hasDst {
				result.Summary.Added++
				result.Changes = append(result.Changes, DiffEntry{Path: p, Action: "add", Size: src.Size})
			} else {
				result.Summary.Modified++
				result.Changes = append(result.Changes, DiffEntry{Path: p, Action: "modify", Size: src.Size})
			}
		}
	}
	return result
}

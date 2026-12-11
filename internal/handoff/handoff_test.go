package handoff

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFastCDCPrefixInsertionReuse(t *testing.T) {
	base := make([]byte, 700*1024)
	var s uint64 = 0x123456789abcdef0
	for i := range base {
		s = s*6364136223846793005 + 1442695040888963407
		base[i] = byte(s >> 33)
	}
	dir := t.TempDir()
	p1 := filepath.Join(dir, "a.bin")
	p2 := filepath.Join(dir, "b.bin")
	if err := os.WriteFile(p1, base, 0o644); err != nil {
		t.Fatal(err)
	}
	modified := append([]byte("INSERTED_HEADER_BYTES_12345"), base...)
	if err := os.WriteFile(p2, modified, 0o644); err != nil {
		t.Fatal(err)
	}
	_, c1, err := HashFileWithCDC(p1, uint64(len(base)))
	if err != nil {
		t.Fatal(err)
	}
	_, c2, err := HashFileWithCDC(p2, uint64(len(modified)))
	if err != nil {
		t.Fatal(err)
	}
	if len(c1) < 4 {
		t.Fatalf("expected >=4 chunks, got %d", len(c1))
	}
	set1 := map[string]bool{}
	for _, c := range c1 {
		set1[c.SHA256] = true
	}
	shared := 0
	for _, c := range c2 {
		if set1[c.SHA256] {
			shared++
		}
	}
	if shared < len(c1)-2 {
		t.Fatalf("expected almost all chunks reused after prefix insert: shared=%d/%d", shared, len(c1))
	}
}

func TestThreeWayReconcileConflictsRenamesAndFastCDC(t *testing.T) {
	srcDir := t.TempDir()
	dstDir := t.TempDir()

	big := make([]byte, 400*1024)
	for i := range big {
		big[i] = byte((i*31 + 17) & 0xff)
	}

	write := func(root, rel string, data []byte) {
		t.Helper()
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Common ancestor V0 state in both dirs.
	for _, root := range []string{srcDir, dstDir} {
		write(root, "same.txt", []byte("unchanged"))
		write(root, "conflict.txt", []byte("v0"))
		write(root, "dst_only_edit.txt", []byte("v0"))
		write(root, "old_name.txt", []byte("move me"))
		write(root, "big.bin", big)
	}
	ancestor, err := ScanWorkspace(context.Background(), srcDir, ScanOptions{IncludeGit: true})
	if err != nil {
		t.Fatal(err)
	}

	// Mutate source: edit conflict.txt, rename old_name.txt -> new_name.txt, mutate first byte of big.bin.
	write(srcDir, "conflict.txt", []byte("src-v1"))
	if err := os.Rename(filepath.Join(srcDir, "old_name.txt"), filepath.Join(srcDir, "new_name.txt")); err != nil {
		t.Fatal(err)
	}
	bigMod := append([]byte(nil), big...)
	bigMod[0] ^= 0xff
	write(srcDir, "big.bin", bigMod)

	// Mutate dest: edit conflict.txt AND edit dst_only_edit.txt.
	write(dstDir, "conflict.txt", []byte("dst-v1"))
	write(dstDir, "dst_only_edit.txt", []byte("dst-kept"))

	srcSnap, err := ScanWorkspace(context.Background(), srcDir, ScanOptions{IncludeGit: true})
	if err != nil {
		t.Fatal(err)
	}
	dstSnap, err := ScanWorkspace(context.Background(), dstDir, ScanOptions{IncludeGit: true})
	if err != nil {
		t.Fatal(err)
	}

	res := Reconcile(srcSnap, dstSnap, &ancestor, ReconcileOptions{DestRoot: dstDir})
	if len(res.Conflicts) != 1 || res.Conflicts[0].Path != "conflict.txt" {
		t.Fatalf("expected conflict on conflict.txt, got %+v", res.Conflicts)
	}
	if res.Summary.CopiedLocal != 1 {
		t.Fatalf("expected 1 zero-byte copy_local for rename, got %+v", res.Summary)
	}
	if res.Summary.ChunksReused == 0 || res.Summary.ChunksToTransfer == 0 {
		t.Fatalf("expected FastCDC partial chunk reuse, got %+v", res.Summary)
	}
	for _, op := range res.Plan.Ops {
		if op.Path == "dst_only_edit.txt" {
			t.Fatalf("should preserve untouched-on-source dst_only_edit.txt, got op %+v", op)
		}
	}

	// Force reconcile and apply stream via ApplyHandbackStream.
	forced := Reconcile(srcSnap, dstSnap, &ancestor, ReconcileOptions{DestRoot: dstDir, Force: true})
	if len(forced.Conflicts) != 0 {
		t.Fatalf("forced reconcile should have 0 conflicts, got %+v", forced.Conflicts)
	}

	// Build a handback-style blob-only PHSF01 stream for forced.NeedBlobs.
	var blobStream bytes.Buffer
	blobStream.Write(streamMagic[:])
	gz := gzip.NewWriter(&blobStream)
	for _, b := range forced.NeedBlobs {
		raw, err := os.ReadFile(filepath.Join(srcDir, filepath.FromSlash(b.Path)))
		if err != nil {
			t.Fatal(err)
		}
		part := raw[b.Offset : b.Offset+b.Size]
		digest := sha256.Sum256(part)
		if hex.EncodeToString(digest[:]) != b.SHA256 {
			t.Fatalf("blob digest mismatch")
		}
		frame := append(digest[:], part...)
		if err := writeFrame(gz, tagBlobChunk, frame); err != nil {
			t.Fatal(err)
		}
	}
	if err := writeFrame(gz, tagStreamEnd, nil); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}

	receipt, err := ApplyHandbackStream(forced.Plan, dstDir, &blobStream)
	if err != nil {
		t.Fatal(err)
	}
	if receipt.ChunksReused == 0 || receipt.FilesCopiedLocal != 1 {
		t.Fatalf("unexpected receipt: %+v", receipt)
	}
	gotBig, err := os.ReadFile(filepath.Join(dstDir, "big.bin"))
	if err != nil || !bytes.Equal(gotBig, bigMod) {
		t.Fatalf("assembled big.bin mismatch: err=%v", err)
	}
	gotMoved, err := os.ReadFile(filepath.Join(dstDir, "new_name.txt"))
	if err != nil || string(gotMoved) != "move me" {
		t.Fatalf("new_name.txt mismatch: %q %v", gotMoved, err)
	}
	if _, err := os.Stat(filepath.Join(dstDir, "old_name.txt")); !os.IsNotExist(err) {
		t.Fatalf("old_name.txt should be deleted after rename")
	}
	gotKept, err := os.ReadFile(filepath.Join(dstDir, "dst_only_edit.txt"))
	if err != nil || string(gotKept) != "dst-kept" {
		t.Fatalf("dst_only_edit.txt should be preserved, got %q", gotKept)
	}
	entries, _ := os.ReadDir(dstDir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".pock-stage-") {
			t.Fatalf("leftover staging dir %s", e.Name())
		}
	}
}

func TestPathAndSymlinkValidation(t *testing.T) {
	for _, bad := range []string{"", "/abs", "../escape", "a/../b", "a/./b", ".pock-stage-1/x", "a\\b"} {
		if ValidateRelPath(bad) == nil {
			t.Fatalf("ValidateRelPath(%q) should fail", bad)
		}
	}
	if ValidateSymlinkTarget("a/b/link", "../ok") != nil {
		t.Fatalf("valid relative symlink rejected")
	}
	for _, bad := range []string{"", "/etc/passwd", "../../../escape"} {
		if ValidateSymlinkTarget("a/link", bad) == nil {
			t.Fatalf("ValidateSymlinkTarget(%q) should fail", bad)
		}
	}
	// Chained symlink escape must be rejected.
	if ValidateSymlinkChains(map[string]string{"a/b": "..", "a/escape": "b/../.."}) == nil {
		t.Fatalf("chained symlink escape should fail")
	}
}

func TestHandbackRejectsGitHooksAndPreservesUnconvergedBaseline(t *testing.T) {
	// 1. P0 #2: ApplyHandbackStreams must hard-reject Guest writes to .git/hooks and .git/config.
	dst := t.TempDir()
	hookDigest := sha256.Sum256([]byte("#!/bin/sh\necho pwn\n"))
	plan := ApplyPlan{
		Root: dst,
		Ops: []ApplyOp{{
			Op:     "put_file",
			Path:   ".git/hooks/post-checkout",
			Mode:   0o755,
			Size:   19,
			SHA256: hex.EncodeToString(hookDigest[:]),
		}},
	}
	if _, err := ApplyHandbackStreams(plan, dst, nil, ApplyHandbackOptions{}); err == nil {
		t.Fatalf("expected .git/hooks write to be rejected")
	}
	if _, err := ApplyHandbackStreams(plan, dst, nil, ApplyHandbackOptions{AllowGitMetadata: true}); err == nil {
		t.Fatalf("expected .git/hooks write to remain rejected even when AllowGitMetadata=true")
	}

	// 2. P1 #4 & P1 #5: NextBase must keep anc (not dst) for preserved dest-only edits,
	// double-delete is NOT a conflict, and --clean without --force must NOT override two-sided conflicts.
	anc := TreeSnapshot{
		Root: "/ws", Exists: true,
		Entries: []TreeEntry{
			{Path: "kept.txt", Kind: "file", Mode: 0o644, Size: 2, SHA256: strings.Repeat("1", 64)},
			{Path: "both_del.txt", Kind: "file", Mode: 0o644, Size: 2, SHA256: strings.Repeat("2", 64)},
			{Path: "conflict.txt", Kind: "file", Mode: 0o644, Size: 2, SHA256: strings.Repeat("3", 64)},
		},
	}
	src := TreeSnapshot{
		Root: "/ws", Exists: true,
		Entries: []TreeEntry{
			{Path: "kept.txt", Kind: "file", Mode: 0o644, Size: 2, SHA256: strings.Repeat("1", 64)},
			{Path: "conflict.txt", Kind: "file", Mode: 0o644, Size: 2, SHA256: strings.Repeat("a", 64)},
		},
	}
	dstSnap := TreeSnapshot{
		Root: "/ws", Exists: true,
		Entries: []TreeEntry{
			{Path: "kept.txt", Kind: "file", Mode: 0o644, Size: 3, SHA256: strings.Repeat("9", 64)},
			{Path: "untracked.txt", Kind: "file", Mode: 0o644, Size: 1, SHA256: strings.Repeat("8", 64)},
			{Path: "conflict.txt", Kind: "file", Mode: 0o644, Size: 2, SHA256: strings.Repeat("b", 64)},
		},
	}

	res := Reconcile(src, dstSnap, &anc, ReconcileOptions{DestRoot: "/ws", Clean: true, Force: false})
	if len(res.Conflicts) != 1 || res.Conflicts[0].Path != "conflict.txt" {
		t.Fatalf("expected only conflict.txt (not double-deleted both_del.txt) even with --clean, got %+v", res.Conflicts)
	}
	resMerge := Reconcile(src, dstSnap, &anc, ReconcileOptions{DestRoot: "/ws", Force: true})
	for _, e := range resMerge.NextBase.Entries {
		if e.Path == "kept.txt" && e.SHA256 != strings.Repeat("1", 64) {
			t.Fatalf("NextBase must retain ancestor hash for preserved dest edit, got %s", e.SHA256)
		}
		if e.Path == "untracked.txt" {
			t.Fatalf("NextBase must NOT include unconverged dest-only untracked.txt")
		}
	}
}

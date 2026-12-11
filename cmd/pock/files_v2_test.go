package main

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

func TestFilesV2RecursiveCopyNegotiatesGuestHomeAndPreservesBasename(t *testing.T) {
	const machineID = "vm_1234567890abcdef"
	const receiptID = "original-copy"
	dst := filepath.Join(t.TempDir(), "tree")
	if err := os.MkdirAll(filepath.Join(dst, "empty"), 0750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dst, "binary"), []byte{0, 0xff, 1}, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(dst, "binary"), filepath.Join(dst, "linked")); err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/machines/"+machineID, func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(machine{ID: machineID, Revision: 3})
	})
	base := "/v1/" + filesV2Base(machineID)
	mux.HandleFunc("GET "+base+"/capabilities", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"version":2,"home":"/home/guest","max_archive_entries":256,"max_upload_bytes":262144}`)
	})
	mux.HandleFunc("GET "+base+"/stat", func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("path"); got != "/home/guest/incoming" {
			t.Errorf("stat path = %q", got)
		}
		_, _ = io.WriteString(w, `{"type":"directory"}`)
	})
	mux.HandleFunc("PUT "+base+"/archive", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("path") != "/home/guest/incoming" ||
			r.URL.Query().Get("overwrite") != "reject" || r.Header.Get("If-Match") != `"3"` ||
			r.Header.Get("Idempotency-Key") != receiptID || r.Header.Get("If-Control-Epoch") != "epoch" {
			t.Errorf("unexpected archive upload: %s %v", r.URL, r.Header)
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		hash := sha256.Sum256(body)
		if got := r.Header.Get("X-Content-Sha256"); got != hex.EncodeToString(hash[:]) {
			t.Errorf("archive digest = %q", got)
		}
		reader := tar.NewReader(bytes.NewReader(body))
		members := []string{}
		for {
			header, err := reader.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Error(err)
				return
			}
			members = append(members, strings.TrimSuffix(header.Name, "/"))
			if header.Name == "tree/linked" && (header.Typeflag != tar.TypeLink || header.Linkname != "tree/binary") {
				t.Errorf("source hardlink did not retain its archive link: %+v", header)
			}
		}
		if got := strings.Join(members, ","); got != "tree,tree/binary,tree/empty,tree/linked" {
			t.Errorf("archive members = %q", got)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"state": "completed", "id": receiptID,
			"bytes": len(body), "sha256": hex.EncodeToString(hash[:])})
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	cli := &client{origin: server.URL, token: "test", epoch: "epoch", key: receiptID, jsonOutput: true}
	group := &cobra.Command{Use: "files"}
	cli.addFilesV2(group)
	var output bytes.Buffer
	group.SetOut(&output)
	group.SetErr(&output)
	group.SetArgs([]string{"cp", "-r", dst, machineID + ":~/incoming"})
	if err := group.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("files cp: %v\n%s", err, &output)
	}
	if !strings.Contains(output.String(), receiptID) {
		t.Fatalf("missing transfer receipt: %s", &output)
	}
}

func TestFilesV2ArchivePreservesLinksWithinSelectedRoot(t *testing.T) {
	var fixture bytes.Buffer
	writer := tar.NewWriter(&fixture)
	for _, header := range []*tar.Header{
		{Name: "tree", Typeflag: tar.TypeDir, Mode: 0755},
		{Name: "tree/folder", Typeflag: tar.TypeDir, Mode: 0755},
		{Name: "tree/file", Typeflag: tar.TypeReg, Mode: 0600, Size: 0},
		{Name: "tree/hard", Typeflag: tar.TypeLink, Linkname: "tree/file"},
		{Name: "tree/folder/soft", Typeflag: tar.TypeSymlink, Linkname: "../file"},
	} {
		if err := writer.WriteHeader(header); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	dst := t.TempDir()
	if err := fileV2ExtractTar(&fixture, dst, "tree"); err != nil {
		t.Fatal(err)
	}
	regular, err := os.Stat(filepath.Join(dst, "tree", "file"))
	if err != nil {
		t.Fatal(err)
	}
	linked, err := os.Stat(filepath.Join(dst, "tree", "hard"))
	if err != nil || !os.SameFile(regular, linked) {
		t.Fatalf("lost hardlink: %v", err)
	}
	target, err := os.Readlink(filepath.Join(dst, "tree", "folder", "soft"))
	if err != nil || target != "../file" {
		t.Fatalf("incorrect symlink %q: %v", target, err)
	}
}

func TestFilesV2ArchiveRejectsLinksOutsideSelectedRoot(t *testing.T) {
	if err := fileV2ValidateLinks("tree", map[string]string{
		"tree/a/b/up": "../..", "tree/a/b/invalid": "up/../neighbor",
	}); err == nil {
		t.Fatal("accepted a link chain outside the selected root")
	}
}

func TestFilesV2DirectoryPublicationRejectsOrReplaces(t *testing.T) {
	base := t.TempDir()
	old := filepath.Join(base, "old")
	incoming := filepath.Join(base, "incoming")
	for dir, marker := range map[string]string{old: "old_marker", incoming: "new_marker"} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, marker), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := publishFilesV2Directory(incoming, old, false); !errors.Is(err, os.ErrExist) {
		t.Fatalf("expected an intact conflict: %v", err)
	}
	if err := publishFilesV2Directory(incoming, old, true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(old, "new_marker")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(incoming, "old_marker")); err != nil {
		t.Fatal(err)
	}
}

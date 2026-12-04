package deployops

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestStreamingDownloadRetriesAndReportsProgress(t *testing.T) {
	payload := bytes.Repeat([]byte("release"), 8192)
	var attempts atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/asset" {
			http.Redirect(w, r, "/asset", http.StatusFound)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		if attempts.Add(1) == 1 {
			w.Write([]byte("partial"))
			return
		}
		for part := range 3 {
			start := len(payload) * part / 3
			end := len(payload) * (part + 1) / 3
			w.Write(payload[start:end])
			w.(http.Flusher).Flush()
			if part < 2 {
				time.Sleep(230 * time.Millisecond)
			}
		}
	}))
	defer server.Close()
	client := server.Client()
	client.CheckRedirect = releaseClient.CheckRedirect
	var progress []Progress
	e := engine{ctx: t.Context(), client: client, progress: func(p Progress) {
		progress = append(progress, p)
	}}
	dir := t.TempDir()
	dst := filepath.Join(dir, "asset")
	if err := e.download(server.URL+"/release", dst, 0); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(dst)
	if err != nil || !bytes.Equal(got, payload) || attempts.Load() != 2 {
		t.Fatalf("retry did not replace the partial file: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("download leftovers: %v, %v", entries, err)
	}
	last := progress[len(progress)-1]
	if !last.Complete || last.Bytes != int64(len(payload)) || last.Total != last.Bytes || last.BytesPerSecond <= 0 {
		t.Fatal(last)
	}
	for _, p := range progress {
		if p.Bytes > 0 && p.Bytes < p.Total && p.BytesPerSecond > 0 {
			return
		}
	}
	t.Fatalf("no intermediate progress: %+v", progress)
}

func TestDownloadUnknownLengthAndCancellation(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.(http.Flusher).Flush()
		if r.URL.Path == "/stall" {
			<-r.Context().Done()
			return
		}
		io.WriteString(w, "stream")
	}))
	defer server.Close()
	var last Progress
	e := engine{ctx: t.Context(), client: releaseClient, progress: func(p Progress) { last = p }}
	dir := t.TempDir()
	dst := filepath.Join(dir, "asset")
	if err := e.download(server.URL, dst, 0); err != nil || last.Total >= 0 || !last.Complete || last.Bytes != 6 {
		t.Fatal(err, last)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	e.ctx, e.progress = ctx, func(p Progress) {
		if p.Total < 0 {
			cancel()
		}
	}
	if err := e.download(server.URL+"/stall", dst, 0); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 || read(dst) != "stream" {
		t.Fatalf("cancellation damaged the destination or left a temp file: %v", entries)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func fixtureClient(server *httptest.Server) *http.Client {
	return &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host != "github.com" || req.URL.Scheme != "https" {
			return nil, fmt.Errorf("unexpected URL %s", req.URL)
		}
		local := req.Clone(req.Context())
		local.URL.Host = server.Listener.Addr().String()
		return server.Client().Transport.RoundTrip(local)
	})}
}

func TestKernelAutoDownloadVerifiesBeforeApply(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("ARTIFACTS_DIR", "")
	bin := t.TempDir()
	// Capture exactly what the embedded wizard would receive. Never execute a boot command.
	stub := `#!/bin/sh
if [ "$3" = "--find-deb" ]; then exec /bin/bash "$@"; fi
test "$1" = "-s" && test "$2" = "--" && test "$3" = "--apply" && test "$4" = "--deb" || exit 2
cat "$5" > "$KERNEL_CAPTURE"
printf '%s' "$5"
`
	if err := os.WriteFile(filepath.Join(bin, "bash"), []byte(stub), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	body := "kernel package fixture"
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(body)))
	for _, tc := range []struct {
		name, record   string
		valid, getsDeb bool
	}{
		{"valid", digest + "  " + kernelAsset + "\n", true, true},
		{"wrong digest", strings.Repeat("0", 64) + "  " + kernelAsset, false, true},
		{"wrong filename", digest + "  other.deb", false, false},
		{"invalid hex", strings.Repeat("g", 64) + "  " + kernelAsset, false, false},
		{"extra record", digest + "  " + kernelAsset + "\n" + digest + "  other.deb", false, false},
		{"oversized", strings.Repeat(" ", 4096) + digest + "  " + kernelAsset, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			capture := filepath.Join(t.TempDir(), "applied")
			t.Setenv("KERNEL_CAPTURE", capture)
			staging := t.TempDir()
			t.Setenv("TMPDIR", staging)
			const base = "/example/repo/releases/download/vfixture/"
			var gotDeb atomic.Bool
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case base + kernelAsset + ".sha256":
					io.WriteString(w, tc.record)
				case base + kernelAsset:
					gotDeb.Store(true)
					io.WriteString(w, body)
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			client := fixtureClient(server)
			o := Defaults()
			o.Repo, o.Tag, o.Apply = "example/repo", "vfixture", true
			e := engine{ctx: t.Context(), client: client, o: o}
			err := e.installKernel(t.TempDir())
			if (err == nil) != tc.valid || gotDeb.Load() != tc.getsDeb || exists(capture) != tc.valid {
				t.Fatalf("err=%v, fetched=%v, applied=%v", err, gotDeb.Load(), exists(capture))
			}
			if tc.valid && (read(capture) != body || filepath.Base(e.output) != kernelAsset) {
				t.Fatal("wizard did not receive verified asset", e.output)
			}
			entries, err := os.ReadDir(staging)
			if err != nil || len(entries) != 0 {
				t.Fatalf("staging not cleaned: %v, %v", entries, err)
			}
		})
	}
}

func TestKernelLocalSearch(t *testing.T) {
	cwd := t.TempDir()
	t.Chdir(cwd)
	root := t.TempDir()
	t.Setenv("ARTIFACTS_DIR", root)
	if err := os.Mkdir(filepath.Join(root, "kernel"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{filepath.Join(cwd, kernelAsset), filepath.Join(root, "kernel", kernelAsset)} {
		if err := os.WriteFile(path, []byte("local"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, want := range []string{filepath.Join(root, "kernel", kernelAsset), filepath.Join(cwd, kernelAsset), ""} {
		e := engine{ctx: t.Context()}
		got, err := runKernelWizard(e.ctx, e.o.Artifacts, "--find-deb")
		if err != nil || got != want {
			t.Fatal(got, err, want)
		}
		if want != "" {
			if err := os.Remove(want); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestDownloadResumesWithValidator(t *testing.T) {
	for _, ignoreRange := range []bool{false, true} {
		t.Run(fmt.Sprintf("ignore_range_%t", ignoreRange), func(t *testing.T) {
			var attempts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if attempts.Add(1) == 1 {
					w.Header().Set("Content-Length", "6")
					w.Header().Set("ETag", `"v1"`)
					io.WriteString(w, "abc")
					return
				}
				if r.Header.Get("Range") != "bytes=3-" || r.Header.Get("If-Range") != `"v1"` {
					t.Error("missing validated range request", r.Header)
				}
				if ignoreRange {
					io.WriteString(w, "uvwxyz")
					return
				}
				w.Header().Set("Content-Range", "bytes 3-5/6")
				w.WriteHeader(http.StatusPartialContent)
				io.WriteString(w, "def")
			}))
			defer server.Close()
			e := engine{ctx: t.Context(), client: releaseClient}
			dst := filepath.Join(t.TempDir(), "asset")
			err := e.download(server.URL, dst, 0)
			want := "abcdef"
			if ignoreRange {
				want = "uvwxyz"
			}
			if err != nil || read(dst) != want || attempts.Load() != 2 {
				t.Fatal(err, read(dst), attempts.Load())
			}
		})
	}
}

func TestReleaseFetchVerifiesAndExtractsWithProgress(t *testing.T) {
	src := t.TempDir()
	top := filepath.Join(src, "release")
	if err := os.Mkdir(top, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(top, "platformd"), []byte("fixture binary"), 0755); err != nil {
		t.Fatal(err)
	}
	tarball, err := exec.Command("tar", "-C", src, "-czf", "-", "release").Output()
	if err != nil {
		t.Fatal(err)
	}
	const name = "deepfork-smolvm-vtest-linux-amd64.tar.gz"
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/example/repo/releases/download/vtest/" + name + ".sha256":
			fmt.Fprintf(w, "%x  %s\n", sha256.Sum256(tarball), name)
		case "/example/repo/releases/download/vtest/" + name:
			w.Write(tarball)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	var phases []string
	e := engine{ctx: t.Context(), client: fixtureClient(server), o: Options{Repo: "example/repo", Tag: "vtest", Lang: "zh"},
		progress: func(p Progress) {
			if p.Complete {
				phases = append(phases, p.Phase)
				if !strings.HasSuffix(p.Phase, ".sha256") && (p.Bytes != int64(len(tarball)) || p.Total != p.Bytes) {
					t.Error("incorrect compressed size", p)
				}
			}
		}}
	base := t.TempDir()
	dest := filepath.Join(base, "build-artifacts")
	if err := e.fetchRelease(dest); err != nil {
		t.Fatal(err)
	}
	if e.art != dest || read(filepath.Join(dest, "platformd")) != "fixture binary" {
		t.Fatal("release not installed")
	}
	want := []string{"正在下载 " + name + ".sha256", "正在下载 " + name, "校验 SHA-256 完整性…", "解压发布包…"}
	if !slices.Equal(phases, want) {
		t.Fatal(phases)
	}
}

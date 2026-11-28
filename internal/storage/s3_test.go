package storage

import (
	"bytes"
	"context"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
)

type siloFixture struct {
	mu           sync.Mutex
	objects      map[string][]byte
	activePart   []byte
	aborts       int
	failPart     bool
	forceIfMatch bool
	failRange    bool
	wrongRange   bool
	rangeReads   int
}

const testScope = "/capture-bucket/limited/archive/"

func startSilo(t *testing.T) (*Provider, *siloFixture) {
	t.Helper()
	fixture := &siloFixture{objects: make(map[string][]byte)}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, testScope) ||
			!strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential=controlled/") ||
			!strings.Contains(r.Header.Get("Authorization"), "/test-region/s3/aws4_request") ||
			r.Header.Get("X-Amz-Security-Token") != "controlled-session" {
			http.Error(w, "bad scope", http.StatusUnauthorized)
			return
		}
		key := strings.TrimPrefix(r.URL.Path, testScope)
		body, err := io.ReadAll(r.Body)
		if err != nil || r.Header.Get("X-Amz-Content-Sha256") != strings.TrimPrefix(digest(body), "sha256:") {
			http.Error(w, "bad body digest", http.StatusBadRequest)
			return
		}
		fixture.mu.Lock()
		defer fixture.mu.Unlock()
		if r.URL.Query().Has("uploads") {
			fixture.activePart = nil
			io.WriteString(w, "<InitiateMultipartUploadResult><UploadId>p+/=</UploadId></InitiateMultipartUploadResult>")
			return
		}
		if r.URL.Query().Has("uploadId") {
			if r.URL.Query().Get("uploadId") != "p+/=" {
				http.Error(w, "bad upload id", http.StatusBadRequest)
				return
			}
			switch r.Method {
			case http.MethodPut:
				if fixture.failPart {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				fixture.activePart = append(fixture.activePart, body...)
				w.Header().Set("ETag", `"not-a-sha256"`)
			case http.MethodDelete:
				fixture.aborts++
				fixture.activePart = nil
				w.WriteHeader(http.StatusNoContent)
			case http.MethodPost:
				if r.Header.Get("If-None-Match") != "*" || !strings.Contains(string(body), "not-a-sha256") {
					http.Error(w, "bad completion", http.StatusBadRequest)
					return
				}
				if _, exists := fixture.objects[key]; fixture.forceIfMatch || exists {
					io.WriteString(w, "<Error><Code>PreconditionFailed</Code></Error>")
					return
				}
				fixture.objects[key] = fixture.activePart
				io.WriteString(w, "<CompleteMultipartUploadResult/>")
			}
			return
		}
		switch r.Method {
		case http.MethodGet:
			object, exists := fixture.objects[key]
			if !exists {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			if span := r.Header.Get("Range"); span != "" {
				var start, end int
				if items, err := fmt.Sscanf(span, "bytes=%d-%d", &start, &end); err != nil || items != 2 ||
					start < 0 || end < start || end >= len(object) || !strings.Contains(r.Header.Get("Authorization"), "SignedHeaders=host;range;") {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				fixture.rangeReads++
				if fixture.failRange {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				total := len(object)
				if fixture.wrongRange {
					total++
				}
				w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, total))
				w.Header().Set("Content-Length", strconv.Itoa(end-start+1))
				w.WriteHeader(http.StatusPartialContent)
				w.Write(object[start : end+1])
				return
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(object)))
			w.Header().Set("ETag", `"not-a-sha256"`)
			w.Write(object)
		case http.MethodPut:
			if r.Header.Get("If-None-Match") != "*" ||
				!strings.Contains(r.Header.Get("Authorization"), "SignedHeaders=host;if-none-match;") {
				http.Error(w, "missing signed conditional", http.StatusBadRequest)
				return
			}
			if _, exists := fixture.objects[key]; exists {
				w.WriteHeader(http.StatusPreconditionFailed)
				return
			}
			fixture.objects[key] = body
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(server.Close)
	stage := t.TempDir()
	ca := filepath.Join(stage, "silo-ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEST_SILO_ACCESS", "controlled")
	t.Setenv("TEST_SILO_SECRET", "controlled-secret")
	t.Setenv("TEST_SILO_TOKEN", "controlled-session")
	provider, err := NewS3(S3Config{
		Endpoint: server.URL, Region: "test-region", Bucket: "capture-bucket", Prefix: "limited/archive",
		AddressStyle: "path", Version: "controlled", CAFile: ca, StageDir: stage,
		AccessKeyIDEnv: "TEST_SILO_ACCESS", SecretAccessKeyEnv: "TEST_SILO_SECRET", SessionTokenEnv: "TEST_SILO_TOKEN",
	})
	if err != nil {
		t.Fatal(err)
	}
	return provider, fixture
}

func TestSiloClosureVerificationAndRetry(t *testing.T) {
	ctx := context.Background()
	provider, endpoint := startSilo(t)
	dir := t.TempDir()
	files := map[string][]byte{
		"blocks/g1/data":                   []byte("immutable-root"),
		"blocks/g2/data":                   []byte("immutable-volume"),
		"statepoints/point/.capture-owner": []byte("owner"),
		"statepoints/point/ram":            []byte("captured-ram"),
	}
	var names []string
	for name, data := range files {
		file := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, data, 0600); err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
	}
	members, err := ScanMembers(ctx, dir, names)
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := NewManifest(digest([]byte("bundle")), "reader:release-v1", []string{"g2", "g1"}, members)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := manifest.Ref()
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "restored")
	cancelled, cancel := context.WithCancel(ctx)
	_, err = provider.UploadClosure(cancelled, manifest, DirectorySource(dir), func(int64) error {
		cancel()
		return cancelled.Err()
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("interrupted upload: %v", err)
	}
	if _, err := provider.EnsureLocal(ctx, ref, target, nil, nil); !errors.Is(err, ErrMissing) {
		t.Fatalf("interrupted upload was published: %v", err)
	}
	commit, err := provider.UploadClosure(ctx, manifest, DirectorySource(dir), nil)
	if err != nil || !reflect.DeepEqual(commit.Ref, ref) || commit.RemoteCommittedAt.IsZero() {
		t.Fatalf("upload commit = %#v, %v", commit, err)
	}

	badReader := ref
	badReader.ReaderID = "different"
	if _, err := provider.EnsureLocal(ctx, badReader, target, nil, nil); !errors.Is(err, ErrIncompatible) {
		t.Fatalf("wrong reader was accepted: %v", err)
	}
	badBundle := ref
	badBundle.BundleDigest = digest([]byte("other bundle"))
	if _, err := provider.EnsureLocal(ctx, badBundle, target, nil, nil); !errors.Is(err, ErrIncompatible) {
		t.Fatalf("wrong Bundle was accepted: %v", err)
	}

	ram := "statepoints/point/ram"
	key := objectKey(members[ram].Digest)
	for _, test := range []struct {
		name string
		data []byte
		err  error
	}{
		{"missing", nil, ErrMissing},
		{"truncated", files[ram][:4], ErrDigest},
		{"same size corruption", bytes.Repeat([]byte{0}, len(files[ram])), ErrDigest},
	} {
		t.Run(test.name, func(t *testing.T) {
			endpoint.mu.Lock()
			if test.data == nil {
				delete(endpoint.objects, key)
			} else {
				endpoint.objects[key] = test.data
			}
			endpoint.mu.Unlock()
			if _, err := provider.EnsureLocal(ctx, ref, target, nil, nil); !errors.Is(err, test.err) {
				t.Fatalf("invalid object accepted: %v", err)
			}
			if _, err := os.Stat(target); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("invalid local stage published: %v", err)
			}
		})
	}
	endpoint.mu.Lock()
	endpoint.objects[key] = files[ram]
	endpoint.mu.Unlock()

	cancelled, cancel = context.WithCancel(ctx)
	_, err = provider.EnsureLocal(cancelled, ref, target, nil, func(int64) error {
		cancel()
		return cancelled.Err()
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("interrupted download: %v", err)
	}
	if _, err := os.Stat(target); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("interrupted download was published: %v", err)
	}
	verify := func(stage string) error {
		got, err := ScanMembers(ctx, stage, names)
		if err != nil || !reflect.DeepEqual(got, members) {
			return ErrDigest
		}
		return nil
	}
	if _, err := provider.EnsureLocal(ctx, ref, target, verify, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := provider.EnsureLocal(ctx, ref, target, verify, nil); err != nil {
		t.Fatalf("retry failed: %v", err)
	}
	if err := verify(target); err != nil {
		t.Fatal(err)
	}
	span, err := provider.ReadObjectRange(ctx, ref, ram, 2, 5)
	if err != nil {
		t.Fatal(err)
	}
	result, err := io.ReadAll(span)
	if err := errors.Join(err, span.Close()); err != nil || !bytes.Equal(result, files[ram][2:7]) {
		t.Fatalf("range = %q, %v", result, err)
	}
	if _, err := provider.ReadObjectRange(ctx, ref, ram, 100, 1); !errors.Is(err, ErrRange) {
		t.Fatalf("invalid range accepted: %v", err)
	}
}

func TestSiloMultipartUsesConditionalCompletionAndAborts(t *testing.T) {
	ctx := context.Background()
	provider, endpoint := startSilo(t)
	backend := provider.backend.(*s3Backend)
	key := objectKey(digest([]byte("multipart")))
	data := []byte("test part")
	endpoint.mu.Lock()
	endpoint.failPart = true
	endpoint.mu.Unlock()
	if err := backend.putMultipart(ctx, key, bytes.NewReader(data), int64(len(data))); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("failed part = %v", err)
	}
	endpoint.mu.Lock()
	aborts := endpoint.aborts
	endpoint.failPart = false
	endpoint.mu.Unlock()
	if aborts != 1 {
		t.Fatalf("failed multipart aborts = %d", aborts)
	}
	if err := backend.putMultipart(ctx, key, bytes.NewReader(data), int64(len(data))); err != nil {
		t.Fatal(err)
	}
	if err := backend.putMultipart(ctx, key, bytes.NewReader([]byte("different")), 9); !errors.Is(err, ErrConflict) {
		t.Fatalf("conditional completion = %v", err)
	}
	in, size, err := backend.Open(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	result, err := io.ReadAll(in)
	if err := errors.Join(err, in.Close()); err != nil || size != int64(len(data)) || !bytes.Equal(result, data) {
		t.Fatalf("existing multipart = %q, %v", result, err)
	}
}

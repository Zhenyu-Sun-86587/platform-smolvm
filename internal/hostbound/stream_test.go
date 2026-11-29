package hostbound

import (
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestExchangeStreamsBeforeEOFAndRedactsSplitValues(t *testing.T) {
	for _, encoding := range []string{"identity", "gzip"} {
		t.Run(encoding, func(t *testing.T) {
			const event = "data: first\n\n"
			secret := "secret-value-" + strings.Repeat("x", 2048)
			const cut = 11
			placeholder := "SMOLVM_SECRET_" + strings.Repeat("a", 64)
			binding := Binding{Value: []byte(secret), Placeholder: placeholder}
			release := make(chan struct{})
			resume := sync.OnceFunc(func() { close(release) })
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.Header().Set("Content-Encoding", encoding)
				var output io.Writer = w
				var zip *gzip.Writer
				if encoding == "gzip" {
					zip = gzip.NewWriter(w)
					output = zip
					defer zip.Close()
				}
				_, _ = io.WriteString(output, event+"data: "+secret[:cut])
				if zip != nil {
					_ = zip.Flush()
				}
				_ = http.NewResponseController(w).Flush()
				select {
				case <-release:
					_, _ = io.WriteString(output, secret[cut:]+"\n\n")
				case <-r.Context().Done():
				}
			}))
			defer origin.Close()
			defer resume()
			delivery := Delivery{client: origin.Client()}
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				out, err := http.NewRequestWithContext(r.Context(), r.Method, origin.URL, nil)
				if err != nil {
					t.Error(err)
					return
				}
				delivery.exchange(w, out, []Binding{binding})
			}))
			defer proxy.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, proxy.URL, nil)
			if err != nil {
				t.Fatal(err)
			}
			response, err := proxy.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			first := make([]byte, len(event))
			if _, err := io.ReadFull(response.Body, first); err != nil || string(first) != event {
				t.Fatalf("first SSE event did not arrive before upstream EOF: %q, %v", first, err)
			}
			resume()
			rest, err := io.ReadAll(response.Body)
			if err != nil || string(rest) != "data: "+placeholder+"\n\n" {
				t.Fatalf("chunked credential redaction failed: response length %d, %v", len(rest), err)
			}
		})
	}
}

func TestResponseFilterBoundsPlaceholderExpansion(t *testing.T) {
	filter := newResponseFilter(io.Discard, Binding{Value: []byte("x"), Placeholder: "replacement"})
	filter.written = responseLimit - 1
	if _, err := filter.Write([]byte("x")); err != errResponseLimit {
		t.Fatalf("replacement exceeded the response budget: %v", err)
	}
}

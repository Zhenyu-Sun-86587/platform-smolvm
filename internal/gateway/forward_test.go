package gateway

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// A backend applies a request and drops the connection before responding.
// The edge must never create a second backend connection to retry it.
func TestDroppedPOSTIsForwardedOnce(t *testing.T) {
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	var calls atomic.Int32
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				req, err := http.ReadRequest(bufio.NewReader(c))
				if err != nil {
					return
				}
				defer req.Body.Close()
				_, _ = io.Copy(io.Discard, req.Body)
				calls.Add(1)
				if req.Header.Get("Authorization") != "" || strings.Contains(req.Header.Get("Cookie"), "sandbox-preview") {
					t.Error("platform credential forwarded to guest")
				}
			}()
		}
	}()
	request := httptest.NewRequest("POST", "http://svc.example.test/count", strings.NewReader("increment"))
	request.Header.Set("Idempotency-Key", "counter-key")
	request.Header.Set("Authorization", "Bearer test")
	request.Header.Set("Cookie", "__Host-sandbox-preview=private")
	recorder := httptest.NewRecorder()
	var observations int
	backend := Backend{
		Port: uint16(l.Addr().(*net.TCPAddr).Port), Protocol: "http",
		Observe: func(err error) string {
			observations++
			if err == nil {
				t.Error("dropped upstream response reported success")
			}
			return "UPSTREAM_UNAVAILABLE"
		},
	}
	backend.HTTP(recorder, request, func(context.Context) error { return nil })
	if recorder.Code != 502 || recorder.Header().Get(ForwardingHeader) != "may_have_started" ||
		recorder.Header().Get(UpstreamReasonHeader) != "UPSTREAM_UNAVAILABLE" || observations != 1 {
		t.Fatalf("status=%d header=%v", recorder.Code, recorder.Header())
	}
	time.Sleep(30 * time.Millisecond)
	l.Close()
	<-done
	if n := calls.Load(); n != 1 {
		t.Fatalf("counter=%d want 1", n)
	}
}

func TestPrivateBackendStreamClosesAfterAdmissionIsRevoked(t *testing.T) {
	closed := make(chan struct{})
	guest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(closed)
		_, _ = io.WriteString(w, "ready\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer guest.Close()
	var revoked atomic.Bool
	var dials atomic.Int32
	backend := Backend{Port: 34567, Protocol: "http", DialPrivate: func(ctx context.Context) (net.Conn, error) {
		dials.Add(1)
		return (&net.Dialer{}).DialContext(ctx, "tcp", guest.Listener.Addr().String())
	}}
	edge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backend.HTTP(w, r, func(context.Context) error {
			if revoked.Load() {
				return errors.New("test credential was revoked")
			}
			return nil
		})
	}))
	defer edge.Close()
	resp, err := (&http.Client{Timeout: 4 * time.Second}).Get(edge.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if line, err := bufio.NewReader(resp.Body).ReadString('\n'); err != nil || line != "ready\n" {
		t.Fatal(line, err)
	}
	revoked.Store(true)
	select {
	case <-closed:
	case <-time.After(3 * time.Second):
		t.Fatal("guest service stream remained live after revocation")
	}
	if calls := dials.Load(); calls != 1 {
		t.Fatalf("private TCP dials = %d, want 1", calls)
	}
}

func TestHTTPWakeHeader(t *testing.T) {
	guest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(WakeHeader) != "" {
			t.Error("client wake header reached Guest")
		}
		w.Header().Set(WakeHeader, "guest")
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, "guest body")
	}))
	defer guest.Close()
	for _, tc := range []struct {
		wait time.Duration
		want string
	}{
		{0, ""}, {time.Microsecond, "0"}, {12 * time.Millisecond, "12"},
	} {
		b := Backend{Port: uint16(guest.Listener.Addr().(*net.TCPAddr).Port), Protocol: "http", WakeWait: tc.wait}
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("GET", "http://preview.test/", nil)
		req.Header.Set(WakeHeader, "client")
		b.HTTP(rec, req, func(context.Context) error { return nil })
		if got := rec.Header().Get(WakeHeader); got != tc.want || rec.Code != 201 || rec.Body.String() != "guest body" {
			t.Errorf("wait=%s header=%q status=%d body=%q", tc.wait, got, rec.Code, rec.Body.String())
		}
	}
}

type generationWatchHub struct {
	mu   sync.Mutex
	done chan struct{}
}

func newGenerationWatchHub() *generationWatchHub {
	return &generationWatchHub{done: make(chan struct{})}
}

func (h *generationWatchHub) watch() (<-chan struct{}, func()) {
	h.mu.Lock()
	ch := h.done
	h.mu.Unlock()
	return ch, func() {}
}

func (h *generationWatchHub) signal() {
	h.mu.Lock()
	close(h.done)
	h.done = make(chan struct{})
	h.mu.Unlock()
}

func TestRecheckWhileActiveWakesImmediatelyOnAuthEvent(t *testing.T) {
	hub := newGenerationWatchHub()
	var revoked atomic.Bool
	ctx := WithAuthWatch(t.Context(), hub.watch)
	firstChecked := make(chan struct{}, 1)
	denied := make(chan error, 1)
	go RecheckWhileActive(ctx, func(context.Context) error {
		select {
		case firstChecked <- struct{}{}:
		default:
		}
		if revoked.Load() {
			return errors.New("revoked")
		}
		return nil
	}, func(err error) { denied <- err })

	<-firstChecked
	revoked.Store(true)
	hub.signal()
	select {
	case err := <-denied:
		if err == nil || err.Error() != "revoked" {
			t.Fatalf("unexpected denied error: %v", err)
		}
	case <-time.After(200 * time.Millisecond):
		t.Fatal("RecheckWhileActive did not wake promptly on authorization event")
	}
}

func TestRecheckWhileActiveDoesNotMissConcurrentRevocation(t *testing.T) {
	t.Run("revoked_before_start", func(t *testing.T) {
		hub := newGenerationWatchHub()
		ctx := WithAuthWatch(t.Context(), hub.watch)
		denied := make(chan error, 1)
		go RecheckWhileActive(ctx, func(context.Context) error {
			return errors.New("already_revoked")
		}, func(err error) { denied <- err })
		select {
		case err := <-denied:
			if err == nil || err.Error() != "already_revoked" {
				t.Fatalf("unexpected denied error: %v", err)
			}
		case <-time.After(200 * time.Millisecond):
			t.Fatal("RecheckWhileActive waited before detecting pre-existing revocation")
		}
	})

	t.Run("revoked_after_snapshot_during_check", func(t *testing.T) {
		hub := newGenerationWatchHub()
		var revoked atomic.Bool
		var calls atomic.Int32
		snapshotRead := make(chan struct{})
		releaseCheck := make(chan struct{})
		ctx := WithAuthWatch(t.Context(), hub.watch)
		denied := make(chan error, 1)
		go RecheckWhileActive(ctx, func(context.Context) error {
			n := calls.Add(1)
			seen := revoked.Load()
			if n == 1 {
				close(snapshotRead)
				<-releaseCheck
			}
			if seen {
				return errors.New("revoked_in_flight")
			}
			return nil
		}, func(err error) { denied <- err })

		<-snapshotRead
		// Commit revocation and signal AFTER check #1 read old state, BEFORE check #1 returns.
		revoked.Store(true)
		hub.signal()
		close(releaseCheck)

		select {
		case err := <-denied:
			if err == nil || err.Error() != "revoked_in_flight" {
				t.Fatalf("unexpected denied error: %v", err)
			}
		case <-time.After(200 * time.Millisecond):
			t.Fatal("RecheckWhileActive missed revocation committed during check snapshot")
		}
	})
}

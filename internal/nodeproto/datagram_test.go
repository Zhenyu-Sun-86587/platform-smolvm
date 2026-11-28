package nodeproto

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestNodeDatagramFramesPreserveZeroAndLargePayloads(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		peer := NewDatagramConn(ctx, ws, "worker", "controller")
		defer peer.Close()
		b := make([]byte, MaxDatagramSize)
		for range 3 {
			n, err := peer.Read(b)
			if err != nil {
				return
			}
			if _, err := peer.Write(b[:n]); err != nil {
				return
			}
		}
	}))
	defer server.Close()
	ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	client := NewDatagramConn(ctx, ws, "controller", "worker")
	defer client.Close()
	b := make([]byte, MaxDatagramSize)
	for _, p := range [][]byte{{}, bytes.Repeat([]byte{0xAB}, MaxDatagramSize), []byte("next")} {
		if _, err := client.Write(p); err != nil {
			t.Fatal(err)
		}
		n, err := client.Read(b)
		if err != nil || !bytes.Equal(b[:n], p) {
			t.Fatalf("datagram %d bytes, wanted %d, error %v", n, len(p), err)
		}
	}
}

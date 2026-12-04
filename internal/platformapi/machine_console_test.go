package platformapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	rt "sandbox-platform/internal/runtime"
)

type consoleTestRuntime struct {
	rt.Adapter
}

func (consoleTestRuntime) ReadConsole(_ context.Context, name, incarnation string, after uint64) (rt.ConsolePage, error) {
	if name != "storage" {
		return rt.ConsolePage{}, rt.ErrNotFound
	}
	switch {
	case incarnation == "" && after == 0:
		return rt.ConsolePage{Incarnation: "boot", Data: []byte("startup\n"), Next: 8}, nil
	case incarnation == "boot" && after == 8:
		return rt.ConsolePage{Incarnation: "boot", Data: []byte("new line\n"), Next: 17}, nil
	default:
		return rt.ConsolePage{Incarnation: "boot", Next: 17}, nil
	}
}

func TestMachineConsoleHistoryFollowAndAuthorization(t *testing.T) {
	f := newM12StorageFixture(t, consoleTestRuntime{})
	const path = "/v1/machines/m_storage/console"
	f.request(http.MethodGet, path, "", "", "", 0, http.StatusUnauthorized, nil)
	var page rt.ConsolePage
	f.request(http.MethodGet, path, "", "", f.readToken, 0, http.StatusOK, &page)
	if string(page.Data) != "startup\n" || page.Next != 8 {
		t.Fatal(page)
	}
	server := httptest.NewServer(f.mux)
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+path+"?follow=true&incarnation=boot&after=8", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+f.readToken)
	response, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK || response.Header.Get("Content-Type") != "application/x-ndjson" {
		t.Fatal(response.Status, response.Header)
	}
	if err := json.NewDecoder(response.Body).Decode(&page); err != nil || string(page.Data) != "new line\n" || page.Next != 17 {
		t.Fatal(page, err)
	}
	if err := response.Body.Close(); err != nil {
		t.Fatal(err)
	}

	// An empty but current cursor still completes the HTTP handshake.
	tail, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+path+"?follow=true&incarnation=boot&after=17", nil)
	if err != nil {
		t.Fatal(err)
	}
	tail.Header.Set("Authorization", "Bearer "+f.readToken)
	waiting, err := server.Client().Do(tail)
	if err != nil {
		t.Fatal(err)
	}
	defer waiting.Body.Close()
	if waiting.StatusCode != http.StatusOK || waiting.Header.Get("Content-Type") != "application/x-ndjson" {
		t.Fatal(waiting.Status, waiting.Header)
	}
	cancel()
}

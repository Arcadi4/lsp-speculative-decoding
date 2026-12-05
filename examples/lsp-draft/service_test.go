package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

type fakeSource struct {
	mu     sync.Mutex
	docs   []string
	suffix string
	ok     bool
	err    error
	bye    int
}

func (f *fakeSource) Complete(_ context.Context, doc string) (string, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.docs = append(f.docs, doc)
	return f.suffix, f.ok, f.err
}

func (f *fakeSource) Close() { f.bye++ }

func (f *fakeSource) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.docs)
}

func (f *fakeSource) lastDoc() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.docs) == 0 {
		return ""
	}
	return f.docs[len(f.docs)-1]
}

func silentService(t *testing.T, cfg svcConfig, src source) *service {
	t.Helper()
	if cfg.maxBytes == 0 {
		cfg.maxBytes = 1 << 20
	}
	return newService(cfg, src, log.New(io.Discard, "", 0))
}

func TestDraftReusesExactAppendPrefix(t *testing.T) {
	src := &fakeSource{suffix: "int", ok: true}
	svc := silentService(t, svcConfig{trigger: triggerModeIdentifier}, src)

	first := "package main\n\nfunc main() {\n\tfmt.Pr"
	if got, out := svc.draft(context.Background(), first); !out.accepted || got != "int" {
		t.Fatalf("first draft = %q, %+v; want int", got, out)
	}
	if src.calls() != 1 {
		t.Fatalf("source calls = %d; want 1", src.calls())
	}

	// Appending part of the cached draft must reuse the remainder without
	// touching gopls.
	if got, out := svc.draft(context.Background(), first+"i"); !out.accepted || out.source != "cache" || got != "nt" {
		t.Fatalf("second draft = %q, %+v; want cache nt", got, out)
	}
	if got, out := svc.draft(context.Background(), first+"in"); !out.accepted || out.source != "cache" || got != "t" {
		t.Fatalf("third draft = %q, %+v; want cache t", got, out)
	}
	if src.calls() != 1 {
		t.Fatalf("source calls after reuse = %d; want 1", src.calls())
	}

	// Diverging from the cached draft must not reuse or mutate it: a new LSP
	// round trip is required.
	svc.draft(context.Background(), first+"x")
	if src.calls() != 2 {
		t.Fatalf("source calls after divergence = %d; want 2", src.calls())
	}
}

func TestDraftCacheConsumesWholeSuffix(t *testing.T) {
	src := &fakeSource{suffix: "int", ok: true}
	svc := silentService(t, svcConfig{trigger: triggerModeIdentifier}, src)

	doc := "fmt.Pr"
	svc.draft(context.Background(), doc)
	svc.draft(context.Background(), doc+"int") // whole suffix consumed
	if src.calls() != 2 {
		t.Fatalf("source calls = %d; want 2 (no remainder to reuse)", src.calls())
	}
}

func TestDraftCacheResetsOnShorterDoc(t *testing.T) {
	src := &fakeSource{suffix: "int", ok: true}
	svc := silentService(t, svcConfig{trigger: triggerModeIdentifier}, src)

	doc := "package main\n\nfunc main() {\n\tfmt.Pr"
	svc.draft(context.Background(), doc)
	// A warmup/short overlay that does not extend the cached document must
	// miss the cache and resync gopls, not reuse the previous draft.
	svc.draft(context.Background(), "fmt.Pr")
	if src.calls() != 2 {
		t.Fatalf("source calls = %d; want 2 after a document reset", src.calls())
	}
}

func TestDraftTriggerGate(t *testing.T) {
	src := &fakeSource{suffix: "x", ok: true}

	sel := silentService(t, svcConfig{trigger: triggerModeSelector}, src)
	if _, out := sel.draft(context.Background(), "pri"); out.accepted || out.reason != "no-trigger" {
		t.Fatalf("selector mode accepted a bare identifier: %+v", out)
	}
	if src.calls() != 0 {
		t.Fatalf("source was called for a non-trigger: %d", src.calls())
	}
	if _, out := sel.draft(context.Background(), "fmt."); !out.accepted {
		t.Fatalf("selector mode rejected a selector: %+v", out)
	}

	src = &fakeSource{suffix: "x", ok: true}
	ident := silentService(t, svcConfig{trigger: triggerModeIdentifier}, src)
	if _, out := ident.draft(context.Background(), "pri"); !out.accepted {
		t.Fatalf("identifier mode rejected an identifier: %+v", out)
	}
	if _, out := ident.draft(context.Background(), "fmt."); !out.accepted {
		t.Fatalf("identifier mode rejected a selector: %+v", out)
	}
}

func TestDraftAbstainsOnSourceError(t *testing.T) {
	src := &fakeSource{err: context.DeadlineExceeded}
	svc := silentService(t, svcConfig{trigger: triggerModeIdentifier}, src)
	if _, out := svc.draft(context.Background(), "fmt.Pr"); out.accepted || out.reason != "lsp-timeout" {
		t.Fatalf("outcome = %+v; want lsp-timeout abstention", out)
	}
}

func TestDraftTruncatesSuffix(t *testing.T) {
	src := &fakeSource{suffix: "aé😀z", ok: true}
	svc := silentService(t, svcConfig{trigger: triggerModeIdentifier, maxSuffix: 2}, src)
	got, out := svc.draft(context.Background(), "x")
	if !out.accepted || got != "a" {
		t.Fatalf("draft = %q, %+v; want a", got, out)
	}
}

func TestHandlerDraft(t *testing.T) {
	src := &fakeSource{suffix: "int", ok: true}
	svc := silentService(t, svcConfig{trigger: triggerModeIdentifier}, src)
	srv := httptest.NewServer(svc.handler())
	defer srv.Close()

	resp, err := http.Post(srv.URL+"/draft", "text/plain; charset=utf-8", strings.NewReader("fmt.Pr"))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d; want 200 (body %q)", resp.StatusCode, body)
	}
	if string(body) != "int" {
		t.Fatalf("body = %q; want int", body)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Fatalf("Content-Type = %q", ct)
	}
	if got := src.lastDoc(); got != "fmt.Pr" {
		t.Fatalf("source saw %q; want the exact request body", got)
	}
}

func TestHandlerAbstains(t *testing.T) {
	src := &fakeSource{ok: false}
	svc := silentService(t, svcConfig{trigger: triggerModeIdentifier}, src)
	srv := httptest.NewServer(svc.handler())
	defer srv.Close()

	resp, err := http.Post(srv.URL+"/draft", "text/plain", strings.NewReader("fmt.Pr"))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("status = %d; want 204", resp.StatusCode)
	}
	if len(body) != 0 {
		t.Fatalf("204 body = %q; want empty", body)
	}
}

func TestHandlerRejectsBadRequests(t *testing.T) {
	src := &fakeSource{suffix: "x", ok: true}
	svc := silentService(t, svcConfig{trigger: triggerModeIdentifier, maxBytes: 4}, src)
	srv := httptest.NewServer(svc.handler())
	defer srv.Close()

	tests := []struct {
		name        string
		method      string
		contentType string
		body        []byte
		want        int
	}{
		{"wrong method", http.MethodGet, "text/plain", nil, http.StatusMethodNotAllowed},
		{"wrong content type", http.MethodPost, "application/json", []byte("{}"), http.StatusUnsupportedMediaType},
		{"invalid utf8", http.MethodPost, "text/plain", []byte{0xff, 0xfe}, http.StatusBadRequest},
		{"too large", http.MethodPost, "text/plain", []byte("12345"), http.StatusRequestEntityTooLarge},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var body io.Reader
			if tt.body != nil {
				body = bytes.NewReader(tt.body)
			}
			req, err := http.NewRequest(tt.method, srv.URL+"/draft", body)
			if err != nil {
				t.Fatal(err)
			}
			if tt.contentType != "" {
				req.Header.Set("Content-Type", tt.contentType)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			_, _ = io.Copy(io.Discard, resp.Body)
			if resp.StatusCode != tt.want {
				t.Fatalf("status = %d; want %d", resp.StatusCode, tt.want)
			}
		})
	}
	if src.calls() != 0 {
		t.Fatalf("source was called for rejected requests: %d", src.calls())
	}
}

func TestHandlerStats(t *testing.T) {
	src := &fakeSource{suffix: "x", ok: true}
	svc := silentService(t, svcConfig{trigger: triggerModeIdentifier}, src)
	srv := httptest.NewServer(svc.handler())
	defer srv.Close()

	if resp, err := http.Post(srv.URL+"/draft", "text/plain", strings.NewReader("fmt.Pr")); err != nil {
		t.Fatal(err)
	} else {
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}

	resp, err := http.Get(srv.URL + "/stats")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var snap statsSnapshot
	if err := json.NewDecoder(resp.Body).Decode(&snap); err != nil {
		t.Fatal(err)
	}
	if snap.Requests != 1 || snap.Accepted != 1 || snap.LSPCalls != 1 {
		t.Fatalf("stats = %+v", snap)
	}
}

func TestHealthz(t *testing.T) {
	svc := silentService(t, svcConfig{trigger: triggerModeIdentifier}, &fakeSource{})
	srv := httptest.NewServer(svc.handler())
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || strings.TrimSpace(string(b)) != "ok" {
		t.Fatalf("healthz = %d %q", resp.StatusCode, b)
	}
}

func TestDecodeRPCResult(t *testing.T) {
	if err := decodeRPCResult(rpcResult{err: errors.New("boom")}, nil); err == nil {
		t.Fatal("expected the RPC error")
	}
	var out json.RawMessage
	if err := decodeRPCResult(rpcResult{body: json.RawMessage(`{"ok":true}`)}, &out); err != nil {
		t.Fatal(err)
	}
	if string(out) != `{"ok":true}` {
		t.Fatalf("out = %q", out)
	}
}

package main

import (
	"context"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// liveGopls gates the integration check: it needs a real gopls and is skipped
// in ordinary unit-test runs. Run with LSP_DRAFT_LIVE=1.
func liveGopls(t *testing.T) string {
	t.Helper()
	if os.Getenv("LSP_DRAFT_LIVE") != "1" {
		t.Skip("set LSP_DRAFT_LIVE=1 to run the live gopls check")
	}
	path, err := exec.LookPath("gopls")
	if err != nil {
		t.Skip("gopls not found in PATH")
	}
	return path
}

func writeLiveRoot(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module lspdraftlive\n\ngo 1.22\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// gopls only applies overlays to files it knows about; the on-disk copy is
	// never read as the committed source (didOpen/didChange override it).
	if err := os.WriteFile(filepath.Join(root, "main.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return root
}

func liveSource(t *testing.T, goplsPath, root string) *lspSource {
	t.Helper()
	src, err := newLSPSource(lspConfig{
		goplsPath:   goplsPath,
		root:        root,
		file:        "main.go",
		timeout:     15 * time.Second,
		initTimeout: 30 * time.Second,
		stderr:      io.Discard,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(src.Close)
	return src
}

func TestLiveGoplsCompletion(t *testing.T) {
	goplsPath := liveGopls(t)
	src := liveSource(t, goplsPath, writeLiveRoot(t))

	doc := "package main\n\nimport \"fmt\"\n\nfunc main() {\n\tfmt.Pr"
	suffix, ok, err := src.Complete(context.Background(), doc)
	if err != nil {
		t.Fatalf("completion: %v", err)
	}
	if !ok {
		t.Fatal("gopls produced no append-only candidate for fmt.Pr")
	}
	assertOneOf(t, "first", suffix, "int", "intf", "intln")

	// The same gopls process must observe the next full-text didChange.
	doc2 := "package main\n\nimport \"fmt\"\n\nfunc main() {\n\tfmt.Sp"
	suffix2, ok, err := src.Complete(context.Background(), doc2)
	if err != nil {
		t.Fatalf("completion after didChange: %v", err)
	}
	if !ok {
		t.Fatal("gopls produced no candidate after didChange")
	}
	assertOneOf(t, "didChange", suffix2, "rint", "rintf", "rintln")

	// The bench driver first warms gopls with a small overlay and then swaps
	// in the measured source on the same process, so document resets (including
	// a different package clause) must work without a restart.
	warm := "package main\nimport \"strings\"\nvar _ = strings."
	warmSuffix, ok, err := src.Complete(context.Background(), warm)
	if err != nil {
		t.Fatalf("warmup completion: %v", err)
	}
	if !ok || warmSuffix == "" {
		t.Fatal("gopls produced no candidate for the warmup overlay")
	}
	suffix3, ok, err := src.Complete(context.Background(), doc)
	if err != nil {
		t.Fatalf("completion after document reset: %v", err)
	}
	if !ok {
		t.Fatal("gopls produced no candidate after switching back")
	}
	assertOneOf(t, "reset", suffix3, "int", "intf", "intln")
}

func TestLiveNonexistentOverlay(t *testing.T) {
	goplsPath := liveGopls(t)
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module lspdraftoverlay\n\ngo 1.22\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sibling := "package ledger\n\ntype Entry struct {\n\tAccountIdentifier string\n}\n"
	if err := os.WriteFile(filepath.Join(root, "ledger.go"), []byte(sibling), 0o644); err != nil {
		t.Fatal(err)
	}

	target := filepath.Join(root, "generation.go")
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("test setup: %s must not exist", target)
	}

	// The overlay target deliberately does not exist on disk: gopls must
	// include the didOpen buffer in the package itself.
	src := liveSource(t, goplsPath, root)
	warm := "package ledger\nimport \"strings\"\nvar _ = strings."
	if suffix, ok, err := src.Complete(context.Background(), warm); err != nil || !ok || suffix == "" {
		t.Fatalf("warmup overlay completion: suffix=%q ok=%v err=%v", suffix, ok, err)
	}

	doc := "package ledger\n\nfunc Account(entry Entry) string {\n\treturn entry."
	suffix, ok, err := src.Complete(context.Background(), doc)
	if err != nil {
		t.Fatalf("completion: %v", err)
	}
	if !ok {
		t.Fatal("gopls produced no candidate for a non-existent overlay path")
	}
	if suffix != "AccountIdentifier" {
		t.Fatalf("suffix = %q; want AccountIdentifier", suffix)
	}

	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("overlay target was created on disk (stat err=%v)", err)
	}
}

func TestLiveHTTPDraft(t *testing.T) {
	goplsPath := liveGopls(t)
	src := liveSource(t, goplsPath, writeLiveRoot(t))

	svc := newService(svcConfig{
		trigger:   triggerModeSelector,
		maxBytes:  1 << 20,
		maxSuffix: 0,
	}, src, log.New(io.Discard, "", 0))
	srv := httptest.NewServer(svc.handler())
	defer srv.Close()

	doc := "package main\n\nimport \"fmt\"\n\nfunc main() {\n\tfmt.Pr"
	resp, err := http.Post(srv.URL+"/draft", "text/plain", strings.NewReader(doc))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d; want 200 (body %q)", resp.StatusCode, body)
	}
	assertOneOf(t, "http", string(body), "int", "intf", "intln")

	// In selector-only mode a bare identifier must abstain before gopls is
	// asked, so the response is a plain 204.
	resp2, err := http.Post(srv.URL+"/draft", "text/plain", strings.NewReader("pri"))
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	_, _ = io.Copy(io.Discard, resp2.Body)
	if resp2.StatusCode != http.StatusNoContent {
		t.Fatalf("bare identifier status = %d; want 204", resp2.StatusCode)
	}
}

func assertOneOf(t *testing.T, label, got string, want ...string) {
	t.Helper()
	for _, w := range want {
		if got == w {
			return
		}
	}
	t.Fatalf("%s suffix = %q; want one of %v", label, got, want)
}

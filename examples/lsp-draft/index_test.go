package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCollectIndexVarsGroupedPointerAndLocal(t *testing.T) {
	prompt := `package p

type T struct{}

func (r *T) M(left, right T, args ...string) {
	var local T
	_ = func() { var nested T }
`
	file, fset, err := parsePrompt(prompt)
	if err != nil {
		t.Fatal(err)
	}
	vars := collectIndexVars(file, fset, []byte(prompt), len(prompt))

	want := map[string]string{
		"r":     "*T",
		"left":  "T",
		"right": "T",
		"args":  "[]string",
		"local": "T",
	}
	if len(vars) != len(want) {
		t.Fatalf("vars = %v; want %d entries", vars, len(want))
	}
	for _, v := range vars {
		if want[v.name] != v.typ {
			t.Errorf("var %q type = %q; want %q", v.name, v.typ, want[v.name])
		}
	}
	if vars[0].name != "r" {
		t.Errorf("receiver must come first, got %q", vars[0].name)
	}
}

func TestBuildProbeDocCopiesPromptTypes(t *testing.T) {
	prompt := `package csv

import "bufio"

type Writer struct {
	w *bufio.Writer
}

func (w *Writer) Write() {
`
	file, fset, err := parsePrompt(prompt)
	if err != nil {
		t.Fatal(err)
	}
	typesrc := typeSkeleton(file, fset, []byte(prompt))
	text, sites, names := buildProbeDoc("csv", importSkeleton(file), typesrc, []string{"*Writer"})

	for _, want := range []string{"package csv", `"bufio"`, "type Writer struct", "var v *Writer", "_lspIndexNames"} {
		if !strings.Contains(text, want) {
			t.Errorf("probe doc missing %q:\n%s", want, text)
		}
	}
	if len(sites) != 1 {
		t.Fatalf("sites = %d; want 1", len(sites))
	}
	off, ok := byteOffsetAt(text, sites[0].pos)
	if !ok || off == 0 || off > len(text) || text[off-1] != '.' {
		t.Fatalf("selector site offset = %d ok=%v; want position after '.'", off, ok)
	}
	off, ok = byteOffsetAt(text, names)
	if !ok || !strings.HasPrefix(text[off:], "\n}") {
		t.Fatalf("names site offset = %d ok=%v; want end of '_ = ' line", off, ok)
	}
}

func TestReceiverCandidatesKeepPlainIdentifiers(t *testing.T) {
	items := []completionItem{
		{Label: "FieldA"},
		{Label: "w.Nested"},
		{Label: "w"},
		{Label: "_"},
		{Label: "bad-name"},
		{Label: "FieldB"},
		{Label: "FieldA"},
	}
	got := receiverCandidates(items, "w")
	want := []string{"FieldA", "Nested", "FieldB"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("candidates = %v; want %v", got, want)
	}
}

func TestSelectorOffsets(t *testing.T) {
	src := "package p\n\nfunc f(left, right Entry) {\n\t_ = left.AccountIdentifier\n\t_ = right.\n}\n"
	got := selectorOffsets(src, []indexVar{{name: "left"}, {name: "right"}, {name: "none"}})
	if off, ok := got["left"]; !ok || off == 0 || src[off-1] != '.' || src[off] != 'A' {
		t.Fatalf("left selector offset = %d ok=%v", off, ok)
	}
	if off, ok := got["right"]; !ok || off == 0 || src[off-1] != '.' {
		t.Fatalf("right selector offset = %d ok=%v", off, ok)
	}
	if _, ok := got["none"]; ok {
		t.Fatal("unrelated identifier produced a selector offset")
	}
}

func TestPackageNamesDropBuiltinsAndProbes(t *testing.T) {
	items := []completionItem{
		{Label: "Entry"},
		{Label: "append"},
		{Label: "len"},
		{Label: "_lspIndexNames"},
		{Label: "fmt.Println"},
		{Label: "true"},
		{Label: "Widget"},
	}
	symbols := []documentSymbol{{Name: "Account"}, {Name: "(*T).Method"}}
	got := packageNames(items, symbols)
	want := []string{"Account", "Entry", "Widget"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("names = %v; want %v", got, want)
	}
}

type fakeIndexSource struct {
	symbols []documentSymbol
}

func (f *fakeIndexSource) DocumentSymbols(context.Context, string) ([]documentSymbol, error) {
	return f.symbols, nil
}

func (f *fakeIndexSource) CompletionItems(_ context.Context, doc string, pos position) ([]completionItem, error) {
	if lineAt(doc, pos.Line) == "\t_ = v." {
		return []completionItem{{Label: "Name"}, {Label: "w.Nested"}}, nil
	}
	return []completionItem{{Label: "Widget"}, {Label: "append"}}, nil
}

func lineAt(doc string, n int) string {
	lines := strings.Split(doc, "\n")
	if n < 0 || n >= len(lines) {
		return ""
	}
	return lines[n]
}

func TestBuildIndexGroupsVarsAndFilters(t *testing.T) {
	prompt := `package p

type Widget struct{ Name string }

func (w *Widget) Do(extra, other *Widget) {
`
	src := &fakeIndexSource{symbols: []documentSymbol{{Name: "Do"}}}
	idx, err := buildIndex(context.Background(), src, prompt)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"w", "extra", "other"} {
		if got := strings.Join(idx.Receivers[name], ","); got != "Name,Nested" {
			t.Errorf("receivers[%q] = %q; want Name,Nested", name, got)
		}
	}
	if len(idx.Receivers) != 3 {
		t.Errorf("receivers = %v; want exactly w, extra, other", idx.Receivers)
	}
	if got := strings.Join(idx.Names, ","); got != "Do,Widget" {
		t.Errorf("names = %q; want Do,Widget", got)
	}
}

func TestLiveIndexLedgerAndShadowedFile(t *testing.T) {
	goplsPath := liveGopls(t)

	root := writeLiveRoot(t)
	if err := os.WriteFile(filepath.Join(root, "ledger.go"),
		[]byte("package ledger\n\ntype Entry struct {\n\tAccountIdentifier string\n\tBalance int\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	src := liveSource(t, goplsPath, root)
	prompt := "package ledger\n\nfunc Account(entry Entry) string {\n\treturn entry."
	idx, err := buildIndex(context.Background(), src, prompt)
	if err != nil {
		t.Fatalf("ledger index: %v", err)
	}
	if got := strings.Join(idx.Receivers["entry"], ","); got != "AccountIdentifier,Balance" {
		t.Fatalf("ledger receivers[entry] = %q; want AccountIdentifier,Balance", got)
	}
	if got := strings.Join(idx.Names, ","); got != "Account,Entry" {
		t.Fatalf("ledger names = %q; want Account,Entry", got)
	}

	// The configured file shadows an on-disk copy. Its contents are held-out
	// and must not contribute package-scope names.
	shadow := writeLiveRoot(t)
	if err := os.WriteFile(filepath.Join(shadow, "main.go"),
		[]byte("package main\n\ntype Heldout struct{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	src2 := liveSource(t, goplsPath, shadow)
	idx2, err := buildIndex(context.Background(), src2, "package main\n\nfunc Visible() {\n")
	if err != nil {
		t.Fatalf("shadow index: %v", err)
	}
	if strings.Contains(strings.Join(idx2.Names, ","), "Heldout") {
		t.Fatalf("held-out disk symbol leaked into names: %v", idx2.Names)
	}
}

type scopeIndexSource struct {
	prompt string
}

func (f *scopeIndexSource) DocumentSymbols(context.Context, string) ([]documentSymbol, error) {
	return nil, nil
}

func (f *scopeIndexSource) CompletionItems(_ context.Context, doc string, _ position) ([]completionItem, error) {
	if doc == f.prompt {
		return []completionItem{
			{Label: "entry"},
			{Label: "entry.AccountIdentifier"},
			{Label: "entry.Promoted"},
			{Label: "Other"},
		}, nil
	}
	return []completionItem{{Label: "SyntheticOnly"}}, nil
}

func TestBuildIndexUsesPromptSelectorScope(t *testing.T) {
	prompt := "package p\n\nfunc f(entry Entry) {\n\t_ = entry.\n"
	idx, err := buildIndex(context.Background(), &scopeIndexSource{prompt: prompt}, prompt)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(idx.Receivers["entry"], ","); got != "AccountIdentifier,Promoted,Other" {
		t.Fatalf("receivers[entry] = %q; want AccountIdentifier,Promoted,Other", got)
	}
	if strings.Contains(strings.Join(idx.Receivers["entry"], ","), "SyntheticOnly") {
		t.Fatal("receiver without a prompt selector should not use a synthetic probe")
	}
}

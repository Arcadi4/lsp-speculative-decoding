package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/scanner"
	"go/token"
	"go/types"
	"io"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// indexData is the sidecar's -index output. Receiver candidates are ranked in
// gopls's own order; package-scope names are sorted.
type indexData struct {
	Receivers map[string][]string `json:"receivers"`
	Names     []string            `json:"names"`
}

// documentSymbol is the subset of LSP DocumentSymbol/SymbolInformation the
// index needs. gopls returns SymbolInformation because the client does not
// advertise hierarchical symbol support.
type documentSymbol struct {
	Name string `json:"name"`
	Kind int    `json:"kind"`
}

// indexSource is the gopls surface used by the index producer. It is an
// interface so the extraction and filtering logic can be tested without a
// live server.
type indexSource interface {
	CompletionItems(ctx context.Context, doc string, pos position) ([]completionItem, error)
	DocumentSymbols(ctx context.Context, doc string) ([]documentSymbol, error)
}

type indexVar struct {
	name string
	typ  string
	off  int
}

type probeSite struct {
	typ string
	pos position
}

var packageClauseRE = regexp.MustCompile(`(?m)^\s*package\s+([A-Za-z_]\w*)`)

// buildIndex derives receiver members and package-scope names from the exact
// committed prompt. Receiver candidates come from gopls completions: a real
// selector occurrence in the prompt preserves the receiver's scope (including
// methods declared by the prompt), and a synthetic probe document covers
// receivers the prompt never selects. The probe copies the prompt's type
// declarations and imports so types declared by the prompt resolve; the target
// file's on-disk contents (a held-out shadow) are never read.
func buildIndex(ctx context.Context, src indexSource, prompt string) (indexData, error) {
	file, fset, err := parsePrompt(prompt)
	if err != nil {
		return indexData{}, err
	}

	pkg := ""
	if file != nil && file.Name != nil {
		pkg = file.Name.Name
	}
	if pkg == "" {
		if m := packageClauseRE.FindStringSubmatch(prompt); m != nil {
			pkg = m[1]
		}
	}
	if pkg == "" {
		return indexData{}, fmt.Errorf("prompt has no package clause")
	}

	var (
		imports string
		typesrc string
		vars    []indexVar
	)
	if file != nil {
		imports = importSkeleton(file)
		typesrc = typeSkeleton(file, fset, []byte(prompt))
		vars = collectIndexVars(file, fset, []byte(prompt), len(prompt))
	}

	// Document symbols are taken from the prompt overlay itself so names
	// declared in the prompt are included. Sibling package names come from the
	// synthetic probe document below.
	symbols, err := src.DocumentSymbols(ctx, prompt)
	if err != nil {
		return indexData{}, fmt.Errorf("document symbols: %w", err)
	}

	// Prefer completions at a selector already present in the prompt. They run
	// in the real scope, so methods declared by the prompt are included.
	real := make(map[string][]string)
	needSynthetic := make(map[string]bool)
	offsets := selectorOffsets(prompt, vars)
	for _, v := range vars {
		if _, seen := real[v.name]; seen {
			continue
		}
		real[v.name] = nil // attempted; a nil result falls back to a synthetic probe
		off, ok := offsets[v.name]
		if !ok {
			needSynthetic[v.name] = true
			continue
		}
		items, err := src.CompletionItems(ctx, prompt, positionAt(prompt, off))
		if err != nil {
			return indexData{}, fmt.Errorf("selector completion for %s: %w", v.name, err)
		}
		if candidates := receiverCandidates(items, v.name); len(candidates) > 0 {
			real[v.name] = candidates
		} else {
			needSynthetic[v.name] = true
		}
	}

	var makeVars []indexVar
	for _, v := range vars {
		if needSynthetic[v.name] {
			makeVars = append(makeVars, v)
		}
	}

	probes, varProbe := uniqueProbes(makeVars)
	text, sites, namesOff := buildProbeDoc(pkg, imports, typesrc, probes)

	byProbe := make([][]string, len(sites))
	for i, site := range sites {
		items, err := src.CompletionItems(ctx, text, site.pos)
		if err != nil {
			return indexData{}, fmt.Errorf("completion for %s: %w", site.typ, err)
		}
		byProbe[i] = receiverCandidates(items, "")
	}

	receivers := make(map[string][]string)
	seen := make(map[string]map[string]bool)
	for _, v := range vars {
		candidates := real[v.name]
		if len(candidates) == 0 {
			if pi, ok := varProbe[v.off]; ok && pi >= 0 && pi < len(byProbe) {
				candidates = byProbe[pi]
			}
		}
		for _, name := range candidates {
			if seen[v.name] == nil {
				seen[v.name] = make(map[string]bool)
			}
			if seen[v.name][name] {
				continue
			}
			seen[v.name][name] = true
			receivers[v.name] = append(receivers[v.name], name)
		}
	}

	nameItems, err := src.CompletionItems(ctx, text, namesOff)
	if err != nil {
		return indexData{}, fmt.Errorf("package-scope completion: %w", err)
	}

	return indexData{
		Receivers: receivers,
		Names:     packageNames(nameItems, symbols),
	}, nil
}

func parsePrompt(prompt string) (*ast.File, *token.FileSet, error) {
	fset := token.NewFileSet()
	// Prompts are incomplete by construction. Keep the partial AST and its
	// positions; dropping it on a syntax error would lose the declarations
	// that are already committed.
	file, _ := parser.ParseFile(fset, "generation.go", prompt, parser.AllErrors)
	if file == nil {
		return nil, fset, fmt.Errorf("cannot parse prompt")
	}
	return file, fset, nil
}

func importSkeleton(file *ast.File) string {
	var specs []string
	for _, decl := range file.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.IMPORT {
			continue
		}
		for _, spec := range gd.Specs {
			is, ok := spec.(*ast.ImportSpec)
			if !ok || is.Path == nil {
				continue
			}
			line := is.Path.Value
			if is.Name != nil {
				line = is.Name.Name + " " + line
			}
			specs = append(specs, line)
		}
	}
	if len(specs) == 0 {
		return ""
	}
	return "import (\n\t" + strings.Join(specs, "\n\t") + "\n)\n"
}

func typeSkeleton(file *ast.File, fset *token.FileSet, src []byte) string {
	var specs []string
	for _, decl := range file.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.TYPE {
			continue
		}
		for _, spec := range gd.Specs {
			ts, ok := spec.(*ast.TypeSpec)
			if !ok {
				continue
			}
			if text := sourceText(fset, src, ts.Pos(), ts.End()); text != "" {
				specs = append(specs, "type "+text)
			}
		}
	}
	return strings.Join(specs, "\n")
}

// collectIndexVars finds variables that can act as selector receivers in the
// innermost function scope that contains the cursor (the end of the prompt):
// receiver parameters (pointer or value), grouped and variadic parameters, and
// explicitly typed local var declarations made before the cursor. Inferred
// short declarations and range variables are not resolved; their types are not
// available from the prefix without a type-inference round trip.
func collectIndexVars(file *ast.File, fset *token.FileSet, src []byte, end int) []indexVar {
	var (
		best    ast.Node
		bestPos = -1
	)
	ast.Inspect(file, func(n ast.Node) bool {
		var body *ast.BlockStmt
		switch fn := n.(type) {
		case *ast.FuncDecl:
			body = fn.Body
		case *ast.FuncLit:
			body = fn.Body
		}
		if body == nil {
			return true
		}
		p := offsetOf(fset, body.Pos())
		if p < 0 || p > end {
			return true
		}
		// A closed body that ends before the cursor is a sibling scope, not the
		// one containing the cursor. An unterminated body is this prefix's scope.
		if body.Rbrace.IsValid() && end > offsetOf(fset, body.Rbrace)+1 {
			return true
		}
		if p > bestPos {
			best, bestPos = n, p
		}
		return true
	})
	if best == nil {
		return nil
	}

	var vars []indexVar
	addField := func(f *ast.Field) {
		if len(f.Names) == 0 {
			return
		}
		typ := fieldTypeText(f, fset, src)
		if typ == "" {
			return
		}
		for _, name := range f.Names {
			vars = append(vars, indexVar{name: name.Name, typ: typ, off: offsetOf(fset, name.Pos())})
		}
	}

	var body *ast.BlockStmt
	switch fn := best.(type) {
	case *ast.FuncDecl:
		if fn.Recv != nil {
			for _, f := range fn.Recv.List {
				addField(f)
			}
		}
		for _, f := range fn.Type.Params.List {
			addField(f)
		}
		body = fn.Body
	case *ast.FuncLit:
		for _, f := range fn.Type.Params.List {
			addField(f)
		}
		body = fn.Body
	}

	if body != nil {
		ast.Inspect(body, func(n ast.Node) bool {
			if n != body {
				if _, nested := n.(*ast.FuncLit); nested {
					return false // its locals are not in this scope
				}
			}
			gd, ok := n.(*ast.GenDecl)
			if !ok || gd.Tok != token.VAR || offsetOf(fset, gd.End()) > end {
				return true
			}
			for _, spec := range gd.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok || vs.Type == nil {
					continue
				}
				typ := sourceText(fset, src, vs.Type.Pos(), vs.Type.End())
				if typ == "" {
					continue
				}
				for _, name := range vs.Names {
					vars = append(vars, indexVar{name: name.Name, typ: typ, off: offsetOf(fset, name.Pos())})
				}
			}
			return true
		})
	}
	return vars
}

func fieldTypeText(f *ast.Field, fset *token.FileSet, src []byte) string {
	if f.Type == nil {
		return ""
	}
	if ell, ok := f.Type.(*ast.Ellipsis); ok {
		// A variadic parameter is a slice variable.
		return "[]" + sourceText(fset, src, ell.Elt.Pos(), ell.Elt.End())
	}
	return sourceText(fset, src, f.Type.Pos(), f.Type.End())
}

func sourceText(fset *token.FileSet, src []byte, start, end token.Pos) string {
	if !start.IsValid() || !end.IsValid() {
		return ""
	}
	s, e := fset.Position(start).Offset, fset.Position(end).Offset
	if s < 0 || e > len(src) || s >= e {
		return ""
	}
	return string(src[s:e])
}

func offsetOf(fset *token.FileSet, pos token.Pos) int {
	if !pos.IsValid() {
		return -1
	}
	return fset.Position(pos).Offset
}

// uniqueProbes collapses receiver variables that share a type text, because
// gopls returns the same member set for the same type and pointer/value method
// sets differ only by the leading '*'.
func uniqueProbes(vars []indexVar) ([]string, map[int]int) {
	var (
		types []string
		seen  = make(map[string]int)
		index = make(map[int]int, len(vars))
	)
	for _, v := range vars {
		pi, ok := seen[v.typ]
		if !ok {
			pi = len(types)
			seen[v.typ] = pi
			types = append(types, v.typ)
		}
		index[v.off] = pi
	}
	return types, index
}

func buildProbeDoc(pkg, imports, typesrc string, probeTypes []string) (string, []probeSite, position) {
	var b strings.Builder
	b.WriteString("package ")
	b.WriteString(pkg)
	b.WriteString("\n\n")
	b.WriteString(imports)
	if typesrc != "" {
		b.WriteString(typesrc)
		b.WriteString("\n")
	}

	offsets := make([]int, len(probeTypes))
	for i, typ := range probeTypes {
		b.WriteString("\nfunc _lspIndexProbe")
		b.WriteString(strconv.Itoa(i))
		b.WriteString("() {\n\tvar v ")
		b.WriteString(typ)
		b.WriteString("\n\t_ = v.")
		offsets[i] = b.Len()
		b.WriteString("\n}\n")
	}

	b.WriteString("\nfunc _lspIndexNames() {\n\t_ = ")
	namesOff := b.Len()
	b.WriteString("\n}\n")

	text := b.String()
	sites := make([]probeSite, len(probeTypes))
	for i, typ := range probeTypes {
		sites[i] = probeSite{typ: typ, pos: positionAt(text, offsets[i])}
	}
	return text, sites, positionAt(text, namesOff)
}

// positionAt converts a byte offset to an LSP position.
func positionAt(doc string, off int) position {
	if off < 0 {
		off = 0
	}
	if off > len(doc) {
		off = len(doc)
	}
	line := strings.Count(doc[:off], "\n")
	start := strings.LastIndexByte(doc[:off], '\n') + 1
	return position{Line: line, Character: utf16Len(doc[start:off])}
}

func decodeCompletionItems(raw json.RawMessage) ([]completionItem, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil, nil
	}
	switch raw[0] {
	case '[':
		var items []completionItem
		err := json.Unmarshal(raw, &items)
		return items, err
	case '{':
		var list completionList
		if err := json.Unmarshal(raw, &list); err != nil {
			return nil, err
		}
		return list.Items, nil
	}
	return nil, nil
}

// selectorOffsets finds the last selector occurrence of each receiver variable
// in the prompt and returns the byte offset just past its dot. The scanner
// ignores comments and strings, so prose cannot create a false selector.
func selectorOffsets(text string, vars []indexVar) map[string]int {
	names := make(map[string]bool, len(vars))
	for _, v := range vars {
		names[v.name] = true
	}
	out := make(map[string]int)
	if len(names) == 0 {
		return out
	}

	fset := token.NewFileSet()
	file := fset.AddFile("", fset.Base(), len(text))
	var s scanner.Scanner
	s.Init(file, []byte(text), nil, 0)

	previousIdent := ""
	for {
		pos, tok, lit := s.Scan()
		if tok == token.EOF {
			break
		}
		switch tok {
		case token.PERIOD:
			if previousIdent != "" && names[previousIdent] {
				out[previousIdent] = file.Offset(pos) + 1
			}
			previousIdent = ""
		case token.IDENT:
			previousIdent = lit
		default:
			previousIdent = ""
		}
	}
	return out
}

// receiverCandidates reduces gopls labels to identifiers selectable on the
// receiver. A completion made inside an existing selector is reported as a
// qualified path ("left.Account", "w.Available"); the final segment is the
// promoted member, which is still reachable directly. A label equal to the
// receiver itself is the receiver variable, not a member.
func receiverCandidates(items []completionItem, receiver string) []string {
	seen := make(map[string]bool, len(items))
	out := make([]string, 0, len(items))
	for _, item := range items {
		label := item.Label
		if receiver != "" {
			if label == receiver {
				continue
			}
			label = strings.TrimPrefix(label, receiver+".")
		}
		if i := strings.LastIndexByte(label, '.'); i >= 0 {
			label = label[i+1:]
		}
		if !token.IsIdentifier(label) || label == "_" || seen[label] {
			continue
		}
		seen[label] = true
		out = append(out, label)
	}
	return out
}

// packageNames merges prompt-file symbols with bare-identifier completions in
// the probe document, dropping predeclared identifiers, keywords and the
// probe's own declarations.
func packageNames(items []completionItem, symbols []documentSymbol) []string {
	seen := make(map[string]bool)
	add := func(name string) {
		if name == "_" || strings.HasPrefix(name, "_lspIndex") {
			return
		}
		if !token.IsIdentifier(name) || token.IsKeyword(name) {
			return
		}
		if types.Universe.Lookup(name) != nil {
			return
		}
		seen[name] = true
	}
	for _, sym := range symbols {
		add(sym.Name)
	}
	for _, item := range items {
		add(item.Label)
	}
	names := make([]string, 0, len(seen))
	for name := range seen {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func writeIndex(w io.Writer, idx indexData) error {
	if idx.Receivers == nil {
		idx.Receivers = map[string][]string{}
	}
	if idx.Names == nil {
		idx.Names = []string{}
	}
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	return enc.Encode(idx)
}

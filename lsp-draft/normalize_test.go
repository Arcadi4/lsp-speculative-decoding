package main

import (
	"strings"
	"testing"
)

func TestByteOffsetAt(t *testing.T) {
	doc := "a😀b\ncd"
	tests := []struct {
		name string
		p    position
		want int
		ok   bool
	}{
		{"document start", position{0, 0}, 0, true},
		{"after ascii", position{0, 1}, 1, true},
		{"inside surrogate pair", position{0, 2}, 0, false},
		{"after astral rune", position{0, 3}, 5, true},
		{"line end", position{0, 4}, 6, true},
		{"last line end", position{1, 2}, 9, true},
		{"past line", position{1, 3}, 0, false},
		{"past document", position{2, 0}, 0, false},
		{"negative line", position{-1, 0}, 0, false},
		{"negative character", position{0, -1}, 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := byteOffsetAt(doc, tt.p)
			if ok != tt.ok || (ok && got != tt.want) {
				t.Fatalf("byteOffsetAt(%+v) = %d, %v; want %d, %v", tt.p, got, ok, tt.want, tt.ok)
			}
		})
	}
}

func TestEndPosition(t *testing.T) {
	tests := []struct {
		doc  string
		want position
	}{
		{"", position{0, 0}},
		{"abc", position{0, 3}},
		{"a😀\nnb", position{1, 2}},
		{"line\n", position{1, 0}},
	}
	for _, tt := range tests {
		if got := endPosition(tt.doc); got != tt.want {
			t.Errorf("endPosition(%q) = %+v; want %+v", tt.doc, got, tt.want)
		}
	}
}

func TestNormalizeCompletion(t *testing.T) {
	tests := []struct {
		name   string
		doc    string
		result string
		want   string
		ok     bool
	}{
		{
			name:   "replaces typed prefix",
			doc:    "fmt.Pr",
			result: `{"items":[{"label":"Print","sortText":"00000","insertTextFormat":1,"textEdit":{"range":{"start":{"line":0,"character":4},"end":{"line":0,"character":6}},"newText":"Print"}}]}`,
			want:   "int",
			ok:     true,
		},
		{
			name:   "pure insertion after dot",
			doc:    "fmt.",
			result: `{"items":[{"label":"Print","sortText":"00000","insertTextFormat":1,"textEdit":{"range":{"start":{"line":0,"character":4},"end":{"line":0,"character":4}},"newText":"Print"}}]}`,
			want:   "Print",
			ok:     true,
		},
		{
			name:   "plain array result",
			doc:    "fmt.Pr",
			result: `[{"label":"Print","textEdit":{"range":{"start":{"line":0,"character":4},"end":{"line":0,"character":6}},"newText":"Print"}}]`,
			want:   "int",
			ok:     true,
		},
		{
			name:   "utf16 astral prefix",
			doc:    "// 😀 fo",
			result: `{"items":[{"label":"foo","textEdit":{"range":{"start":{"line":0,"character":6},"end":{"line":0,"character":8}},"newText":"foo"}}]}`,
			want:   "o",
			ok:     true,
		},
		{
			name:   "range ends before document end",
			doc:    "fmt.Println\nx",
			result: `{"items":[{"label":"Println","textEdit":{"range":{"start":{"line":0,"character":0},"end":{"line":0,"character":11}},"newText":"fmt.Println"}}]}`,
			ok:     false,
		},
		{
			name:   "overlap mismatch",
			doc:    "fmt.Pr",
			result: `{"items":[{"label":"Scan","textEdit":{"range":{"start":{"line":0,"character":4},"end":{"line":0,"character":6}},"newText":"Scan"}}]}`,
			ok:     false,
		},
		{
			name:   "empty suffix",
			doc:    "fmt.Pr",
			result: `{"items":[{"label":"Pr","textEdit":{"range":{"start":{"line":0,"character":4},"end":{"line":0,"character":6}},"newText":"Pr"}}]}`,
			ok:     false,
		},
		{
			name:   "snippet format",
			doc:    "fmt.",
			result: `{"items":[{"label":"Println","insertTextFormat":2,"textEdit":{"range":{"start":{"line":0,"character":4},"end":{"line":0,"character":4}},"newText":"Println(${1:x})"}}]}`,
			ok:     false,
		},
		{
			name:   "snippet markers in plain text",
			doc:    "fmt.",
			result: `{"items":[{"label":"Println","insertTextFormat":1,"textEdit":{"range":{"start":{"line":0,"character":4},"end":{"line":0,"character":4}},"newText":"Println($0)"}}]}`,
			ok:     false,
		},
		{
			name:   "command item",
			doc:    "fmt.",
			result: `{"items":[{"label":"Print","command":{"title":"x","command":"x"},"textEdit":{"range":{"start":{"line":0,"character":4},"end":{"line":0,"character":4}},"newText":"Print"}}]}`,
			ok:     false,
		},
		{
			name:   "additional edits rejected then valid item",
			doc:    "fmt.",
			result: `{"items":[{"label":"Print","sortText":"00000","additionalTextEdits":[{"range":{"start":{"line":0,"character":0},"end":{"line":0,"character":0}},"newText":"x"}],"textEdit":{"range":{"start":{"line":0,"character":4},"end":{"line":0,"character":4}},"newText":"Print"}},{"label":"Sprint","sortText":"00001","textEdit":{"range":{"start":{"line":0,"character":4},"end":{"line":0,"character":4}},"newText":"Sprint"}}]}`,
			want:   "Sprint",
			ok:     true,
		},
		{
			name:   "invalid line",
			doc:    "fmt.",
			result: `{"items":[{"label":"Print","textEdit":{"range":{"start":{"line":1,"character":0},"end":{"line":1,"character":0}},"newText":"Print"}}]}`,
			ok:     false,
		},
		{
			name:   "range splits surrogate",
			doc:    "// 😀 fo",
			result: `{"items":[{"label":"foo","textEdit":{"range":{"start":{"line":0,"character":4},"end":{"line":0,"character":8}},"newText":"😀 foo"}}]}`,
			ok:     false,
		},
		{
			name:   "character past line end",
			doc:    "fmt.",
			result: `{"items":[{"label":"Print","textEdit":{"range":{"start":{"line":0,"character":9},"end":{"line":0,"character":9}},"newText":"Print"}}]}`,
			ok:     false,
		},
		{
			name:   "item defaults editRange with textEditText",
			doc:    "fmt.Pr",
			result: `{"itemDefaults":{"editRange":{"start":{"line":0,"character":4},"end":{"line":0,"character":6}},"insertTextFormat":1},"items":[{"label":"Print","sortText":"0","textEditText":"Print"}]}`,
			want:   "int",
			ok:     true,
		},
		{
			name:   "item defaults insert replace editRange",
			doc:    "fmt.Pr",
			result: `{"itemDefaults":{"editRange":{"insert":{"start":{"line":0,"character":4},"end":{"line":0,"character":6}},"replace":{"start":{"line":0,"character":4},"end":{"line":0,"character":6}}}},"items":[{"label":"Print","textEditText":"Print"}]}`,
			want:   "int",
			ok:     true,
		},
		{
			name:   "insert replace edit",
			doc:    "fmt.Pr",
			result: `{"items":[{"label":"Print","textEdit":{"newText":"Print","insert":{"start":{"line":0,"character":4},"end":{"line":0,"character":6}},"replace":{"start":{"line":0,"character":4},"end":{"line":0,"character":6}}}}]}`,
			want:   "int",
			ok:     true,
		},
		{
			name:   "sortText skips invalid items",
			doc:    "fmt.",
			result: `{"items":[{"label":"Print","sortText":"00000","command":{"title":"x","command":"x"},"textEdit":{"range":{"start":{"line":0,"character":4},"end":{"line":0,"character":4}},"newText":"Print"}},{"label":"Sprint","sortText":"00001","textEdit":{"range":{"start":{"line":0,"character":4},"end":{"line":0,"character":4}},"newText":"Sprint"}},{"label":"Sprintf","textEdit":{"range":{"start":{"line":0,"character":4},"end":{"line":0,"character":4}},"newText":"Sprintf"}}]}`,
			want:   "Sprint",
			ok:     true,
		},
		{
			name:   "insertText without edit range appends at end",
			doc:    "fmt.",
			result: `{"items":[{"label":"Print","insertText":"Print"}]}`,
			want:   "Print",
			ok:     true,
		},
		{
			name:   "insertText without edit range replaces typed word",
			doc:    "fmt.Pr",
			result: `{"items":[{"label":"Print","insertText":"Print"}]}`,
			want:   "int",
			ok:     true,
		},
		{
			name:   "insertText without edit range that rewrites the word",
			doc:    "fmt.Pr",
			result: `{"items":[{"label":"Scan","insertText":"Scan"}]}`,
			ok:     false,
		},
		{
			name:   "insertText without edit range and utf16 word",
			doc:    "// 😀 fo",
			result: `{"items":[{"label":"foo","insertText":"foo"}]}`,
			want:   "o",
			ok:     true,
		},
		{
			name:   "item without text",
			doc:    "fmt.",
			result: `{"items":[{"label":"Print"}]}`,
			ok:     false,
		},
		{
			name:   "null result",
			doc:    "fmt.",
			result: `null`,
			ok:     false,
		},
		{
			name:   "empty items",
			doc:    "fmt.",
			result: `{"isIncomplete":false,"items":[]}`,
			ok:     false,
		},
		{
			name:   "trailing newline end position",
			doc:    "fmt.\n",
			result: `{"items":[{"label":"Print","insertText":"Print"}]}`,
			want:   "Print",
			ok:     true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := normalizeCompletion(tt.doc, []byte(tt.result))
			if ok != tt.ok || (ok && got != tt.want) {
				t.Fatalf("normalizeCompletion(%q) = %q, %v; want %q, %v", tt.doc, got, ok, tt.want, tt.ok)
			}
		})
	}
}

func TestNormalizeCompletionKeepsAppendOnly(t *testing.T) {
	doc := "package main\n\nimport \"fmt\"\n\nfunc main() {\n\tfmt.Pr"
	result := `{"items":[{"label":"Print","textEdit":{"range":{"start":{"line":5,"character":5},"end":{"line":5,"character":7}},"newText":"Print"}}]}`
	suffix, ok := normalizeCompletion(doc, []byte(result))
	if !ok {
		t.Fatal("expected a candidate")
	}
	if !strings.HasPrefix(doc+suffix, doc) {
		t.Fatalf("suffix rewrote the document: %q", suffix)
	}
	if want := "int"; suffix != want {
		t.Fatalf("suffix = %q; want %q", suffix, want)
	}
}

func TestTruncateUTF8(t *testing.T) {
	s := "aé😀z" // a | é(2) | emoji(4) | z
	tests := []struct {
		max  int
		want string
	}{
		{0, s},
		{1, "a"},
		{2, "a"},
		{3, "aé"},
		{6, "aé"},
		{7, "aé😀"},
		{8, s},
		{100, s},
	}
	for _, tt := range tests {
		if got := truncateUTF8(s, tt.max); got != tt.want {
			t.Errorf("truncateUTF8(%q, %d) = %q; want %q", s, tt.max, got, tt.want)
		}
	}
}

package main

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"unicode/utf8"
)

// LSP completion shapes. Positions use UTF-16 code units, as the protocol
// requires; byteOffsetAt converts them against the actual document bytes.

type position struct {
	Line      int `json:"line"`
	Character int `json:"character"`
}

type lspRange struct {
	Start position `json:"start"`
	End   position `json:"end"`
}

type completionList struct {
	IsIncomplete bool                    `json:"isIncomplete"`
	Items        []completionItem        `json:"items"`
	ItemDefaults *completionItemDefaults `json:"itemDefaults,omitempty"`
}

type completionItemDefaults struct {
	EditRange        json.RawMessage `json:"editRange,omitempty"`
	InsertTextFormat *int            `json:"insertTextFormat,omitempty"`
	InsertTextMode   *int            `json:"insertTextMode,omitempty"`
	Data             json.RawMessage `json:"data,omitempty"`
}

type completionItem struct {
	Label               string            `json:"label"`
	SortText            string            `json:"sortText,omitempty"`
	FilterText          string            `json:"filterText,omitempty"`
	InsertText          string            `json:"insertText,omitempty"`
	InsertTextFormat    *int              `json:"insertTextFormat,omitempty"`
	TextEdit            json.RawMessage   `json:"textEdit,omitempty"`
	TextEditText        *string           `json:"textEditText,omitempty"`
	AdditionalTextEdits []json.RawMessage `json:"additionalTextEdits,omitempty"`
	Command             json.RawMessage   `json:"command,omitempty"`
	Preselect           bool              `json:"preselect,omitempty"`
	Data                json.RawMessage   `json:"data,omitempty"`
}

type rawTextEdit struct {
	Range   *lspRange `json:"range,omitempty"`
	NewText *string   `json:"newText,omitempty"`
	Insert  *lspRange `json:"insert,omitempty"`
	Replace *lspRange `json:"replace,omitempty"`
}

// itemDefaults.editRange is either a plain Range or an InsertReplaceEdit.
type rawEditRange struct {
	Start   *position `json:"start,omitempty"`
	End     *position `json:"end,omitempty"`
	Insert  *lspRange `json:"insert,omitempty"`
	Replace *lspRange `json:"replace,omitempty"`
}

// normalizeCompletion picks the best completion item whose effect is a pure
// append to doc and returns that appended suffix.
func normalizeCompletion(doc string, raw json.RawMessage) (string, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return "", false
	}

	var (
		items    []completionItem
		defaults *completionItemDefaults
	)
	switch raw[0] {
	case '[':
		if err := json.Unmarshal(raw, &items); err != nil {
			return "", false
		}
	case '{':
		var list completionList
		if err := json.Unmarshal(raw, &list); err != nil {
			return "", false
		}
		items = list.Items
		defaults = list.ItemDefaults
	default:
		return "", false
	}

	orderCompletionItems(items)
	for i := range items {
		if suffix, ok := appendSuffix(doc, &items[i], defaults); ok {
			return suffix, true
		}
	}
	return "", false
}

// orderCompletionItems applies the protocol's sortText ordering. Items with a
// sortText are preferred in ascending order; unsorted items go last.
func orderCompletionItems(items []completionItem) {
	slices.SortStableFunc(items, func(a, b completionItem) int {
		aEmpty, bEmpty := a.SortText == "", b.SortText == ""
		switch {
		case aEmpty && bEmpty:
			return 0
		case aEmpty:
			return 1
		case bEmpty:
			return -1
		}
		return strings.Compare(a.SortText, b.SortText)
	})
}

// appendSuffix validates one item and returns the text it would append.
// Everything that is not a pure append is rejected: commands, additional edits,
// snippet syntax, and ranges that do not end at the document end or whose
// replaced text is not an exact prefix of the replacement.
func appendSuffix(doc string, item *completionItem, defaults *completionItemDefaults) (string, bool) {
	if !isNullJSON(item.Command) {
		return "", false
	}
	if len(item.AdditionalTextEdits) > 0 {
		return "", false
	}

	format := 1 // InsertTextFormat.PlainText
	if defaults != nil && defaults.InsertTextFormat != nil {
		format = *defaults.InsertTextFormat
	}
	if item.InsertTextFormat != nil {
		format = *item.InsertTextFormat
	}
	if format != 1 {
		return "", false
	}

	var (
		newText   string
		haveText  bool
		editRange *lspRange
	)

	if !isNullJSON(item.TextEdit) {
		var edit rawTextEdit
		if err := json.Unmarshal(item.TextEdit, &edit); err != nil {
			return "", false
		}
		switch {
		case edit.Insert != nil: // InsertReplaceEdit: insertion range only
			editRange = edit.Insert
		case edit.Range != nil:
			editRange = edit.Range
		default:
			return "", false
		}
		if edit.NewText == nil {
			return "", false
		}
		newText, haveText = *edit.NewText, true
	} else if item.TextEditText != nil {
		newText, haveText = *item.TextEditText, true
		r, ok := defaultEditRange(defaults)
		if !ok {
			return "", false
		}
		editRange = r
	} else if item.InsertText != "" {
		newText, haveText = item.InsertText, true
		r, ok := defaultEditRange(defaults)
		if !ok {
			return "", false
		}
		editRange = r
	}

	if !haveText || newText == "" || !utf8.ValidString(newText) {
		return "", false
	}
	if looksLikeSnippet(newText) {
		return "", false
	}

	var start, end position
	if editRange != nil {
		start, end = editRange.Start, editRange.End
	} else {
		// No explicit edit range: LSP clients replace the word at the cursor
		// by default, so mirror that. With a selector tail (".", no word)
		// this is a pure insertion at the document end.
		wordRange := defaultWordRange(doc)
		start, end = wordRange.Start, wordRange.End
	}

	startOff, ok := byteOffsetAt(doc, start)
	if !ok {
		return "", false
	}
	endOff, ok := byteOffsetAt(doc, end)
	if !ok {
		return "", false
	}
	if startOff > endOff || endOff != len(doc) {
		return "", false
	}

	typed := doc[startOff:endOff]
	if !strings.HasPrefix(newText, typed) {
		return "", false
	}
	suffix := newText[len(typed):]
	if suffix == "" {
		return "", false
	}
	return suffix, true
}

// defaultEditRange extracts an itemDefaults.editRange, which may be either a
// plain range or an insert/replace pair. ok=false means a default was present
// but unusable, in which case the item must not be treated as a pure insert.
func defaultEditRange(defaults *completionItemDefaults) (*lspRange, bool) {
	if defaults == nil || isNullJSON(defaults.EditRange) {
		return nil, true
	}
	var edit rawEditRange
	if err := json.Unmarshal(defaults.EditRange, &edit); err != nil {
		return nil, false
	}
	if edit.Insert != nil {
		return edit.Insert, true
	}
	if edit.Start != nil && edit.End != nil {
		return &lspRange{Start: *edit.Start, End: *edit.End}, true
	}
	return nil, false
}

func isNullJSON(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null"))
}

// looksLikeSnippet catches placeholder syntax that must never be emitted as
// literal Go source, even if a server mislabels the item as plain text.
func looksLikeSnippet(s string) bool {
	for i := 0; i+1 < len(s); i++ {
		if s[i] != '$' {
			continue
		}
		if s[i+1] == '{' || (s[i+1] >= '0' && s[i+1] <= '9') {
			return true
		}
	}
	return false
}

// defaultWordRange mirrors the range an LSP client applies when a completion
// item has text but no explicit edit range: the identifier word ending at the
// cursor. With no trailing word it is an empty range at the document end.
func defaultWordRange(doc string) lspRange {
	end := endPosition(doc)
	i := len(doc)
	for i > 0 {
		r, size := utf8.DecodeLastRuneInString(doc[:i])
		if !isIdentPart(r) {
			break
		}
		i -= size
	}
	if i == len(doc) {
		return lspRange{Start: end, End: end}
	}
	lineStart := strings.LastIndexByte(doc[:i], '\n') + 1
	start := position{
		Line:      strings.Count(doc[:i], "\n"),
		Character: utf16Len(doc[lineStart:i]),
	}
	return lspRange{Start: start, End: end}
}

// endPosition returns the UTF-16 position immediately after the last byte.
func endPosition(doc string) position {
	line := strings.Count(doc, "\n")
	last := doc
	if i := strings.LastIndexByte(doc, '\n'); i >= 0 {
		last = doc[i+1:]
	}
	return position{Line: line, Character: utf16Len(last)}
}

func utf16Len(s string) int {
	n := 0
	for _, r := range s {
		if r > 0xFFFF {
			n += 2
		} else {
			n++
		}
	}
	return n
}

// byteOffsetAt converts an LSP (line, UTF-16 character) position to a byte
// offset in doc. It fails for positions outside the document or inside a
// surrogate pair.
func byteOffsetAt(doc string, p position) (int, bool) {
	if p.Line < 0 || p.Character < 0 {
		return 0, false
	}
	off := 0
	for line := 0; line < p.Line; line++ {
		i := strings.IndexByte(doc[off:], '\n')
		if i < 0 {
			return 0, false
		}
		off += i + 1
	}
	if p.Character == 0 {
		return off, true
	}

	units := 0
	for off < len(doc) && doc[off] != '\n' {
		r, size := utf8.DecodeRuneInString(doc[off:])
		if r == utf8.RuneError && size == 1 {
			return 0, false
		}
		u := 1
		if r > 0xFFFF {
			u = 2
		}
		if units+u > p.Character {
			return 0, false // position splits a surrogate pair
		}
		units += u
		off += size
		if units == p.Character {
			return off, true
		}
	}
	if units == p.Character {
		return off, true
	}
	return 0, false
}

// truncateUTF8 cuts s to at most max bytes without splitting a rune.
func truncateUTF8(s string, max int) string {
	if max <= 0 || len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

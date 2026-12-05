package main

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// triggerMode selects which completion points are worth asking gopls about.
type triggerMode int

const (
	// triggerModeSelector only triggers in selector position (".", ".prefix").
	triggerModeSelector triggerMode = iota
	// triggerModeIdentifier triggers on any identifier prefix, selectors included.
	triggerModeIdentifier
)

func (m triggerMode) String() string {
	if m == triggerModeSelector {
		return "selector"
	}
	return "identifier"
}

func parseTriggerMode(s string) (triggerMode, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "selector":
		return triggerModeSelector, nil
	case "identifier":
		return triggerModeIdentifier, nil
	}
	return 0, fmt.Errorf("invalid -trigger %q (want selector or identifier)", s)
}

type triggerContext int

const (
	triggerNone triggerContext = iota
	triggerIdentifier
	triggerSelector
)

func (c triggerContext) String() string {
	switch c {
	case triggerSelector:
		return "selector"
	case triggerIdentifier:
		return "identifier"
	}
	return "none"
}

func (m triggerMode) accepts(doc string) bool {
	switch detectTrigger(doc) {
	case triggerSelector:
		return true
	case triggerIdentifier:
		return m == triggerModeIdentifier
	default:
		return false
	}
}

// detectTrigger classifies the token immediately before the cursor (the end of
// the committed source). A trailing identifier prefix preceded by '.' is a
// selector; a bare identifier prefix is an identifier. Pure numeric, empty and
// trailing-whitespace positions are not completion triggers.
func detectTrigger(doc string) triggerContext {
	if doc == "" {
		return triggerNone
	}
	end := len(doc)
	i := end
	hasLetter := false
	for i > 0 {
		r, size := utf8.DecodeLastRuneInString(doc[:i])
		if !isIdentPart(r) {
			break
		}
		if unicode.IsLetter(r) || r == '_' {
			hasLetter = true
		}
		i -= size
	}
	if i < end {
		if !hasLetter {
			return triggerNone
		}
		if i > 0 {
			if r, _ := utf8.DecodeLastRuneInString(doc[:i]); r == '.' {
				return triggerSelector
			}
		}
		return triggerIdentifier
	}
	if strings.HasSuffix(doc, ".") {
		return triggerSelector
	}
	return triggerNone
}

func isIdentPart(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r)
}

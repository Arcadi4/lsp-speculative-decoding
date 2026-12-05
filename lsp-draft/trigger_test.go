package main

import "testing"

func TestDetectTrigger(t *testing.T) {
	tests := []struct {
		doc  string
		want triggerContext
	}{
		{"", triggerNone},
		{"fmt.", triggerSelector},
		{"fmt.Pr", triggerSelector},
		{"foo.bar.Ba", triggerSelector},
		{"Pr", triggerIdentifier},
		{"pri", triggerIdentifier},
		{"foo(", triggerNone},
		{"foo ", triggerNone},
		{"foo\n", triggerNone},
		{"123", triggerNone},
		{"x123", triggerIdentifier},
		{"_", triggerIdentifier},
		{"变量", triggerIdentifier},
		{"fmt.变量", triggerSelector},
		{"😀", triggerNone},
		{".😀", triggerNone},
	}
	for _, tt := range tests {
		if got := detectTrigger(tt.doc); got != tt.want {
			t.Errorf("detectTrigger(%q) = %v; want %v", tt.doc, got, tt.want)
		}
	}
}

func TestTriggerModeAccepts(t *testing.T) {
	tests := []struct {
		mode triggerMode
		doc  string
		want bool
	}{
		{triggerModeSelector, "fmt.", true},
		{triggerModeSelector, "fmt.Pr", true},
		{triggerModeSelector, "pri", false},
		{triggerModeSelector, "foo ", false},
		{triggerModeIdentifier, "fmt.", true},
		{triggerModeIdentifier, "fmt.Pr", true},
		{triggerModeIdentifier, "pri", true},
		{triggerModeIdentifier, "123", false},
		{triggerModeIdentifier, "foo ", false},
	}
	for _, tt := range tests {
		if got := tt.mode.accepts(tt.doc); got != tt.want {
			t.Errorf("%v.accepts(%q) = %v; want %v", tt.mode, tt.doc, got, tt.want)
		}
	}
}

func TestParseTriggerMode(t *testing.T) {
	if m, err := parseTriggerMode("selector"); err != nil || m != triggerModeSelector {
		t.Fatalf("parseTriggerMode(selector) = %v, %v", m, err)
	}
	if m, err := parseTriggerMode(" identifier "); err != nil || m != triggerModeIdentifier {
		t.Fatalf("parseTriggerMode(identifier) = %v, %v", m, err)
	}
	if _, err := parseTriggerMode("nope"); err == nil {
		t.Fatal("expected an error for an unknown trigger mode")
	}
}

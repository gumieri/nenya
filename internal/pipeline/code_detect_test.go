package pipeline

import (
	"strings"
	"testing"
)

func TestDetectCodeFences(t *testing.T) {
	tests := []struct {
		name string
		text string
		want int
		lang string
	}{
		{"no fences", "hello world", 0, ""},
		{"single fence", "before\n```go\ncode\n```\nafter", 1, "go"},
		{"no language", "before\n```\ncode\n```\nafter", 1, ""},
		{"two fences", "```python\na\n```\nb\n```js\nc\n```", 2, ""},
		{"unmatched open", "```go\nno close", 0, ""},
		{"unmatched close", "no open\n```\n", 0, ""},
		{"four backticks", "````yaml\na\n````\n", 1, "yaml"},
		{"empty fence", "```\n```\n", 1, ""},
		{"fence in middle of line ignored", "hello ``` not a fence", 0, ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := DetectCodeFences(tt.text)
			if len(got) != tt.want {
				t.Errorf("got %d spans, want %d", len(got), tt.want)
				return
			}
			if tt.want > 0 && tt.lang != "" {
				if got[0].Language != tt.lang {
					t.Errorf("language = %q, want %q", got[0].Language, tt.lang)
				}
			}
		})
	}
}

func TestDetectCodeFences_SpanBoundaries(t *testing.T) {
	text := "before\n```go\nfunc main() {}\n```\nafter"
	spans := DetectCodeFences(text)
	if len(spans) != 1 {
		t.Fatalf("expected 1 span, got %d", len(spans))
	}
	span := spans[0]
	if span.Language != "go" {
		t.Errorf("language = %q, want %q", span.Language, "go")
	}
	if text[span.Start:span.Start+6] != "```go\n" {
		t.Errorf("span start mismatch: %q", text[span.Start:span.Start+6])
	}
	if !strings.HasSuffix(text[span.Start:span.End], "```") {
		t.Errorf("span end mismatch: %q", text[span.Start:span.End])
	}
	inner := text[span.Start:span.End]
	if !contains(inner, "func main() {}") {
		t.Errorf("span does not contain code body: %q", inner)
	}
}

func TestHasCodeFences(t *testing.T) {
	if HasCodeFences("no code here") {
		t.Error("expected false")
	}
	if !HasCodeFences("```go\ncode\n```") {
		t.Error("expected true")
	}
}

func contains(s, substr string) bool {
	return len(s) >= len(substr) && searchString(s, substr)
}

func searchString(s, sub string) bool {
	for i := 0; i <= len(s)-len(sub); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

// C050: the interior bounds exclude the fence lines themselves — the
// region the stem cloaker scans.
func TestCodeSpanInteriorOffsets(t *testing.T) {
	text := "before\n```go\nfunc main() {\n\tbody()\n}\n```\nafter"
	spans := DetectCodeFences(text)
	if len(spans) != 1 {
		t.Fatalf("expected 1 span, got %d", len(spans))
	}
	span := spans[0]
	interior := text[span.InteriorStart:span.InteriorEnd]
	if interior != "func main() {\n\tbody()\n}\n" {
		t.Errorf("interior mismatch: %q", interior)
	}
	if strings.Contains(text[span.InteriorStart:span.InteriorEnd], "```") {
		t.Errorf("interior must exclude the fence lines: %q", interior)
	}
}

// C050: whole-content Go-file identification — the head of the text must
// carry a package clause after optional comments/build lines; prose that
// merely contains the word "package" is not a Go file.
func TestLooksLikeGoFile(t *testing.T) {
	tests := []struct {
		name string
		text string
		want bool
	}{
		{"plain package clause", "package telemetry\n\nfunc F() {}\n", true},
		{"build tag and comments", "//go:build linux\n\n// Package telemetry does things.\npackage telemetry\n\nfunc F() {}\n", true},
		{"block comment header", "/*\nCopyright header.\n*/\npackage main\n", true},
		{"crlf", "package main\r\n\r\nfunc F() {}\r\n", true},
		{"prose mentioning package", "To package things, run:\n\n1. step one\n2. step two\n", false},
		{"snippet without clause", "func F() {\n\treturn\n}\n", false},
		{"empty", "", false},
		{"package mid-file only", "log line\nsome output\npackage reference in prose\n", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := LooksLikeGoFile(tt.text); got != tt.want {
				t.Errorf("LooksLikeGoFile = %v, want %v", got, tt.want)
			}
		})
	}
}

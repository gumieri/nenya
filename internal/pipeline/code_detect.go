package pipeline

import (
	"regexp"
	"strings"
)

// CodeSpan represents a detected code fence region within text.
type CodeSpan struct {
	Start    int
	End      int
	Language string
	// InteriorStart/InteriorEnd bound the code BETWEEN the fence lines
	// (excluding the opening and closing fence lines themselves) — the
	// region a language-aware pass (C050 stem cloaking) scans.
	InteriorStart int
	InteriorEnd   int
}

var fenceRe = regexp.MustCompile("(?m)^(`{3,})(\\w*)\\s*$")

// DetectCodeFences finds all markdown code fence pairs (```language ... ```)
// in text and returns their byte offsets and languages.
func DetectCodeFences(text string) []CodeSpan {
	matches := fenceRe.FindAllStringSubmatchIndex(text, -1)
	if len(matches)%2 != 0 {
		return nil
	}

	var spans []CodeSpan
	for i := 0; i < len(matches); i += 2 {
		openMatch := matches[i]
		closeMatch := matches[i+1]

		if closeMatch[0] <= openMatch[0] {
			continue
		}

		lang := ""
		if openMatch[4] != -1 && openMatch[5] != -1 {
			lang = strings.ToLower(text[openMatch[4]:openMatch[5]])
		}

		// The opening match ends at its line terminator (greedy \s*
		// backtracks to the $ before the newline); step past the newline
		// so the interior starts at the first code byte.
		interiorStart := openMatch[1]
		if interiorStart < len(text) && text[interiorStart] == '\n' {
			interiorStart++
		}

		spans = append(spans, CodeSpan{
			Start:    openMatch[0],
			End:      closeMatch[1],
			Language: lang,
			// The closing match starts at its line beginning, so the
			// interior is exactly the code between the fence lines.
			InteriorStart: interiorStart,
			InteriorEnd:   closeMatch[0],
		})
	}

	return spans
}

func HasCodeFences(text string) bool {
	return len(DetectCodeFences(text)) > 0
}

// looksLikeGoLine classifies one physical line for the Go-file head scan:
// "" (blank or whitespace), "comment", "package", or "code".
func looksLikeGoLine(line string) string {
	trimmed := strings.TrimLeft(line, " \t")
	if trimmed == "" {
		return ""
	}
	if strings.HasPrefix(trimmed, "//") {
		return "comment"
	}
	if strings.HasPrefix(trimmed, "/*") || strings.HasPrefix(trimmed, "*/") || inBlockCommentLine(trimmed) {
		return "comment"
	}
	if goPackageClause.MatchString(trimmed) {
		return "package"
	}
	return "code"
}

// inBlockCommentLine reports whether a line consists only of block-comment
// content or delimiters (conservative: any line inside an open block
// comment is comment, which the caller tracks by state).
func inBlockCommentLine(trimmed string) bool {
	return strings.Contains(trimmed, "/*") && !strings.Contains(trimmed, "package ")
}

var goPackageClause = regexp.MustCompile(`^package\s+[A-Za-z_]\w*(\s*//[^\n]*)?$`)

// looksLikeGoFileHeadBound bounds the head scan: a Go file's package
// clause sits in the first lines, after at most a build constraint and a
// doc comment — anything later is not a file head.
const (
	looksLikeGoFileMaxLines = 64
	looksLikeGoFileMaxBytes = 4096
)

// LooksLikeGoFile reports whether text reads as a Go source file: after
// optional comments, build constraints, and blank lines, a
// `package <name>` clause appears. A conservative structural test — the
// C050 stem cloaker runs only on surfaces this accepts, so a false
// positive would cloak ordinary prose (kept near-impossible by requiring
// the clause before any other code line); a false negative merely leaves
// identifiers visible (the safe direction, and why snippets without a
// clause need a go fence).
func LooksLikeGoFile(text string) bool {
	if len(text) == 0 {
		return false
	}
	head := text
	if len(head) > looksLikeGoFileMaxBytes {
		head = head[:looksLikeGoFileMaxBytes]
	}
	lines := 0
	inBlock := false
	for rest := head; lines < looksLikeGoFileMaxLines && rest != ""; {
		line := rest
		if idx := strings.IndexByte(rest, '\n'); idx >= 0 {
			line, rest = rest[:idx], rest[idx+1:]
		} else {
			rest = ""
		}
		lines++
		trimmed := strings.TrimRight(line, "\r")
		if inBlock {
			if strings.Contains(trimmed, "*/") {
				inBlock = false
			}
			continue
		}
		kind := looksLikeGoLine(trimmed)
		switch kind {
		case "":
			continue
		case "comment":
			if strings.HasPrefix(strings.TrimLeft(trimmed, " \t"), "/*") && !strings.Contains(trimmed, "*/") {
				inBlock = true
			}
			continue
		case "package":
			return true
		default:
			// The first non-comment, non-blank line is code but not the
			// package clause: not a file head.
			return false
		}
	}
	return false
}

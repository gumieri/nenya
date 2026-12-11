package tiktoken

import (
	"encoding/base64"
	"testing"
)

// Gateway Hardening II (work item 4b16e663): magic-byte validation of
// inlined images — the container signature decides, not the MIME label.

func encodeB64(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

// TestValidImagePayload pins the admission semantics: a declared sniffable
// container whose bytes match no known signature is MALFORMED; a known
// signature passes even when the dimension probe cannot read the header;
// remote URLs and unknown declared types pass (the provider owns those).
func TestValidImagePayload(t *testing.T) {
	goodPNG := encodeB64(pngHeader(10, 10))
	junk := encodeB64([]byte("not an image at all, just text bytes"))
	// The full 8-byte signature plus a truncated IHDR: dims unreadable, but
	// the signature decides — probe truncation is not corruption.
	truncatedPNG := encodeB64(pngHeader(10, 10)[:12])

	cases := []struct {
		name      string
		mediaType string
		payload   string
		want      bool
	}{
		{"declared png, real png", "image/png", goodPNG, true},
		{"declared png as data URI, real png", "", "data:image/png;base64," + goodPNG, true},
		{"declared png, junk bytes", "image/png", junk, false},
		{"declared png data URI, junk bytes", "", "data:image/png;base64," + junk, false},
		{"no declared type, junk bytes", "", junk, false},
		{"signature present, header truncated (probe limit is not corruption)", "image/png", truncatedPNG, true},
		{"remote url passes", "image/png", "https://example.invalid/pic.png", true},
		{"unknown declared type passes (provider decides)", "image/avif", junk, true},
		{"empty payload fails", "image/png", "", false},
		{"data uri without base64 payload fails", "", "data:image/svg+xml,<svg/>", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ValidImagePayload(tc.mediaType, tc.payload); got != tc.want {
				t.Fatalf("ValidImagePayload(%q, %.40q) = %v, want %v", tc.mediaType, tc.payload, got, tc.want)
			}
		})
	}
}

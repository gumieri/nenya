package util

import (
	"testing"
)

// Gateway Hardening II (work item 4b16e663): the media-limit phrase
// matcher feeding the recovery ladder.

func TestIsMediaLimitError(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   bool
	}{
		{"anthropic size cap", 400, `{"error":{"message":"image exceeds the maximum allowed size: 800x800 pixels"}}`, true},
		{"openai count cap", 400, `{"error":{"message":"Too many images in one request. Maximum is 20."}}`, true},
		{"count cap alt phrasing", 413, `{"error":{"message":"maximum number of images reached"}}`, true},
		{"size phrasing", 400, `{"error":{"message":"image is too large to process"}}`, true},
		{"unprocessable", 422, `{"error":{"message":"could not process image"}}`, true},
		{"generic family on 400", 400, `{"error":{"message":"payload too large"}}`, true},
		{"request too large 422", 422, `{"error":{"message":"request too large"}}`, true},
		{"bare 413 empty body trusts status", 413, ``, true},
		{"413 trusts status over rate-limit wording", 413, `{"error":{"message":"rate limit exceeded"}}`, true},
		{"wrong status ignored", 500, `{"error":{"message":"image exceeds the maximum allowed size"}}`, false},
		{"plain error ignored", 400, `{"error":{"message":"invalid JSON payload"}}`, false},
		{"rate limit veto", 429, `{"error":{"message":"Too many images, rate limit exceeded"}}`, false},
		{"rate-limit-wording veto at 400", 400, `{"error":{"message":"image exceeds limits, please slow down, rate limit exceeded"}}`, false},
		{"generic phrase vetoed at 400", 400, `{"error":{"message":"payload too large, rate limit exceeded"}}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsMediaLimitError(tc.status, tc.body); got != tc.want {
				t.Fatalf("IsMediaLimitError(%d, %.60q) = %v, want %v", tc.status, tc.body, got, tc.want)
			}
		})
	}
}

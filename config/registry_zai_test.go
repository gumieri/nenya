package config_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/nenya/config"
)

// TestBuiltinZAICodingPlanPeakWindows pins the GLM Coding Plan peak
// schedule: Mon–Fri 14:00–18:00 Singapore (UTC+8) = 06:00–10:00 UTC. The
// plan bills those hours at a quota multiplier on both the legacy per-prompt
// and the credits plans; the window feeds time-of-day cost labels and the
// optional peak_routing policy. A regression here is silent: a missing or
// wrong window shifts cost labels and (with peak_routing set) reroutes
// traffic without any runtime error, so the assertions are explicit.
func TestBuiltinZAICodingPlanPeakWindows(t *testing.T) {
	entry, ok := config.ProviderRegistry["zai-coding-plan"]
	if !ok {
		t.Fatal("zai-coding-plan missing from ProviderRegistry")
	}
	p := entry.ToProviderConfig()
	if len(p.PeakWindows) != 1 {
		t.Fatalf("peak windows = %d, want 1", len(p.PeakWindows))
	}
	w := p.PeakWindows[0]
	if w.Start != "06:00" || w.End != "10:00" || !w.WeekdaysOnly {
		t.Fatalf("window = %+v, want {Start:06:00 End:10:00 WeekdaysOnly:true}", w)
	}
	utc := time.UTC
	cases := []struct {
		day  time.Weekday
		hh   int
		mm   int
		want bool
	}{
		// Monday inside the block, including both edges (half-open).
		{time.Monday, 6, 0, true},
		{time.Monday, 7, 30, true},
		{time.Monday, 9, 59, true},
		{time.Monday, 10, 0, false},
		{time.Monday, 5, 59, false},
		// One inside-window case for each remaining weekday (the gate
		// treats all weekdays identically; this pins it literally).
		{time.Tuesday, 8, 30, true},
		{time.Wednesday, 6, 0, true},
		{time.Thursday, 9, 59, true},
		{time.Friday, 7, 0, true},
		// Off-peak afternoon UTC (22:00 UTC+8).
		{time.Wednesday, 14, 0, false},
		// Weekends are off-peak all day.
		{time.Saturday, 7, 0, false},
		{time.Sunday, 7, 0, false},
	}
	// Anchor on a known week: 2026-10-04 is a Sunday.
	base := time.Date(2026, 10, 4, 0, 0, 0, 0, utc)
	for _, tc := range cases {
		t.Run(fmt.Sprintf("%s %02d:%02d", tc.day, tc.hh, tc.mm), func(t *testing.T) {
			offset := (int(tc.day) - int(base.Weekday()) + 7) % 7
			at := base.AddDate(0, 0, offset).Add(time.Duration(tc.hh)*time.Hour + time.Duration(tc.mm)*time.Minute)
			if got := p.IsPeakAt(at); got != tc.want {
				t.Errorf("IsPeakAt(%s %02d:%02d UTC) = %v, want %v", tc.day, tc.hh, tc.mm, got, tc.want)
			}
		})
	}
}

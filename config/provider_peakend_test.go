package config

import (
	"testing"
	"time"
)

// TestProviderPeakWindowEnd pins the window-end helper (RED-first): the
// peak-exhaustion response's Retry-After (NENYA-467) needs the end instant
// of the window containing "now". Nil providers and providers without
// windows never match; a wrap window's end sits on the correct side of
// midnight; overlapping windows report the latest end so a back-off covers
// the whole covered span.
func TestProviderPeakWindowEnd(t *testing.T) {
	at := func(day int, h, m int) time.Time {
		return time.Date(2026, 10, day, h, m, 0, 0, time.UTC)
	}
	win := func(start, end string, weekdaysOnly bool) []PeakWindow {
		return []PeakWindow{{Start: start, End: end, WeekdaysOnly: weekdaysOnly}}
	}

	var nilP *Provider
	if _, ok := nilP.PeakWindowEnd(at(8, 7, 0)); ok {
		t.Fatal("nil provider must never report a window end")
	}
	if _, ok := (&Provider{}).PeakWindowEnd(at(8, 7, 0)); ok {
		t.Fatal("a provider without windows must never report a window end")
	}

	p := &Provider{PeakWindows: win("06:00", "10:00", false)}
	if end, ok := p.PeakWindowEnd(at(8, 7, 30)); !ok || !end.Equal(at(8, 10, 0)) {
		t.Fatalf("in-window end = %v, %v; want %v", end, ok, at(8, 10, 0))
	}
	if _, ok := p.PeakWindowEnd(at(8, 5, 59)); ok {
		t.Fatal("before the window must not report an end")
	}
	if _, ok := p.PeakWindowEnd(at(8, 10, 0)); ok {
		t.Fatal("the half-open end instant must not report an end")
	}

	wp := &Provider{PeakWindows: win("22:00", "02:00", false)}
	// 23:30 sits on the start side of the wrap: the end is tomorrow 02:00.
	if end, ok := wp.PeakWindowEnd(at(8, 23, 30)); !ok || !end.Equal(at(9, 2, 0)) {
		t.Fatalf("wrap start-side end = %v, %v; want %v", end, ok, at(9, 2, 0))
	}
	// 00:30 sits on the end side of the wrap: the end is today 02:00.
	if end, ok := wp.PeakWindowEnd(at(9, 0, 30)); !ok || !end.Equal(at(9, 2, 0)) {
		t.Fatalf("wrap end-side end = %v, %v; want %v", end, ok, at(9, 2, 0))
	}

	// A weekdays-only window is dark on weekends.
	wd := &Provider{PeakWindows: win("06:00", "10:00", true)}
	if _, ok := wd.PeakWindowEnd(at(10, 7, 0)); ok { // 2026-10-10 is a Saturday
		t.Fatal("a weekend instant must not report an end for a weekdays-only window")
	}

	// Overlapping windows: the latest end wins.
	op := &Provider{PeakWindows: win("06:00", "10:00", false)}
	op.PeakWindows = append(op.PeakWindows, PeakWindow{Start: "08:00", End: "12:00"})
	if end, ok := op.PeakWindowEnd(at(8, 9, 0)); !ok || !end.Equal(at(8, 12, 0)) {
		t.Fatalf("overlapping end = %v, %v; want %v", end, ok, at(8, 12, 0))
	}
}

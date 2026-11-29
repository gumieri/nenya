package stream

import (
	"strings"
	"sync"
	"testing"
)

// NENYA-366 pins: the package-hallucination advisory — install-command
// shapes per ecosystem, chunk-boundary spanning via the carried window,
// (ecosystem,name) dedup, the per-request cap, and nil-safety. The
// advisory NEVER mutates (observe-only by signature).

func TestAdvisoryExtractionPerEcosystem(t *testing.T) {
	cases := []struct {
		eco, name, text string
	}{
		{"pip", "requests", "run: pip install requests first"},
		{"pip", "httpx", "python3 -m pip install httpx==0.27"},
		{"npm", "lodash", "npm install lodash --save"},
		{"npm", "@scope/util", "npm i @scope/util"},
		{"yarn", "left-pad", "yarn add left-pad"},
		{"pnpm", "axios", "pnpm add axios"},
		{"cargo", "serde", "cargo add serde --features derive"},
		{"gem", "rails", "gem install rails"},
		{"go", "golang.org/x/tools", "go install golang.org/x/tools@latest"},
		{"go", "x/y", "go get -u x/y"},
		{"go", "pkg", "go install -v pkg"},
		{"dotnet", "Newtonsoft.Json", "dotnet add package Newtonsoft.Json"},
		{"composer", "laravel/framework", "composer require laravel/framework"},
	}
	for _, tc := range cases {
		t.Run(tc.eco+"/"+tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var got []AdvisedPackage
			a := NewPackageAdvisory(func(p AdvisedPackage) {
				mu.Lock()
				got = append(got, p)
				mu.Unlock()
			})
			a.ObserveText(tc.text)
			mu.Lock()
			defer mu.Unlock()
			if len(got) != 1 || got[0].Ecosystem != tc.eco || got[0].Name != tc.name {
				t.Fatalf("got %+v, want %s/%s", got, tc.eco, tc.name)
			}
		})
	}
}

func TestAdvisoryNoFalsePositiveOnProse(t *testing.T) {
	var fired int
	a := NewPackageAdvisory(func(p AdvisedPackage) { fired++ })
	a.ObserveText("you can install the package later; pip is the installer. The `install` verb alone proves nothing.")
	if fired != 0 {
		t.Fatalf("prose fired %d advisories", fired)
	}
}

// TestAdvisoryFlagsAndCase pins the round-1 LOW fixes: long flags are
// consumed (never captured as packages), capitalization folds, and the
// capture is the FIRST package token after the flags (one advisory per
// command — the designed v1 semantics).
func TestAdvisoryFlagsAndCase(t *testing.T) {
	var mu sync.Mutex
	var seen []AdvisedPackage
	a := NewPackageAdvisory(func(p AdvisedPackage) {
		mu.Lock()
		seen = append(seen, p)
		mu.Unlock()
	})
	a.ObserveText("Pip Install Requests --index-url https://x --quiet")
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 1 {
		t.Fatalf("sightings = %+v, want exactly [pip/Requests]", seen)
	}
	if seen[0].Name != "Requests" || strings.HasPrefix(seen[0].Name, "-") || strings.HasPrefix(seen[0].Name, "http") {
		t.Fatalf("flag/case extraction failed: %+v", seen)
	}
}

func TestAdvisoryDedupsAndCaps(t *testing.T) {
	var mu sync.Mutex
	var seen []AdvisedPackage
	a := NewPackageAdvisory(func(p AdvisedPackage) {
		mu.Lock()
		seen = append(seen, p)
		mu.Unlock()
	})
	a.ObserveText("pip install requests")
	// Real deltas concatenate: the continuation carries its own leading
	// space, so the window join is faithful and the duplicate dedupes.
	a.ObserveText(" then pip install requests again")
	if len(seen) != 1 {
		t.Fatalf("dedup failed: %+v", seen)
	}
	// Cap: 9 distinct packages, 8 notified.
	var b strings.Builder
	for i := 0; i < 9; i++ {
		b.WriteString("pip install pkg-")
		b.WriteRune(rune('a' + i))
		b.WriteString("; ")
	}
	a.ObserveText(b.String())
	mu.Lock()
	n := len(seen)
	mu.Unlock()
	if n != MaxAdvisedPerRequest {
		t.Fatalf("sightings = %d, want capped %d", n, MaxAdvisedPerRequest)
	}
}

func TestAdvisorySpanningChunks(t *testing.T) {
	var mu sync.Mutex
	var seen []AdvisedPackage
	a := NewPackageAdvisory(func(p AdvisedPackage) {
		mu.Lock()
		seen = append(seen, p)
		mu.Unlock()
	})
	// The command splits across chunks: the carried window re-joins it.
	a.ObserveText("run pip ")
	a.ObserveText("install hiddenpkg now")
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 1 || seen[0].Name != "hiddenpkg" {
		t.Fatalf("spanning chunks missed: %+v", seen)
	}
}

// TestAdvisoryGoLocalPathsNotAdvised pins the round-2 LOW fix: the go
// pattern's capture excludes leading `-` and `.` — flags are eaten and
// local paths (`./...`) are not registry packages, so neither advises.
func TestAdvisoryGoLocalPathsNotAdvised(t *testing.T) {
	var fired int
	a := NewPackageAdvisory(func(p AdvisedPackage) { fired++ })
	a.ObserveText("go install -v ./...")
	a.ObserveText("go get -u")
	if fired != 0 {
		t.Fatalf("local path/flag captures fired: %d", fired)
	}
}

func TestAdvisoryNilSafe(t *testing.T) {
	var a *PackageAdvisory
	a.ObserveText("pip install anything") // must not panic
}

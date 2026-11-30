package stream

import (
	"regexp"
	"sync"
)

// AdvisedPackage is one package-reference sighting the advisory
// surfaced.
type AdvisedPackage struct {
	Ecosystem string `json:"ecosystem"`
	Name      string `json:"name"`
}

// packageAdvisoryPatterns are the install-command patterns, one per
// supported ecosystem (closed set). Each captures the package
// reference: (?i) folds CLI capitalization ("Pip Install" is common in
// model prose), the flag-eater consumes single- AND long flags so
// `--index-url` is never captured as a package, and the capture's
// first character excludes `-` so a residual dash-leading token cannot
// advise. npm scoped names (@scope/pkg) are covered by the npm
// alternation. The advisory NEVER verifies existence — offline the
// gateway cannot — it surfaces install instructions so operators can
// gate them downstream. Boundary: model TEXT surfaces only — the
// tool-call execution channel is a different walker and is unobserved.
var packageAdvisoryPatterns = []struct {
	ecosystem string
	re        *regexp.Regexp
}{
	{"pip", regexp.MustCompile(`(?i)(?:pip3?|python3? -m pip)\s+install\s+(?:-[A-Za-z-]+\s+)*([A-Za-z0-9_][A-Za-z0-9_.\-]*)`)},
	{"npm", regexp.MustCompile(`(?i)npm\s+(?:install|i|exec)\s+(?:-[A-Za-z-]+\s+)*((?:@[a-z0-9-._~]+/)?[a-z0-9._~][a-z0-9-._~]*)`)},
	{"yarn", regexp.MustCompile(`(?i)yarn\s+(?:add|dlx)\s+(?:-[A-Za-z-]+\s+)*((?:@[a-z0-9-._~]+/)?[a-z0-9._~][a-z0-9-._~]*)`)},
	{"pnpm", regexp.MustCompile(`(?i)pnpm\s+(?:add|dlx)\s+(?:-[A-Za-z-]+\s+)*((?:@[a-z0-9-._~]+/)?[a-z0-9._~][a-z0-9-._~]*)`)},
	{"cargo", regexp.MustCompile(`(?i)cargo\s+(?:add|install)\s+(?:-[A-Za-z-]+\s+)*([A-Za-z0-9_][A-Za-z0-9_\-]*)`)},
	{"gem", regexp.MustCompile(`(?i)gem\s+install\s+(?:-[A-Za-z-]+\s+)*([A-Za-z0-9_][A-Za-z0-9_\-]*)`)},
	{"go", regexp.MustCompile(`(?i)go\s+(?:install|get)\s+(?:-[A-Za-z-]+\s+)*([A-Za-z0-9_][A-Za-z0-9_./\-]*)`)},
	{"dotnet", regexp.MustCompile(`(?i)dotnet\s+add\s+package\s+(?:-[A-Za-z-]+\s+)*([A-Za-z0-9_][A-Za-z0-9_.]*)`)},
	{"composer", regexp.MustCompile(`(?i)composer\s+(?:require|create-project)\s+(?:-[A-Za-z-]+\s+)*([A-Za-z0-9_][A-Za-z0-9_/.\-]*)`)},
}

// packageAdvisoryWindowRunes is the carried tail: an install command
// split across SSE chunks is still matched, because each observation
// scans tail+delta and sightings dedupe by (ecosystem, name).
const packageAdvisoryWindowRunes = 256

// PackageAdvisory is the NENYA-366 watcher: an ADVISORY-only egress
// observer that surfaces package-install instructions in model output.
// It never mutates the stream and never verifies a package's existence
// — offline the gateway cannot — it makes the hallucination-squatting
// risk surface visible so operators can gate it downstream. Sightings
// dedupe by (ecosystem, name) per watcher (one per request) and are
// delivered inline through the onSighting callback (capped). All
// methods are safe for concurrent use.
type PackageAdvisory struct {
	mu         sync.Mutex
	seen       map[string]bool
	window     []rune
	sightings  int
	onSighting func(AdvisedPackage)
}

// MaxAdvisedPerRequest caps the inline notifications per watcher.
const MaxAdvisedPerRequest = 8

// NewPackageAdvisory creates a per-request advisory watcher; onSighting
// fires (synchronously, under the watcher lock — keep it cheap) for
// each new distinct package reference until the cap.
func NewPackageAdvisory(onSighting func(AdvisedPackage)) *PackageAdvisory {
	return &PackageAdvisory{seen: map[string]bool{}, onSighting: onSighting}
}

// ObserveText scans one text surface (a delta, a buffered body
// segment) plus the carried tail window, notifying the callback for
// NEW sightings up to the cap. Overlapping re-scans are harmless:
// sightings dedupe by (ecosystem, name). The window ALWAYS advances —
// even after the cap is reached — so post-cap chunks keep their split
// commands matched (marked seen, silently absorbed).
func (a *PackageAdvisory) ObserveText(text string) {
	if a == nil || a.onSighting == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	runes := []rune(text)
	scan := append(append([]rune{}, a.window...), runes...)
	var fresh []AdvisedPackage
	for _, pat := range packageAdvisoryPatterns {
		for _, m := range pat.re.FindAllStringSubmatch(string(scan), -1) {
			name := m[1]
			if name == "" || a.seen[pat.ecosystem+"|"+name] {
				continue
			}
			a.seen[pat.ecosystem+"|"+name] = true
			fresh = append(fresh, AdvisedPackage{Ecosystem: pat.ecosystem, Name: name})
		}
	}
	// The window always advances — even past the notification cap — so
	// split commands in post-cap chunks still resolve (and are silently
	// absorbed rather than re-scanned forever).
	if len(scan) > packageAdvisoryWindowRunes {
		scan = scan[len(scan)-packageAdvisoryWindowRunes:]
	}
	a.window = append(a.window[:0], scan...)
	for _, pkg := range fresh {
		if a.sightings >= MaxAdvisedPerRequest {
			return
		}
		a.sightings++
		a.onSighting(pkg)
	}
}

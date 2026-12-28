package netutil

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
)

// MinTLSVersion is the explicit client-side TLS floor applied to every
// outbound transport. Go's default already rejects anything older in
// practice, but pinning it makes the policy explicit and auditable
// (NENYA-137).
const MinTLSVersion = tls.VersionTLS12

// ApplyTransportSecurity pins the outbound TLS floor on a transport.
// Idempotent; preserves any TLSClientConfig already set (only MinVersion
// is forced up to MinTLSVersion).
func ApplyTransportSecurity(t *http.Transport) {
	if t == nil {
		return
	}
	if t.TLSClientConfig == nil {
		t.TLSClientConfig = &tls.Config{}
	}
	if t.TLSClientConfig.MinVersion < MinTLSVersion {
		t.TLSClientConfig.MinVersion = MinTLSVersion
	}
	// A non-nil TLSClientConfig disables the automatic HTTP/2 upgrade —
	// re-enable it explicitly so the floor does not cost h2.
	t.ForceAttemptHTTP2 = true
}

// ApplyHTTPVersionPin pins a transport's HTTP protocol version (NENYA-493):
// only "http1" changes anything — it disables the HTTP/2 attempt and swaps
// in an empty TLSNextProto map (the standard-library supported way to
// remove the h2 ALPN bundle entirely; ForceAttemptHTTP2=false alone does
// not undo an already-configured h2 path). "" and "auto" keep the fleet
// default (HTTP/2 attempted). Must run AFTER ApplyTransportSecurity, which
// sets ForceAttemptHTTP2=true.
func ApplyHTTPVersionPin(t *http.Transport, version string) {
	if t == nil || version != "http1" {
		return
	}
	t.ForceAttemptHTTP2 = false
	t.TLSNextProto = make(map[string]func(string, *tls.Conn) http.RoundTripper)
}

// LoadCABundle reads a PEM-encoded certificate bundle from path and returns
// a cert pool containing the system roots plus the bundled certificates, so
// a private CA grants trust without disabling system trust.
func LoadCABundle(path string) (*x509.CertPool, error) {
	if path == "" {
		return nil, fmt.Errorf("ca bundle path is empty")
	}
	pem, err := os.ReadFile(path) // #nosec G304 -- path comes from validated operator config
	if err != nil {
		return nil, fmt.Errorf("read ca bundle %q: %w", path, err)
	}
	pool, err := x509.SystemCertPool()
	if err != nil {
		// System pool unavailable (rare); start from an empty pool.
		pool = x509.NewCertPool()
	}
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("ca bundle %q contains no parseable PEM certificates", path)
	}
	return pool, nil
}

// parseProxy parses and validates a configured egress proxy URL. Error
// messages never embed the raw URL: operator proxy URLs may embed
// credentials. Schemes http, https, socks5, and socks5h (DNS resolution
// via the proxy — supported by net/http transports) are accepted; anything
// else (or an unparseable URL) is rejected at startup rather than at first
// dial.
func parseProxy(raw string) (*url.URL, error) {
	if raw == "" {
		return nil, fmt.Errorf("proxy url is empty")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid proxy url (unparseable)")
	}
	if u.Host == "" {
		return nil, fmt.Errorf("proxy url is missing a host")
	}
	switch u.Scheme {
	case "http", "https", "socks5", "socks5h":
	default:
		return nil, fmt.Errorf("unsupported proxy scheme %q (want http, https, socks5, or socks5h)", u.Scheme)
	}
	return u, nil
}

// RedactedUserinfoSentinel replaces credential-bearing userinfo in
// redacted URL output.
const RedactedUserinfoSentinel = "[REDACTED]"

// RedactURLUserinfo replaces the userinfo of a URL (proxy credentials are
// accepted in userinfo form by design) with a sentinel, leaving the rest of
// the URL visible. The strip is best-effort: it does not require the URL to
// parse, so a malformed string cannot smuggle a credential past it, and only
// an "@" that precedes the authority terminator (/ ? #) is treated as
// userinfo, so an "@" in a path or query is left alone. Credential-free
// inputs are returned unchanged. Shared by the diagnostic CLI surface and the
// request logger (NENYA-145): a first-party output channel must never echo a
// credential.
func RedactURLUserinfo(raw string) string {
	if raw == "" {
		return raw
	}
	prefix, rest := "", raw
	if sep := strings.Index(raw, "://"); sep >= 0 {
		prefix, rest = raw[:sep+3], raw[sep+3:]
	}
	// Only a credential-looking userinfo is redacted: an "@" in a path or a
	// query is not one. Everything before the "@" is replaced (over-redaction
	// is safe for a diagnostic), and the sentinel is inserted literally rather
	// than through url.User, which would percent-encode its brackets.
	at := strings.IndexByte(rest, '@')
	if at < 0 || strings.ContainsAny(rest[:at], "/?#") {
		return raw
	}
	return prefix + RedactedUserinfoSentinel + "@" + rest[at+1:]
}

// redactedQueryKeys is the closed set of query-parameter names (lowercase,
// whitespace-trimmed, matched case-insensitively) whose values are redacted
// on first-party diagnostic surfaces. Conservative by design: only
// credential-shaped keys are matched, so legitimate parameters (q, repo,
// page) pass through unmangled. Over-redaction is safe for diagnostics;
// under-redaction is not, so every near-miss spelling the codebase's own
// comment mandates ("any near-miss spelling … belongs here") lives here.
var redactedQueryKeys = map[string]struct{}{
	"authorization": {},
	"auth":          {},
	"auth_token":    {},
	"token":         {},
	"access_token":  {},
	"refresh_token": {},
	"id_token":      {},
	"session_token": {},
	"api_key":       {},
	"apikey":        {},
	"api-key":       {},
	"app_key":       {},
	"accesskey":     {},
	"key":           {},
	"secret":        {},
	"client_secret": {},
	"private_key":   {},
	"password":      {},
	"passwd":        {},
	"pwd":           {},
	"credential":    {},
	"session_key":   {},
	"sig":           {},
	"signature":     {},
}

// RedactURLQueryCredentials redacts the values of credential-shaped query
// parameters in a URL string (NENYA-369: Z.AI's legacy MCP SSE fallback
// carries the API key as ?Authorization=<key>, and query strings are NOT
// covered by the userinfo redactor — an "@" in a query is left alone by
// design). Used on first-party diagnostic surfaces — `nenya describe`'s MCP
// server urls and the MCP transports' connect logs — so a credential in a
// URL query never reaches an operator paste or a log file.
//
// The URL is re-encoded (query parameter order may normalize). A query
// that fails url.ParseQuery (semicolon-separated pairs, invalid
// percent-escapes: ParseQuery drops such pairs) fails closed: the whole
// query is replaced by the redaction sentinel, because a credential could
// hide in exactly the pairs that were dropped. The same applies when the
// URL does not even url.Parse — describe composes this redactor AFTER the
// userinfo one, and the userinfo sentinel makes the URL unparseable — so
// on a parse failure everything from "?" is replaced too.
//
// Sentinel spellings differ by branch: the success path emits the
// percent-encoded %5BREDACTED%5D (query re-encoded), the fail-closed
// branches emit the literal [REDACTED] (nothing was parseable to encode).
// Both are grep-targets for operators auditing redacted output.
func RedactURLQueryCredentials(raw string) string {
	if raw == "" || !strings.Contains(raw, "?") {
		return raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		q := strings.IndexByte(raw, '?')
		return raw[:q] + "?" + RedactedUserinfoSentinel
	}
	if u.RawQuery == "" {
		return raw
	}
	q, perr := url.ParseQuery(u.RawQuery)
	if perr != nil {
		u.RawQuery = RedactedUserinfoSentinel
		return u.String()
	}
	changed := false
	for key, vals := range q {
		lower := strings.ToLower(strings.TrimSpace(key))
		if _, hit := redactedQueryKeys[lower]; !hit {
			continue
		}
		for i := range vals {
			vals[i] = RedactedUserinfoSentinel
		}
		changed = true
	}
	if !changed {
		return raw
	}
	u.RawQuery = q.Encode()
	return u.String()
}

// SafeURL is the single choke point for any URL that reaches a log line
// or an operator-readable error string: it composes BOTH redaction axes
// — userinfo credentials (NENYA-145) and credential-shaped query
// parameters (NENYA-476). Composition order matters: the userinfo
// sentinel makes the URL unparseable, and RedactURLQueryCredentials
// fails closed on unparseable URLs by replacing the whole query — so
// userinfo MUST run first. Before NENYA-476 only the two MCP transport
// log sites composed both axes by hand; every other URL site redacted
// one axis or none.
func SafeURL(raw string) string {
	return RedactURLQueryCredentials(RedactURLUserinfo(raw))
}

// ValidateProxyURL checks a configured egress proxy URL, rejecting an
// unparseable URL, a missing host, or an unsupported scheme at startup
// rather than at first dial.
func ValidateProxyURL(raw string) error {
	_, err := parseProxy(raw)
	return err
}

// ProxyOrDefault returns a transport Proxy function honoring the explicit
// proxy URL when set, falling back to the standard environment variables
// (HTTPS_PROXY/NO_PROXY) — the enterprise-egress default. An invalid
// explicit URL returns an error; validate at startup via ValidateProxyURL.
func ProxyOrDefault(proxyURL string) (func(*http.Request) (*url.URL, error), error) {
	if proxyURL == "" {
		return http.ProxyFromEnvironment, nil
	}
	u, err := parseProxy(proxyURL)
	if err != nil {
		return nil, err
	}
	return http.ProxyURL(u), nil
}

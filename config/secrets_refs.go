package config

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Secret reference prefixes (NENYA-166). A provider key value starting with
// one of these is a live reference resolved at load and re-resolved on every
// SIGHUP reload, so rotating the underlying secret is a reload with no
// restart. Anything else is a literal credential.
const (
	// SecretRefEnvPrefix marks a provider key as an environment-variable
	// reference: "env:OPENAI_API_KEY".
	SecretRefEnvPrefix = "env:"
	// SecretRefFilePrefix marks a provider key as a file reference:
	// "file:/run/secrets/openai_key" (absolute) or a path under the config
	// root in directory mode.
	SecretRefFilePrefix = "file:"
)

// DefaultSecretResolutionTimeout bounds each secret-source read (NENYA-166):
// a hanging source — an open FIFO with no writer, a slow volume mount —
// must never wedge load, reload, or shutdown.
var DefaultSecretResolutionTimeout = 2 * time.Second

// MaxSecretResolutionTimeoutSeconds caps the operator's resolution bound.
const MaxSecretResolutionTimeoutSeconds = 60

// SecretReferenceError names the provider whose key reference failed, for a
// load/reload message that points at the exact fix.
type SecretReferenceError struct {
	// Provider is the secrets.provider_keys entry name.
	Provider string
	// Ref is the raw reference value (never the resolved credential).
	Ref string
	// Err is the cause (missing env var, missing/empty/hanging file).
	Err error
}

func (e SecretReferenceError) Error() string {
	return fmt.Sprintf("provider_keys[%q] reference %q: %v", e.Provider, e.Ref, e.Err)
}

// EffectiveSecretResolutionTimeout returns the resolution bound: the configured
// seconds when positive, DefaultSecretResolutionTimeout when absent, and the
// MaxSecretResolutionTimeoutSeconds cap for anything larger. Nil-safe.
func (c *Config) EffectiveSecretResolutionTimeout() time.Duration {
	n := 0
	if c != nil && c.Governance.SecretResolutionTimeoutSeconds != nil {
		n = *c.Governance.SecretResolutionTimeoutSeconds
	}
	if n <= 0 {
		return DefaultSecretResolutionTimeout
	}
	if n > MaxSecretResolutionTimeoutSeconds {
		return MaxSecretResolutionTimeoutSeconds * time.Second
	}
	return time.Duration(n) * time.Second
}

// IsSecretReference reports whether a provider key value is a well-formed
// env:/file: reference. A malformed prefix ("env:", "file:" with no body) is
// NOT one: the strength validation treats it as a (bad) literal.
func IsSecretReference(value string) bool {
	if strings.HasPrefix(value, SecretRefEnvPrefix) {
		return len(strings.TrimSpace(value[len(SecretRefEnvPrefix):])) > 0
	}
	if strings.HasPrefix(value, SecretRefFilePrefix) {
		return len(strings.TrimSpace(value[len(SecretRefFilePrefix):])) > 0
	}
	return false
}

// ResolveProviderKeyReferences resolves the env:/file: references in
// secrets.provider_keys in place (NENYA-166): at boot and on every reload, so
// a rotated secret is picked up without a restart. Fail closed: every
// resolution failure (missing/empty env var, missing/empty/hanging file) is an
// error — an unresolved reference must never silently become an empty
// credential, which is how a serving provider loses its key.
//
// configRoot is the directory-mode config root (empty in file mode); relative
// file: paths resolve under it and must not escape it. timeout bounds each
// file read.
func ResolveProviderKeyReferences(secrets *SecretsConfig, configRoot string, timeout time.Duration) error {
	if secrets == nil {
		return nil
	}
	var errs []error
	for _, name := range sortedProviderKeyNames(secrets) {
		value := secrets.ProviderKeys[name]
		if !IsSecretReference(value) {
			continue
		}
		resolved, err := resolveSecretReference(value, configRoot, timeout)
		if err != nil {
			// The raw reference is what the operator wrote (in secrets.json,
			// which they already hold): it names the fix without exposing the
			// resolved credential.
			errs = append(errs, SecretReferenceError{Provider: name, Ref: value, Err: err})
			continue
		}
		secrets.ProviderKeys[name] = resolved
	}
	if len(errs) == 0 {
		return nil
	}
	return errors.Join(errs...)
}

// ResolveSecretValueReferences resolves the env:/file: references in
// secrets.secret_values in place (NENYA-350), with the same fail-closed
// semantics and timing as the provider keys (boot + every SIGHUP reload,
// so a rotated literal is picked up without a restart). Errors name the
// list INDEX, never the value.
func ResolveSecretValueReferences(secrets *SecretsConfig, configRoot string, timeout time.Duration) error {
	if secrets == nil {
		return nil
	}
	var errs []error
	for i, value := range secrets.SecretValues {
		if !IsSecretReference(value) {
			continue
		}
		resolved, err := resolveSecretReference(value, configRoot, timeout)
		if err != nil {
			errs = append(errs, fmt.Errorf("secret_values[%d] (%s): %w", i, value, err))
			continue
		}
		secrets.SecretValues[i] = resolved
	}
	if len(errs) == 0 {
		return nil
	}
	return errors.Join(errs...)
}

// ResolveExchangeSubjectReferences resolves the explicit env:/file: subject
// credentials declared on provider_key_exchange entries (issue d2e00e40)
// into ProviderKeyExchangeSubjects. Called at load and on every SIGHUP
// beside the provider-key resolution, and fail-closed the same way: a
// non-reference subject or an unresolvable reference refuses the whole
// load. Entries without an explicit Subject are skipped (their subject
// lives in the provider_keys entry, resolved by the NENYA-166 pass).
func ResolveExchangeSubjectReferences(secrets *SecretsConfig, configRoot string, timeout time.Duration) error {
	if secrets == nil || len(secrets.ProviderKeyExchange) == 0 {
		return nil
	}
	var errs []error
	for name, xc := range secrets.ProviderKeyExchange {
		if xc.Subject == "" {
			continue
		}
		if !IsSecretReference(xc.Subject) {
			errs = append(errs, fmt.Errorf("provider_key_exchange.%s: subject must be an env:/file: reference, got an inline value", name))
			continue
		}
		resolved, err := resolveSecretReference(xc.Subject, configRoot, timeout)
		if err != nil {
			errs = append(errs, fmt.Errorf("provider_key_exchange.%s: %w", name, err))
			continue
		}
		if secrets.ProviderKeyExchangeSubjects == nil {
			secrets.ProviderKeyExchangeSubjects = make(map[string]string)
		}
		secrets.ProviderKeyExchangeSubjects[name] = resolved
	}
	if len(errs) == 0 {
		return nil
	}
	return errors.Join(errs...)
}

// resolveSecretReference resolves one reference to its concrete credential.
func resolveSecretReference(value, configRoot string, timeout time.Duration) (string, error) {
	switch {
	case strings.HasPrefix(value, SecretRefEnvPrefix):
		name := strings.TrimSpace(value[len(SecretRefEnvPrefix):])
		v, ok := os.LookupEnv(name)
		if !ok {
			return "", fmt.Errorf("environment variable %s is not set", name)
		}
		if strings.TrimSpace(v) == "" {
			return "", fmt.Errorf("environment variable %s is empty", name)
		}
		return strings.TrimSpace(v), nil

	case strings.HasPrefix(value, SecretRefFilePrefix):
		path := strings.TrimSpace(value[len(SecretRefFilePrefix):])
		path, err := resolveSecretFilePath(path, configRoot)
		if err != nil {
			return "", err
		}
		return readSecretFileBounded(path, timeout)

	default:
		// Not a reference: resolveSecretReference is only called on
		// IsSecretReference values; this is a programming error guard.
		return value, nil
	}
}

// containmentPrefix returns the path prefix every contained path must carry:
// root + separator, except the filesystem root itself (whose separator would
// otherwise double: root "/" + "/" = "//" rejects everything).
func containmentPrefix(root string) string {
	if root == string(filepath.Separator) {
		return root
	}
	return root + string(filepath.Separator)
}

// resolveSecretFilePath validates a file: target: absolute, or relative within
// the config root in directory mode (path traversal is rejected — NENYA-166
// keeps the repository's file-path security rule).
// Threat model: containment is verified on the resolved path, but the file
// is later re-opened BY NAME (readSecretFileBounded), so the guard is
// against config-directory accidents — traversal, links, misplacement — not
// a hostile local writer racing the path swap.
func resolveSecretFilePath(path, configRoot string) (string, error) {
	if filepath.IsAbs(path) {
		return filepath.Clean(path), nil
	}
	if configRoot == "" {
		return "", fmt.Errorf("relative file: reference %q requires a config directory (directory mode)", path)
	}
	joined, err := filepath.Abs(filepath.Join(configRoot, path))
	if err != nil {
		return "", fmt.Errorf("invalid file: path %q: %w", path, err)
	}
	root := CleanAbs(configRoot)
	// The containment compares use a root-relative prefix; a pathological
	// configRoot of "/" must not turn the prefix into "//" (which rejects
	// everything with a misleading message).
	prefix := containmentPrefix(root)
	if joined == root {
		return "", fmt.Errorf("file: path %q is the config directory itself", path)
	}
	if !strings.HasPrefix(joined, prefix) {
		return "", fmt.Errorf("file: path %q escapes the config directory %q", path, root)
	}
	// AUD-71 (NENYA-297): the lexical check above does not see SYMLINKS —
	// a link inside the config root can point anywhere on the filesystem.
	// Resolve the real path and re-verify the containment; fail closed on
	// resolution errors (a missing file fails the load downstream anyway).
	resolved, err := filepath.EvalSymlinks(joined)
	if err != nil {
		return "", fmt.Errorf("file: path %q cannot be resolved: %w", path, err)
	}
	// The containment compare is resolved-vs-resolved: EvalSymlinks(joined)
	// resolves the ROOT component too, so comparing against the unresolved
	// root would falsely reject every internal reference when the config
	// root itself sits behind a symlink (review finding on NENYA-297). Best
	// effort: an unresolvable root keeps the lexical form (the lexical check
	// above already passed it).
	if resolvedRoot, rerr := filepath.EvalSymlinks(root); rerr == nil {
		root = CleanAbs(resolvedRoot)
	}
	prefix = containmentPrefix(root)
	// The root-itself check precedes the prefix test: under a "/" config root
	// every path carries the prefix, so a self-reference would otherwise be
	// accepted and only surface as an opaque read-a-directory error.
	if resolved == root {
		return "", fmt.Errorf("file: path %q resolves to the config directory itself", path)
	}
	if !strings.HasPrefix(resolved, prefix) {
		return "", fmt.Errorf("file: path %q resolves to %q which escapes the config directory %q", path, resolved, root)
	}
	return resolved, nil
}

// readSecretFileBounded reads one credential file under a deadline (NENYA-166):
// a hanging source (an open FIFO with no writer, a wedged volume) must never
// wedge boot, reload, or shutdown. On timeout the reading goroutine is not
// killed — a goroutine is consumed until the underlying read returns, then it
// finishes silently into a buffered channel; this is the deliberate
// fire-and-forget exception, and it is bounded by the timeout being short.
func readSecretFileBounded(path string, timeout time.Duration) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	type result struct {
		content []byte
		err     error
	}
	ch := make(chan result, 1)
	go func() {
		content, err := os.ReadFile(path) //nolint:forbidigo // bounded by ctx below
		ch <- result{content: content, err: err}
	}()
	select {
	case <-ctx.Done():
		return "", fmt.Errorf("file read did not return within %s", timeout)
	case r := <-ch:
		if r.err != nil {
			return "", fmt.Errorf("file read: %w", r.err)
		}
		content := strings.TrimSpace(string(r.content))
		if content == "" {
			return "", errors.New("file is empty")
		}
		return content, nil
	}
}

// sortedProviderKeyNames returns the provider_keys entries in stable order so
// resolution failures report deterministically.
func sortedProviderKeyNames(secrets *SecretsConfig) []string {
	names := make([]string, 0, len(secrets.ProviderKeys))
	for name := range secrets.ProviderKeys {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// ---- Embedded {secret:<path>} references in header values (NENYA-372) ----
//
// Unlike the whole-value env:/file: references above, these are PARTIAL-value
// references embedded in a larger header value ("Bearer {secret:...}") and
// they point INTO the secrets document rather than at an external source.
// They are resolved at transport construction (boot, SIGHUP reload, session
// rebuild) from the document LoadSecretsBounded already resolved under its
// bounded-read deadlines — the lookup itself is pure in-memory, so there is
// nothing to wedge. Fail-closed: an unresolvable reference is an error, so
// the server is never connected with a half-credentialled header set.

const (
	// secretRefTemplateOpen opens an embedded secret reference inside a
	// composite header value: "Bearer {secret:provider_keys.zread}".
	secretRefTemplateOpen = "{secret:"
	// secretRefTemplateClose closes an embedded secret reference.
	secretRefTemplateClose = "}"
)

// SecretHeaderRefError names the header and the reference that failed
// resolution (NENYA-372). It never carries a resolved credential: the raw
// reference is what the operator wrote in the config, and it names the fix.
type SecretHeaderRefError struct {
	// Header is the mcp_servers header the reference sits in.
	Header string
	// Ref is the reference text as written (e.g. "{secret:provider_keys.x}").
	Ref string
	// Err is the cause (no secrets document, unknown path, empty value).
	Err error
}

func (e SecretHeaderRefError) Error() string {
	return fmt.Sprintf("header %q reference %q: %v", e.Header, e.Ref, e.Err)
}

// ContainsSecretRef reports whether value embeds at least one "{secret:"
// marker. Every marker counts — including a malformed one ("{secret:}",
// unclosed) — so resolution fails closed on anything reference-shaped;
// validation is the load-time gate that rejects malformed markers outright.
func ContainsSecretRef(value string) bool {
	return strings.Contains(value, secretRefTemplateOpen)
}

// ValidateHeaderSecretRefs checks the reference grammar of one header value
// (NENYA-372). Called at load: a malformed reference is an operator typo and
// fails the load loudly, naming the header and the offending text. Rules:
// every "{secret:" is closed by a "}", its path is non-empty, and a path
// carries no nested braces. Literal text (including braces that are not a
// reference marker, e.g. a JSON snippet) passes untouched.
func ValidateHeaderSecretRefs(header, value string) error {
	for i := 0; i < len(value); {
		open := strings.Index(value[i:], secretRefTemplateOpen)
		if open < 0 {
			return nil
		}
		i += open
		rest := value[i+len(secretRefTemplateOpen):]
		closeIdx := strings.Index(rest, secretRefTemplateClose)
		if closeIdx < 0 {
			return SecretHeaderRefError{Header: header, Ref: value[i:], Err: errors.New("unclosed reference")}
		}
		path := strings.TrimSpace(rest[:closeIdx])
		if path == "" {
			ref := value[i : i+len(secretRefTemplateOpen)+closeIdx+len(secretRefTemplateClose)]
			return SecretHeaderRefError{Header: header, Ref: ref, Err: errors.New("empty secret path")}
		}
		if strings.ContainsAny(path, "{}") {
			ref := value[i : i+len(secretRefTemplateOpen)+closeIdx+len(secretRefTemplateClose)]
			return SecretHeaderRefError{Header: header, Ref: ref, Err: errors.New("nested braces in secret path")}
		}
		i += len(secretRefTemplateOpen) + closeIdx + len(secretRefTemplateClose)
	}
	return nil
}

// ResolveHeaderSecretRefs replaces every embedded {secret:<path>} reference
// in value with the credential it names in the resolved secrets document
// (NENYA-372). header names the mcp_servers header the value sits in — it
// rides every resolution error so the broken header is identifiable in logs,
// /statsz, and the 503 refusal detail. Literal text outside references is
// preserved verbatim, so a value may compose several references with fixed
// text. Fail closed: an unknown path, an empty resolution, or a malformed
// reference is an error — callers skip the server rather than dispatch an
// unauthenticated request.
func ResolveHeaderSecretRefs(header, value string, secrets *SecretsConfig) (string, error) {
	if !ContainsSecretRef(value) {
		return value, nil
	}
	var b strings.Builder
	for i := 0; i < len(value); {
		open := strings.Index(value[i:], secretRefTemplateOpen)
		if open < 0 {
			b.WriteString(value[i:])
			break
		}
		b.WriteString(value[i : i+open])
		i += open
		rest := value[i+len(secretRefTemplateOpen):]
		closeIdx := strings.Index(rest, secretRefTemplateClose)
		if closeIdx < 0 {
			// Malformed (validation rejects it at load; defense in depth
			// here): treat the tail as an unresolvable reference.
			return "", SecretHeaderRefError{Header: header, Ref: value[i:], Err: errors.New("unclosed reference")}
		}
		refEnd := i + len(secretRefTemplateOpen) + closeIdx + len(secretRefTemplateClose)
		credential, err := lookupSecretPath(secrets, strings.TrimSpace(rest[:closeIdx]))
		if err != nil {
			return "", SecretHeaderRefError{Header: header, Ref: value[i:refEnd], Err: err}
		}
		b.WriteString(credential)
		i = refEnd
	}
	return b.String(), nil
}

// lookupSecretPath resolves one dotted secret path against the document.
// The grammar is the closed set the document actually has:
//
//	client_token           → the gateway client token
//	provider_keys.<name>   → a provider credential (name carries no ".")
//	api_keys.<name>.token  → an API key token
//
// Anything else — unknown section, unknown entry, wrong leaf — is an error.
// Fail closed: resolution never returns "" with a nil error.
func lookupSecretPath(secrets *SecretsConfig, path string) (string, error) {
	if secrets == nil {
		return "", errors.New("no secrets document is loaded")
	}
	parts := strings.Split(path, ".")
	switch parts[0] {
	case "client_token":
		if len(parts) != 1 {
			return "", fmt.Errorf("unsupported secret path %q (client_token takes no suffix)", path)
		}
		return nonEmptySecret(secrets.ClientToken, path)
	case "provider_keys":
		if len(parts) != 2 {
			return "", fmt.Errorf("unsupported secret path %q (want provider_keys.<name>)", path)
		}
		v, ok := secrets.ProviderKeys[parts[1]]
		if !ok {
			return "", fmt.Errorf("secret path %q: provider_keys entry not found", path)
		}
		return nonEmptySecret(v, path)
	case "api_keys":
		if len(parts) != 3 || parts[2] != "token" {
			return "", fmt.Errorf("unsupported secret path %q (want api_keys.<name>.token)", path)
		}
		key, ok := secrets.ApiKeys[parts[1]]
		if !ok {
			return "", fmt.Errorf("secret path %q: api_keys entry not found", path)
		}
		return nonEmptySecret(key.Token, path)
	default:
		return "", fmt.Errorf("unsupported secret path %q (want client_token, provider_keys.<name>, or api_keys.<name>.token)", path)
	}
}

// nonEmptySecret applies the empty-resolution rule (NENYA-372): a
// whitespace-only credential is missing, not present — mirroring
// readSecretFileBounded's empty-file rule — and the value is trimmed on the
// way out, matching the env:/file: pipeline's normalization.
func nonEmptySecret(v, path string) (string, error) {
	trimmed := strings.TrimSpace(v)
	if trimmed == "" {
		return "", fmt.Errorf("secret path %q resolves to an empty value", path)
	}
	return trimmed, nil
}

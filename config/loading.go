package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// ErrConfigNotFound marks a load that failed because no config source exists.
// It is non-fatal for diagnostic surfaces such as `nenya describe`
// (CONTRACT.md §4.3), which report it as a config_not_found diagnostic and
// fall back to defaults; callers that require a config treat it as fatal.
// Detect it with errors.Is; use ConfigNotFoundError for the human detail.
var ErrConfigNotFound = errors.New("config not found")

// ConfigNotFoundError is the error Load/LoadFromDir return when no config
// source exists. It matches ErrConfigNotFound under errors.Is and carries the
// human-readable detail (paths tried) in Detail, so callers do not have to
// parse the message.
type ConfigNotFoundError struct {
	Detail string
}

func (e *ConfigNotFoundError) Error() string { return e.Detail }

// Is reports ConfigNotFoundError as ErrConfigNotFound.
func (e *ConfigNotFoundError) Is(target error) bool { return target == ErrConfigNotFound }

// loadedConfigRoot records the directory of the config file config.Load
// accepted (set once at boot/reload). validatePromptPath bounds prompt-file
// paths to it when no explicit CONFIG_DIR override exists — production sets
// NENYA_CONFIG_DIR or --config, and the loaded file's directory is the
// resolved root in every launch mode (NENYA-332: the old CONFIG_DIR-only
// check never engaged in real deployments because nothing sets that env
// var; absolute prompt paths were unbounded when it was unset).
var loadedConfigRoot atomic.Value // string

// recordConfigRoot stores the resolved config root (best-effort singleton;
// a reload refreshes it).
func recordConfigRoot(dir string) {
	loadedConfigRoot.Store(dir)
}

// Load reads and parses a single JSON config file from path. Returns
// the parsed Config with defaults applied, or an error if the file
// cannot be read, contains invalid JSON, or defaults cannot be applied.
func Load(path string) (*Config, error) {
	cfg, _, err := LoadWithDiagnostics(path)
	return cfg, err
}

// LoadWithDiagnostics is Load plus the non-fatal diagnostics gathered while
// decoding (currently unknown-field warnings), for `nenya describe`.
func LoadWithDiagnostics(path string) (*Config, []Diagnostic, error) {
	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil, &ConfigNotFoundError{Detail: fmt.Sprintf("config file %s does not exist", path)}
		}
		return nil, nil, fmt.Errorf("failed to access config path %s: %w", path, err)
	}

	if info.IsDir() {
		return nil, nil, fmt.Errorf("config path %s is a directory, use LoadFromDir() instead", path)
	}

	cfg, diags, err := decodeConfigFileWithDiagnostics(path)
	if err != nil {
		return nil, nil, err
	}
	if err := ApplyDefaults(cfg); err != nil {
		return nil, nil, fmt.Errorf("failed to apply defaults: %w", err)
	}
	recordConfigRoot(filepath.Dir(path))
	return cfg, diags, nil
}

// decodeConfigFileWithDiagnostics reads, comment-strips, and decodes a single
// config file without applying defaults, returning the diagnostics gathered
// while decoding. Callers apply defaults once after merging.
func decodeConfigFileWithDiagnostics(path string) (*Config, []Diagnostic, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to read config file %s: %w", path, err)
	}
	data = StripComments(data)
	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, nil, fmt.Errorf("failed to parse config file %s: %w", path, err)
	}
	var diags []Diagnostic
	diags = append(diags, unknownFieldDiagnostics(data, path)...)
	return &cfg, diags, nil
}

// unknownFieldDiagnostics performs the strict-field audit and returns one
// diagnostic per unknown field (AUD-75 / NENYA-303: the single-decode probe
// stopped at the first hit). Lenient decoding always wins — unknown fields
// never fail load or SIGHUP reload (NENYA-19) — but the warnings surface
// likely typos that lenient parsing would silently drop. Acceptance rules
// mirror encoding/json exactly (see strictUnknownFields).
func unknownFieldDiagnostics(data []byte, path string) []Diagnostic {
	var out []Diagnostic
	for _, name := range strictUnknownFields(data, reflect.TypeFor[Config]()) {
		slog.Warn("config contains unknown field, ignored (possible typo)",
			"field", name, "path", path)
		out = append(out, Diagnostic{
			Level:   "warn",
			Code:    "unknown_field",
			Message: fmt.Sprintf("unknown field %q ignored", name),
			Source:  path,
		})
	}
	return out
}

// UnknownFieldName extracts the unknown field's name from encoding/json's
// "json: unknown field \"x\"" error. It backs the loader's NENYA-19
// unknown-field diagnostic and the `nenya config set` schema warning
// (NENYA-175); ok is false when err is not an unknown-field error.
func UnknownFieldName(err error) (string, bool) {
	const marker = "json: unknown field "
	msg := err.Error()
	idx := strings.Index(msg, marker)
	if idx < 0 {
		return "", false
	}
	rest := msg[idx+len(marker):]
	if name, uerr := strconv.Unquote(rest); uerr == nil {
		return name, true
	}
	return rest, true
}

// LoadFromDir loads configuration from a directory. `config.json`, when
// present, is the base; `config.d/*.json` (excluding `secrets.json`) are then
// merged over it in ascending filename order. With no `config.d/` the result is
// just `config.json`. Returns an error if neither source exists.
//
// This is the conf.d model: a drop-in augments the base instead of replacing
// it. Previously a non-empty `config.d/` caused `config.json` to be ignored
// entirely, which silently discarded the base when a consumer wrote a single
// drop-in.
func LoadFromDir(dir string) (*Config, error) {
	cfg, _, err := LoadFromDirWithDiagnostics(dir)
	return cfg, err
}

// LoadFromDirWithDiagnostics is LoadFromDir plus the non-fatal diagnostics
// gathered while decoding each merged file, for `nenya describe`.
func LoadFromDirWithDiagnostics(dir string) (*Config, []Diagnostic, error) {
	configFilePath := filepath.Join(dir, "config.json")
	configDirPath := filepath.Join(dir, "config.d")

	dropIns, err := configDropInFiles(configDirPath)
	if err != nil {
		return nil, nil, err
	}

	merged := &Config{}
	var diags []Diagnostic
	found := false

	info, statErr := os.Stat(configFilePath)
	if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		// A stat failure (for example EACCES) is not "no config": surface it
		// instead of silently reporting config_not_found.
		return nil, nil, fmt.Errorf("failed to access config %s: %w", configFilePath, statErr)
	}
	if statErr == nil && info.IsDir() {
		diags = append(diags, Diagnostic{
			Level:   "warn",
			Code:    "config_path_is_directory",
			Message: fmt.Sprintf("%s is a directory; ignoring it as a config file (use config.d/ for drop-ins)", configFilePath),
			Source:  configFilePath,
		})
	}
	if statErr == nil && !info.IsDir() {
		base, baseDiags, loadErr := decodeConfigFileWithDiagnostics(configFilePath)
		if loadErr != nil {
			return nil, nil, loadErr
		}
		merged = base
		diags = append(diags, baseDiags...)
		found = true
	}

	for _, filePath := range dropIns {
		partial, partialDiags, loadErr := decodeConfigFileWithDiagnostics(filePath)
		if loadErr != nil {
			return nil, nil, loadErr
		}
		diags = append(diags, partialDiags...)
		mergeConfig(merged, partial)
		found = true
	}

	if !found {
		// Return the diagnostics gathered so far: a directory at config.json or a
		// drop-in issue should not be lost just because no base config exists.
		return nil, diags, &ConfigNotFoundError{Detail: fmt.Sprintf("no config found in %s (tried %s and %s/*.json)", dir, configFilePath, configDirPath)}
	}

	if err := ApplyDefaults(merged); err != nil {
		return nil, nil, fmt.Errorf("failed to apply defaults: %w", err)
	}
	// Directory launch mode (--config-dir / NENYA_CONFIG_DIR): record the
	// resolved root so absolute prompt-path validation bounds against it
	// (NENYA-332 round 2 — file-mode Load records it; this mode did not,
	// leaving the boundary at cwd).
	recordConfigRoot(dir)
	return merged, diags, nil
}

// configDropInFiles returns the sorted `*.json` files in dir, excluding
// `secrets.json`. A missing directory yields an empty slice.
func configDropInFiles(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to read config directory %s: %w", dir, err)
	}

	var files []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if !strings.HasSuffix(name, ".json") || name == "secrets.json" {
			continue
		}
		files = append(files, filepath.Join(dir, name))
	}
	slices.Sort(files)
	return files, nil
}

// mergeConfig applies overlay onto base with the directory-mode merge rules:
// exported struct fields recurse; pointers to structs deep-merge; pointers to
// scalars, non-nil slices (an explicit empty list IS a clear — AUD-46), and
// non-nil maps are applied (maps merge per key;
// struct-valued entries deep-merge per FIELD — NENYA-203); plain scalars apply
// when non-zero. The rules cover every field of Config
// structurally, so a newly added field merges without touching this function.
// The previous hand-written per-section mergers silently dropped any field they
// did not enumerate (for example governance.injection/canary/exfil_guard).
func mergeConfig(base, overlay *Config) {
	mergeValue(reflect.ValueOf(base).Elem(), reflect.ValueOf(overlay).Elem())
}

var timeType = reflect.TypeOf(time.Time{})

// mergeValue merges src into dst in place following the rules documented on
// mergeConfig. Unexported fields are skipped.
func mergeValue(dst, src reflect.Value) {
	switch src.Kind() {
	case reflect.Pointer:
		mergePointer(dst, src)
	case reflect.Struct:
		mergeStruct(dst, src)
	case reflect.Map:
		mergeMapValue(dst, src)
	case reflect.Slice:
		// Nil means the field was ABSENT (JSON decode leaves it nil), so the
		// base value stands. A non-nil slice — including an EMPTY one — is
		// an explicit value: "an explicit list (including an empty one) is
		// the operator's intent" (mergeProviderRouting's stated semantics).
		// Ignoring empty slices made the non_chat_models empty-list opt-out
		// inexpressible from a drop-in (AUD-46 / NENYA-255).
		if !src.IsNil() {
			dst.Set(src)
		}
	case reflect.Bool:
		if src.Bool() {
			dst.SetBool(true)
		}
	default:
		if !src.IsZero() {
			dst.Set(src)
		}
	}
}

// mergePointer keeps whole-pointer semantics for scalars (so an explicit
// false/0 override survives) and deep-merges pointers to structs.
func mergePointer(dst, src reflect.Value) {
	if src.IsNil() {
		return
	}
	if src.Elem().Kind() != reflect.Struct || src.Elem().Type() == timeType {
		dst.Set(src)
		return
	}
	if dst.IsNil() {
		dst.Set(reflect.New(src.Elem().Type()))
	}
	mergeValue(dst.Elem(), src.Elem())
}

// mergeStruct merges each exported field; unexported fields are left as-is.
func mergeStruct(dst, src reflect.Value) {
	if src.Type() == timeType {
		if !src.IsZero() {
			dst.Set(src)
		}
		return
	}
	for i := 0; i < src.NumField(); i++ {
		if src.Type().Field(i).PkgPath != "" {
			continue // unexported
		}
		mergeValue(dst.Field(i), src.Field(i))
	}
}

// mergeMapValue merges maps per key. When the element type is a struct
// (or pointer to struct) — providers, agents, mcp_servers — and the base
// already has that key, the entry is deep-merged FIELD-WISE (NENYA-203):
// a drop-in patching one field of an existing entry must not discard the
// others. Every other element shape (scalars, slices, pointers to
// scalars) is last-file-wins. Inside struct entries the mergeConfig
// value rules apply: zero scalars/nil pointers leave the
// base field; a slice is only skipped when NIL (absent), so an explicit
// empty list IS a clear (AUD-46 / NENYA-255).
// Map values are not addressable, so struct entries are merged into a
// copy and stored back (pointer entries into a fresh pointee — the
// base's pointee is never mutated in place).
func mergeMapValue(dst, src reflect.Value) {
	if src.Len() == 0 {
		return
	}
	if dst.IsNil() {
		dst.Set(reflect.MakeMap(src.Type()))
	}
	elem := src.Type().Elem()
	mergeable := elem.Kind() == reflect.Struct ||
		(elem.Kind() == reflect.Pointer && elem.Elem().Kind() == reflect.Struct)
	iter := src.MapRange()
	for iter.Next() {
		existing := dst.MapIndex(iter.Key())
		if mergeable && existing.IsValid() {
			merged := reflect.New(elem).Elem()
			switch elem.Kind() {
			case reflect.Pointer:
				if !existing.IsNil() {
					// Copy the pointee: never mutate the base's entry
					// in place (copy-on-write symmetry with the struct
					// path).
					merged.Set(reflect.New(elem.Elem()))
					merged.Elem().Set(existing.Elem())
				}
			default:
				merged.Set(existing)
			}
			mergeValue(merged, iter.Value())
			dst.SetMapIndex(iter.Key(), merged)
			continue
		}
		dst.SetMapIndex(iter.Key(), iter.Value())
	}
}

// StripComments removes C-style (// and /* */) comments from JSON data,
// preserving strings that contain comment-like sequences. Returns the
// comment-free byte slice.
func StripComments(data []byte) []byte {
	var result []byte
	i := 0
	inString := false
	for i < len(data) {
		if !inString && i+1 < len(data) && data[i] == '/' {
			if data[i+1] == '/' {
				i = skipLineComment(data, i)
				continue
			}
			if data[i+1] == '*' {
				i = skipBlockComment(data, i)
				continue
			}
		}
		if data[i] == '"' && isUnescapedQuote(data, i) {
			inString = !inString
		}
		result = append(result, data[i])
		i++
	}
	return result
}

func skipLineComment(data []byte, i int) int {
	for i < len(data) && data[i] != '\n' && data[i] != '\r' {
		i++
	}
	return i
}

func skipBlockComment(data []byte, i int) int {
	// i points at the opening '/'; step past the opening '/*' BEFORE
	// scanning so the opening '*' cannot double as the closer — '/*/' is
	// NOT a complete comment (standard JSONC; NENYA-339: the old scan from
	// i made '/*/' a 3-byte comment, diverging from every external JSONC
	// tool and from the config editor's scanner).
	i += 2
	for i < len(data) && (data[i] != '*' || i+1 >= len(data) || data[i+1] != '/') {
		i++
	}
	if i+1 < len(data) {
		i += 2
	}
	return i
}

func isUnescapedQuote(data []byte, i int) bool {
	backslashCount := 0
	for j := i - 1; j >= 0 && data[j] == '\\'; j-- {
		backslashCount++
	}
	return backslashCount%2 == 0
}

// LoadPromptFile loads a prompt from a file, returning directPrompt if
// non-empty, defaultPrompt if filePath is empty, or reading filePath
// with path traversal validation. Returns the prompt string or an error.
func LoadPromptFile(filePath string, directPrompt string, defaultPrompt string) (string, error) {
	if directPrompt != "" {
		return directPrompt, nil
	}
	if filePath == "" {
		return defaultPrompt, nil
	}

	if err := validatePromptPath(filePath); err != nil {
		return "", err
	}

	data, err := os.ReadFile(filePath)
	if err != nil {
		return "", fmt.Errorf("failed to read prompt file %s: %v", filePath, err)
	}
	return string(data), nil
}

func validatePromptPath(filePath string) error {
	cleaned := filepath.Clean(filePath)
	if strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) || cleaned == ".." {
		return fmt.Errorf("prompt file path escapes working directory: %s", filePath)
	}

	// Boundary selection (NENYA-332): RELATIVE paths resolve against the
	// process working directory at read time (os.ReadFile) — their boundary
	// is the cwd. ABSOLUTE paths are bounded by the config root: an
	// explicit CONFIG_DIR override wins (ops escape hatch / tests),
	// otherwise the directory of the LOADED config file (production sets
	// NENYA_CONFIG_DIR or --config; the loaded file's directory is the
	// resolved root in every launch mode), last resort the working
	// directory.
	boundary := "."
	if filepath.IsAbs(cleaned) {
		boundary, _ = loadedConfigRoot.Load().(string)
		if envDir := os.Getenv("CONFIG_DIR"); envDir != "" {
			boundary = envDir
		}
		if boundary == "" {
			boundary = "."
		}
	}

	absConfigDir, err := filepath.Abs(boundary)
	if err != nil {
		return fmt.Errorf("cannot resolve absolute path for config directory: %w", err)
	}
	absPath, err := filepath.Abs(cleaned)
	if err != nil {
		return fmt.Errorf("cannot resolve absolute path for prompt file: %w", err)
	}

	// Containment is decided by checkSymlinkContainment: the RESOLVED pair
	// is authoritative when both sides resolve (a symlinked config root or
	// a symlinked prompt compares at its true location); the lexical
	// compare is the fallback when resolution is not possible.
	return checkSymlinkContainment(absPath, absConfigDir, filePath)
}

// escapesBoundary reports whether path sits outside root.
func escapesBoundary(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return true
	}
	return strings.HasPrefix(rel, ".."+string(filepath.Separator)) || rel == ".."
}

// checkSymlinkContainment decides prompt-path containment. When both the
// candidate and the boundary resolve, the RESOLVED pair is authoritative: a
// path inside a SYMLINKED config root passes (its true location is inside
// the resolved root) while an escape symlink fails — the lexical-only check
// got both of those wrong (NENYA-332 review rounds 2-4). When resolution is
// not possible (missing target), the lexical pair decides and a missing
// target keeps the lexical verdict — the later os.ReadFile fails on it
// anyway. Known limit (documented defense-in-depth; the cross-ref names the
// containment shape — secrets_refs.go documents containment but not a race
// limit): the check races with the later read — a file swapped to an escape
// symlink between check and read bypasses containment; closing that fully
// needs openat/O_NOFOLLOW-style reads. NOTE: this check deliberately fails
// OPEN on EvalSymlinks errors where secrets_refs.go fails CLOSED — every
// EvalSymlinks failure mode (ENOENT/EACCES/ELOOP) also fails the later
// read, and the fallback lexical check still bounds the path.
func checkSymlinkContainment(absPath, absConfigDir, original string) error {
	resolved, resErr := filepath.EvalSymlinks(absPath)
	resolvedRoot, rootErr := filepath.EvalSymlinks(absConfigDir)
	if resErr == nil && rootErr == nil {
		if escapesBoundary(resolvedRoot, resolved) {
			return fmt.Errorf("prompt file path resolves outside config directory: %s", original)
		}
		return nil
	}
	if escapesBoundary(absConfigDir, absPath) {
		return fmt.Errorf("prompt file path escapes config directory: %s", original)
	}
	return nil
}

// DefaultSecretsDir is the default directory secrets are merged from when
// NENYA_SECRETS_DIR is unset (CONTRACT.md §6.1 source 4).
const DefaultSecretsDir = "/run/secrets/nenya"

// SecretsResolution reports where secrets were looked for and which source won
// (CONTRACT.md §6.1). Secrets is nil when none was found or when validation
// failed; ActiveSource is set as soon as a source yields a document;
// FailedSource names the candidate whose read/validation failed, when one did.
type SecretsResolution struct {
	ActiveSource string
	FailedSource string
	Searched     []string
	Secrets      *SecretsConfig
}

// ResolveSecrets locates and validates secrets without failing when none is
// found, so managers can inspect the search order (`nenya describe`). It checks
// in order (CONTRACT.md §6.1):
//  1. $CREDENTIALS_DIRECTORY/secrets
//  2. $CREDENTIALS_DIRECTORY/secrets.d/ (directory)
//  3. $NENYA_SECRETS_DIR (a file or a merged directory) or, when that is unset,
//     the source-4 directory below — one probe, the env var replacing the
//     default
//  4. /run/secrets/nenya (only when NENYA_SECRETS_DIR is unset)
//  5. <configRoot>/secrets.json (single file, directory mode only)
//
// Source 5 is the deployment's conventional secrets file: the shipped systemd
// unit wires it via LoadCredential (which wins as source 1 under the unit), and
// it is `secret set`'s default target. Searching it last lets an interactive
// `nenya -config-dir <root>` resolve the same secrets the unit would load,
// without changing precedence for sources 1-4.
//
// A non-nil error reports a read or validation failure; LoadSecretsBounded
// treats a missing document as fatal.
func ResolveSecrets(configRoot string) (SecretsResolution, error) {
	credDir := os.Getenv("CREDENTIALS_DIRECTORY")
	secretsDir := os.Getenv("NENYA_SECRETS_DIR")
	if secretsDir == "" {
		secretsDir = DefaultSecretsDir
	}
	secretsDir = CleanAbs(secretsDir)

	res := SecretsResolution{}
	if credDir != "" {
		credDir = CleanAbs(credDir)
		res.Searched = append(res.Searched, filepath.Join(credDir, "secrets"), filepath.Join(credDir, "secrets.d"))
	} else {
		res.Searched = append(res.Searched, "<CREDENTIALS_DIRECTORY>/secrets", "<CREDENTIALS_DIRECTORY>/secrets.d")
	}
	res.Searched = append(res.Searched, secretsDir)

	configSecrets := ""
	if configRoot != "" {
		configSecrets = filepath.Join(CleanAbs(configRoot), "secrets.json")
		res.Searched = append(res.Searched, configSecrets)
	}

	if found, err := resolveCredentialDirectory(&res, credDir); err != nil {
		return res, err
	} else if found {
		return res, nil
	}
	if found, err := resolveSecretsPath(&res, secretsDir); err != nil {
		return res, err
	} else if found {
		return res, nil
	}
	if configSecrets != "" {
		if found, err := resolveSecretsFile(&res, configSecrets); err != nil {
			return res, err
		} else if found {
			return res, nil
		}
	}
	return res, nil
}

// CleanAbs returns p as an absolute, cleaned path, or p unchanged when it
// cannot be resolved, so sources recorded in SecretsResolution match the paths
// other surfaces (paths --json, secret set) report.
func CleanAbs(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return p
}

// resolveSecretsFile tries a single-file secrets source (CONTRACT.md §6.1
// source 5). A missing path yields false; a directory at path is not this
// source and is skipped rather than merged. It records the winner.
func resolveSecretsFile(res *SecretsResolution, path string) (bool, error) {
	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		res.FailedSource = path
		return false, fmt.Errorf("failed to stat secrets path %q: %w", path, err)
	}
	if info.IsDir() {
		return false, nil
	}
	secrets, err := loadSecretsSingleFile(path)
	if err != nil {
		res.FailedSource = path
		return false, fmt.Errorf("failed to load secrets file %q: %w", path, err)
	}
	if secrets == nil {
		return false, nil
	}
	return recordSecrets(res, path, secrets)
}

// resolveCredentialDirectory tries the systemd credential sources
// ($CREDENTIALS_DIRECTORY/secrets then $CREDENTIALS_DIRECTORY/secrets.d) and
// records the winner. It reports whether a valid document was found.
func resolveCredentialDirectory(res *SecretsResolution, credDir string) (bool, error) {
	if credDir == "" {
		return false, nil
	}
	secrets, err := tryLoadCredFile(credDir)
	if err != nil {
		res.FailedSource = filepath.Join(credDir, "secrets")
		return false, err
	}
	if secrets != nil {
		return recordSecrets(res, filepath.Join(credDir, "secrets"), secrets)
	}
	secrets, err = loadSecretsFromPath(filepath.Join(credDir, "secrets.d"))
	if err != nil {
		res.FailedSource = filepath.Join(credDir, "secrets.d")
		return false, err
	}
	if secrets == nil {
		return false, nil
	}
	return recordSecrets(res, filepath.Join(credDir, "secrets.d"), secrets)
}

// resolveSecretsPath tries a single secrets path and records the winner.
func resolveSecretsPath(res *SecretsResolution, path string) (bool, error) {
	secrets, err := loadSecretsFromPath(path)
	if err != nil {
		res.FailedSource = path
		return false, err
	}
	if secrets == nil {
		return false, nil
	}
	return recordSecrets(res, path, secrets)
}

// recordSecrets validates secrets and records the source that produced them.
// A validation failure leaves ActiveSource pointing at the document and records
// it in FailedSource, so diagnostics can name the offending file.
func recordSecrets(res *SecretsResolution, source string, secrets *SecretsConfig) (bool, error) {
	res.ActiveSource = source
	validated, vErr := validateSecretsResult(secrets, source)
	if vErr != nil {
		res.FailedSource = source
		return false, vErr
	}
	res.Secrets = validated
	return true, nil
}

// LoadSecretsBounded loads and validates the secrets configuration (see
// ResolveSecrets for the search order; configRoot is the directory-mode config
// root, empty in file mode). Returns an error if no secrets are found or
// validation fails. The timeout bounds env:/file: secret-reference resolution
// (NENYA-166): references are resolved and their RESOLVED values re-validated
// (strength + structure) before the document is returned: a rotated credential that became weak, or a source that fails to
// resolve, fails the load — which on a SIGHUP reload is exactly the
// reject-and-keep-last-known-good behavior.
func LoadSecretsBounded(configRoot string, timeout time.Duration) (*SecretsConfig, error) {
	res, err := ResolveSecrets(configRoot)
	if err != nil {
		return nil, err
	}
	if res.Secrets == nil {
		return nil, errors.New("secrets not found: checked " + strings.Join(res.Searched, ", "))
	}
	if err := ResolveProviderKeyReferences(res.Secrets, configRoot, timeout); err != nil {
		return nil, err
	}
	if err := ResolveSecretValueReferences(res.Secrets, configRoot, timeout); err != nil {
		return nil, err
	}
	if err := ResolveExchangeSubjectReferences(res.Secrets, configRoot, timeout); err != nil {
		return nil, err
	}
	// The resolution pass ran validator first on the RAW document; the
	// resolved values are what actually serve, so they get the same
	// treatment (a reference to a weak/empty credential refuses here).
	return validateSecretsResult(res.Secrets, res.ActiveSource)
}

func validateSecretsResult(secrets *SecretsConfig, source string) (*SecretsConfig, error) {
	// Strength first: weak/empty credentials get the fail-closed message that
	// names the credential, the source, and the remediation. Structural
	// validation (roles, expiry format, non-empty client_token) still runs —
	// NENYA_ALLOW_WEAK_SECRETS waives only the strength pass.
	if err := validateSecretsStrength(secrets, source); err != nil {
		return nil, err
	}
	if err := validateSecrets(secrets); err != nil {
		return nil, err
	}
	// The secret_values gate re-runs POST-resolution (NENYA-350 round-1
	// review): the raw pass exempts env:/file: references from the
	// length check (a short REF name is not a short secret), so the
	// RESOLVED — actually serving — values are length-gated here.
	if errs := validateSecretValues(secrets); len(errs) > 0 {
		return nil, errors.New("secret_values invalid: " + strings.Join(errs, "; "))
	}
	return secrets, nil
}

func validateSecrets(secrets *SecretsConfig) error {
	if secrets.ClientToken == "" {
		return errors.New("client_token is required")
	}
	// Enabled keys must not share a token (NENYA-196): the token is the
	// authentication identity, so a duplicate makes which key name is
	// attributed in metrics/logs (and which per-key limits apply)
	// nondeterministic. The primary client_token is seeded first because
	// authentication checks it before the api_keys map: a colliding entry
	// would be unreachable, and the operator would silently get the
	// admin-class primary key instead of the scoped key they configured.
	seenTokens := map[string]string{secrets.ClientToken: "client_token"}
	// The synthetic primary-token identity is labeled "primary" at runtime, so
	// an enabled key may not claim that name.
	seenNames := map[string]string{"primary": "primary-token identity"}
	names := make([]string, 0, len(secrets.ApiKeys))
	for name := range secrets.ApiKeys {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		key := secrets.ApiKeys[name]
		// Disabled entries are skipped: mergeSecrets never lets them serve
		// traffic, so their shape cannot affect the running gateway
		// (NENYA-192 — the strength pass skips them for the same reason).
		if !key.Enabled {
			continue
		}
		if err := key.Validate(); err != nil {
			return fmt.Errorf("invalid api_key %q: %w", name, err)
		}
		if prev, dup := seenTokens[key.Token]; dup {
			if prev == "client_token" {
				return fmt.Errorf("invalid api_key %q: token collides with client_token", name)
			}
			return fmt.Errorf("api_keys %q and %q share the same token", prev, name)
		}
		seenTokens[key.Token] = name
		// Name is the runtime identity for per-key rate limits, budgets, and
		// metric/log attribution: two entries sharing it would share one RPM
		// window and one daily budget.
		if prev, dup := seenNames[key.Name]; dup {
			if prev == "primary-token identity" {
				return fmt.Errorf("invalid api_key %q: name %q is reserved for the primary-token identity", name, key.Name)
			}
			return fmt.Errorf("api_keys %q and %q share the same name %q", prev, name, key.Name)
		}
		seenNames[key.Name] = name
	}
	return nil
}

func tryLoadCredFile(credDir string) (*SecretsConfig, error) {
	if credDir == "" {
		return nil, nil
	}

	data, err := os.ReadFile(filepath.Join(credDir, "secrets"))
	if err != nil {
		// AUD-69 (NENYA-278): only a MISSING file is a silent skip — a
		// mis-permissioned file (EACCES) or a directory where the file
		// should be (EISDIR) must fail loudly with the real cause, or boot
		// continues keyless looking like "no credentials configured".
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to read %s: %w", filepath.Join(credDir, "secrets"), err)
	}

	var secrets SecretsConfig
	if err := json.Unmarshal(data, &secrets); err != nil {
		return nil, fmt.Errorf("failed to parse secrets: %w", err)
	}
	if secrets.ProviderKeys == nil {
		secrets.ProviderKeys = make(map[string]string)
	}
	if secrets.ApiKeys == nil {
		secrets.ApiKeys = make(map[string]ApiKey)
	}
	return &secrets, nil
}

func loadSecretsFromPath(path string) (*SecretsConfig, error) {
	fi, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to stat secrets path %q: %w", path, err)
	}

	if fi.IsDir() {
		return loadSecretsFromDir(path)
	}
	return loadSecretsSingleFile(path)
}

func loadSecretsFromDir(dir string) (*SecretsConfig, error) {
	if err := checkSecretsPath(dir); err != nil {
		return nil, err
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to read secrets directory: %w", err)
	}

	var result *SecretsConfig
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		// A secrets directory pointed at a config root (the launchd unit sets
		// NENYA_SECRETS_DIR=/etc/nenya) contains config.json, which is JSONC
		// and not a secrets document; skip it rather than fail the load.
		if entry.Name() == "config.json" {
			continue
		}
		secrets, err := loadSecretsSingleFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			return nil, fmt.Errorf("failed to load secret %q: %w", entry.Name(), err)
		}
		result = mergeSecrets(result, secrets)
	}
	return result, nil
}

func loadSecretsSingleFile(path string) (*SecretsConfig, error) {
	if err := checkSecretsPath(path); err != nil {
		return nil, err
	}

	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to read secrets file: %w", err)
	}

	var secrets SecretsConfig
	if err := json.Unmarshal(data, &secrets); err != nil {
		return nil, fmt.Errorf("failed to parse secrets JSON: %w", err)
	}
	return &secrets, nil
}

func mergeSecrets(a, b *SecretsConfig) *SecretsConfig {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}

	if b.ClientToken != "" {
		a.ClientToken = b.ClientToken
	}

	if b.ProviderKeys != nil {
		if a.ProviderKeys == nil {
			a.ProviderKeys = make(map[string]string)
		}
		for k, v := range b.ProviderKeys {
			a.ProviderKeys[k] = v
		}
	}

	if b.ApiKeys != nil {
		if a.ApiKeys == nil {
			a.ApiKeys = make(map[string]ApiKey)
		}
		for k, v := range b.ApiKeys {
			// CONTRACT.md §6.2: api_keys entries are replaced per key, but a
			// later entry overrides an earlier one only when it is enabled:true
			// — so a disabled entry is deliberately skipped rather than
			// replacing (and thereby weakening) an enabled one.
			if v.Enabled {
				a.ApiKeys[k] = v
			}
		}
	}

	return a
}

// checkSecretsPath reports whether path can be resolved to an absolute path. It
// is not an allowlist or traversal check — secrets may legitimately live
// anywhere (a systemd credential dir, /run, a bind mount) — so it only rejects a
// path the OS cannot absolutize.
func checkSecretsPath(path string) error {
	_, err := filepath.Abs(path)
	if err != nil {
		return fmt.Errorf("invalid secrets path: %w", err)
	}
	return nil
}

// ResolveProviders creates the runtime Provider map from Config and
// Secrets. Each ProviderConfig is merged with the matching API key from
// secrets and derives additional fields (BaseURL, etc.).
func ResolveProviders(cfg *Config, secrets *SecretsConfig) map[string]*Provider {
	providers := make(map[string]*Provider, len(cfg.Providers))
	for name, pc := range cfg.Providers {
		apiKey := ""
		if secrets != nil {
			apiKey = secrets.ProviderKeys[name]
		}
		compiledRE, err := CompileAllowedModels(pc.AllowedModels)
		if err != nil {
			slog.Error("failed to compile allowed_models for provider, skipping provider", "provider", name, "err", err)
			continue
		}
		compiledNonChat, err := CompileNonChatModels(pc.NonChatModels)
		if err != nil {
			slog.Error("failed to compile non_chat_models for provider, skipping provider", "provider", name, "err", err)
			continue
		}
		compiledHidden, err := CompileModelsHidden(pc.ModelsHidden)
		if err != nil {
			slog.Error("failed to compile models_hidden for provider, skipping provider", "provider", name, "err", err)
			continue
		}
		providers[name] = &Provider{
			Name:                         name,
			URL:                          pc.URL,
			BaseURL:                      deriveBaseURL(pc.URL),
			FormatURLs:                   pc.FormatURLs,
			APIKey:                       apiKey,
			AuthStyle:                    pc.AuthStyle,
			ApiFormat:                    pc.ApiFormat,
			TimeoutSeconds:               pc.TimeoutSeconds,
			IdleConnTimeoutSeconds:       pc.IdleConnTimeoutSeconds,
			H2PingTimeoutSeconds:         pc.H2PingTimeoutSeconds,
			MaxIdleConnsPerHost:          pc.MaxIdleConnsPerHost,
			ResponseHeaderTimeoutSeconds: pc.ResponseHeaderTimeoutSeconds,
			StreamIdleTimeoutSeconds:     pc.StreamIdleTimeoutSeconds,
			RetryableStatusCodes:         pc.RetryableStatusCodes,
			MaxRetryAttempts:             pc.MaxRetryAttempts,
			RetryablePhrases:             pc.RetryablePhrases,
			RequestScopedErrors:          pc.RequestScopedErrors,
			CABundle:                     pc.CABundle,
			ProxyURL:                     pc.ProxyURL,
			HeaderFilters:                pc.HeaderFilters,
			Thinking:                     pc.Thinking,
			Billing:                      pc.Billing,
			AllowedModels:                pc.AllowedModels,
			CacheAffinity:                pc.CacheAffinity,
			AllowBYOK:                    pc.AllowBYOK != nil && *pc.AllowBYOK,
			IdempotencyHeader:            derefString(pc.IdempotencyHeader),
			allowedRE:                    compiledRE,
			NonChatModels:                pc.NonChatModels,
			ModelsHidden:                 pc.ModelsHidden,
			nonChatRE:                    compiledNonChat,
			hiddenRE:                     compiledHidden,
			PeakWindows:                  pc.PeakWindows,
			PeakRouting:                  pc.PeakRouting,
			PlanGroups:                   pc.PlanGroups,
			HTTPVersion:                  pc.HTTPVersion,
			MaxConcurrentRequests:        pc.MaxConcurrentRequests,
			ModelConcurrency:             pc.ModelConcurrency,
			ModelAliases:                 pc.ModelAliases,
			TokenBudgetDaily:             pc.TokenBudgetDaily,
			StreamBootstrapBufferBytes:   pc.StreamBootstrapBufferBytes,
			ThoughtSignaturePolicy:       derefString(pc.ThoughtSignaturePolicy),
			SessionStickyKeys:            pc.SessionStickyKeys,
		}
	}
	return providers
}

func deriveBaseURL(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	u.Path = ""
	u.RawPath = ""
	return u.String()
}

// BuiltInProviders returns the default provider configurations from the
// ProviderRegistry as ProviderConfig values, ready for merging into the
// user's config via applyBuiltInProviders.
func BuiltInProviders() map[string]ProviderConfig {
	providers := make(map[string]ProviderConfig, len(ProviderRegistry))
	for name, entry := range ProviderRegistry {
		providers[name] = entry.ToProviderConfig()
	}
	return providers
}

// derefString returns the pointed-to string, or "" for nil.
func derefString(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

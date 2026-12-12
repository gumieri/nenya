package auth

import (
	"net/http"
	"testing"

	"github.com/nenya/config"
)

// TestNilKeySafety verifies that auth functions correctly reject nil keys.
// With the concrete *config.ApiKey type, nil pointer detection works correctly
// via direct == nil comparison — no interface indirection footgun.
func TestNilKeySafety(t *testing.T) {
	var key *config.ApiKey

	if AuthorizeAgent(key, "any-agent") {
		t.Error("AuthorizeAgent of nil key should return false")
	}
	if AuthorizeEndpoint(key, "GET", "/v1/models") {
		t.Error("AuthorizeEndpoint of nil key should return false")
	}
}

func TestAuthorizeAgent(t *testing.T) {
	tests := []struct {
		name     string
		key      *config.ApiKey
		agent    string
		expected bool
	}{
		{
			name:     "admin bypass",
			key:      &config.ApiKey{Name: "admin", Roles: []string{"admin"}},
			agent:    "anything",
			expected: true,
		},
		{
			name:     "empty allowed agents allows all",
			key:      &config.ApiKey{Name: "user", Roles: []string{"user"}, AllowedAgents: nil},
			agent:    "general",
			expected: true,
		},
		{
			name:     "allowed agent matches",
			key:      &config.ApiKey{Name: "ci-bot", Roles: []string{"user"}, AllowedAgents: []string{"code-review", "ci-assistant"}},
			agent:    "code-review",
			expected: true,
		},
		{
			name:     "disallowed agent blocked",
			key:      &config.ApiKey{Name: "ci-bot", Roles: []string{"user"}, AllowedAgents: []string{"code-review", "ci-assistant"}},
			agent:    "general",
			expected: false,
		},
		{
			name:     "nil key returns false",
			key:      nil,
			agent:    "anything",
			expected: false,
		},
		{
			name:     "multiple roles with one admin",
			key:      &config.ApiKey{Name: "multi", Roles: []string{"user", "admin"}},
			agent:    "anything",
			expected: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := AuthorizeAgent(tt.key, tt.agent)
			if result != tt.expected {
				t.Errorf("AuthorizeAgent(%v, %q) = %v; want %v", tt.key, tt.agent, result, tt.expected)
			}
		})
	}
}

func TestAuthorizeEndpoint(t *testing.T) {
	tests := []struct {
		name     string
		key      *config.ApiKey
		method   string
		path     string
		expected bool
	}{
		{
			name:     "admin bypass",
			key:      &config.ApiKey{Name: "admin", Roles: []string{"admin"}},
			method:   "POST",
			path:     "/v1/chat/completions",
			expected: true,
		},
		{
			name:     "read-only GET models allowed",
			key:      &config.ApiKey{Name: "monitoring", Roles: []string{"read-only"}},
			method:   "GET",
			path:     "/v1/models",
			expected: true,
		},
		{
			name:     "read-only POST blocked",
			key:      &config.ApiKey{Name: "monitoring", Roles: []string{"read-only"}},
			method:   "POST",
			path:     "/v1/chat/completions",
			expected: false,
		},
		{
			name:     "read-only GET telemetry allowed",
			key:      &config.ApiKey{Name: "monitoring", Roles: []string{"read-only"}},
			method:   "GET",
			path:     "/statsz",
			expected: true,
		},
		{
			name:     "read-only GET proxy passthrough blocked (NENYA-131 path scoping)",
			key:      &config.ApiKey{Name: "monitoring", Roles: []string{"read-only"}},
			method:   "GET",
			path:     "/proxy/openai/v1/models",
			expected: false,
		},
		{
			name:     "read-only GET pprof blocked (NENYA-131 path scoping)",
			key:      &config.ApiKey{Name: "monitoring", Roles: []string{"read-only"}},
			method:   "GET",
			path:     "/debug/pprof/",
			expected: false,
		},
		{
			name:     "read-only GET files blocked (NENYA-131 path scoping)",
			key:      &config.ApiKey{Name: "monitoring", Roles: []string{"read-only"}},
			method:   "GET",
			path:     "/v1/files",
			expected: false,
		},
		{
			name:     "user GET allowed",
			key:      &config.ApiKey{Name: "user", Roles: []string{"user"}},
			method:   "GET",
			path:     "/v1/models",
			expected: true,
		},
		{
			name:     "user POST allowed",
			key:      &config.ApiKey{Name: "user", Roles: []string{"user"}},
			method:   "POST",
			path:     "/v1/chat/completions",
			expected: true,
		},
		{
			name:     "custom allowed_endpoints matches",
			key:      &config.ApiKey{Name: "restricted", Roles: []string{"user"}, AllowedEndpoints: []string{"GET /v1/models", "POST /v1/chat/completions"}},
			method:   "GET",
			path:     "/v1/models",
			expected: true,
		},
		{
			name:     "custom allowed_endpoints blocks",
			key:      &config.ApiKey{Name: "restricted", Roles: []string{"user"}, AllowedEndpoints: []string{"GET /v1/models"}},
			method:   "POST",
			path:     "/v1/chat/completions",
			expected: false,
		},
		{
			name:     "chat entry grants messages route (NENYA-52)",
			key:      &config.ApiKey{Name: "restricted", Roles: []string{"user"}, AllowedEndpoints: []string{"POST /v1/chat/completions"}},
			method:   "POST",
			path:     "/v1/messages",
			expected: true,
		},
		{
			name:     "explicit messages entry grants messages route",
			key:      &config.ApiKey{Name: "restricted", Roles: []string{"user"}, AllowedEndpoints: []string{"POST /v1/messages"}},
			method:   "POST",
			path:     "/v1/messages",
			expected: true,
		},
		{
			name:     "explicit messages entry does not grant chat route",
			key:      &config.ApiKey{Name: "restricted", Roles: []string{"user"}, AllowedEndpoints: []string{"POST /v1/messages"}},
			method:   "POST",
			path:     "/v1/chat/completions",
			expected: false,
		},
		{
			name:     "method-mismatched chat entry does not grant messages route",
			key:      &config.ApiKey{Name: "restricted", Roles: []string{"user"}, AllowedEndpoints: []string{"GET /v1/chat/completions"}},
			method:   "POST",
			path:     "/v1/messages",
			expected: false,
		},
		{
			name:     "key holding both chat entries passes messages route",
			key:      &config.ApiKey{Name: "restricted", Roles: []string{"user"}, AllowedEndpoints: []string{"POST /v1/chat/completions", "POST /v1/messages"}},
			method:   "POST",
			path:     "/v1/messages",
			expected: true,
		},
		{
			name:     "key holding both chat entries passes chat route",
			key:      &config.ApiKey{Name: "restricted", Roles: []string{"user"}, AllowedEndpoints: []string{"POST /v1/chat/completions", "POST /v1/messages"}},
			method:   "POST",
			path:     "/v1/chat/completions",
			expected: true,
		},
		{
			name:     "non-POST entry does not grant messages route",
			key:      &config.ApiKey{Name: "restricted", Roles: []string{"user"}, AllowedEndpoints: []string{"GET /v1/models"}},
			method:   "POST",
			path:     "/v1/messages",
			expected: false,
		},
		{
			name:     "nil key returns false",
			key:      nil,
			method:   "GET",
			path:     "/v1/models",
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := AuthorizeEndpoint(tt.key, tt.method, tt.path)
			if result != tt.expected {
				t.Errorf("AuthorizeEndpoint(%v, %q, %q) = %v; want %v", tt.key, tt.method, tt.path, result, tt.expected)
			}
		})
	}
}

// TestAuthorizeEndpointPathOnlyIdentity pins the endpoint-classification
// contract behind NENYA-161 (GoModel #1038): an endpoint's identity is
// method + PATH only, and the caller must supply the query-free path
// (production passes r.URL.Path, which excludes the query). The query-free
// rows are the invariant; the query-bearing rows document the caller contract —
// the matcher is a literal method+path comparison, so a query-bearing identity
// would silently break every allowlist entry. If the matcher ever gains its own
// query normalization, these caller-contract rows should flip to true (the
// end-to-end assertions in internal/proxy/handler_test.go would then still
// hold). The test also pins the adjacent path-shape rules the invariant
// depends on (exact matching, no trailing-slash normalization, no
// percent-decoding inside the matcher) and the query interaction with the
// canonical chat-route mapping (NENYA-52) and the NENYA-131 read-only scoping.
func TestAuthorizeEndpointPathOnlyIdentity(t *testing.T) {
	restricted := &config.ApiKey{Name: "restricted", Roles: []string{"user"}, AllowedEndpoints: []string{"GET /v1/models"}}
	writer := &config.ApiKey{Name: "writer", Roles: []string{"user"}, AllowedEndpoints: []string{"POST /v1/chat/completions"}}
	monitoring := &config.ApiKey{Name: "monitoring", Roles: []string{"read-only"}}

	tests := []struct {
		name     string
		key      *config.ApiKey
		method   string
		path     string
		expected bool
	}{
		{
			name:     "allowlist entry matches its query-free path",
			key:      restricted,
			method:   "GET",
			path:     "/v1/models",
			expected: true,
		},
		{
			// Caller contract: production passes r.URL.Path, so this shape never
			// reaches the matcher there.
			name:     "caller contract: a query-bearing path is not an endpoint identity",
			key:      restricted,
			method:   "GET",
			path:     "/v1/models?foo=1",
			expected: false,
		},
		{
			name:     "caller contract: a multi-parameter query is not an endpoint identity",
			key:      restricted,
			method:   "GET",
			path:     "/v1/models?a=b&c=d",
			expected: false,
		},
		{
			name:     "caller contract: a query cannot smuggle a non-allowlisted path",
			key:      restricted,
			method:   "GET",
			path:     "/v1/chat/completions?foo=1",
			expected: false,
		},
		{
			// Trailing slashes are distinct paths: matching is exact and
			// therefore fail-closed (a slash-suffixed request is denied).
			name:     "a trailing slash does not match an allowlist entry",
			key:      restricted,
			method:   "GET",
			path:     "/v1/models/",
			expected: false,
		},
		{
			// The matcher does no decoding of its own; the caller supplies the
			// decoded r.URL.Path (which is what makes /v1/%6dodels authorize).
			name:     "the matcher does not decode percent-encoding",
			key:      restricted,
			method:   "GET",
			path:     "/v1/%6dodels",
			expected: false,
		},
		{
			// Same caller-contract shape for %2F: the raw encoded string is not
			// an allowlist identity (in production %2F decodes into a path
			// separator, so the decoded form is a different path; that decoding
			// is pinned end to end in internal/proxy/handler_test.go).
			name:     "caller contract: a raw encoded slash is not an allowlist identity",
			key:      restricted,
			method:   "GET",
			path:     "/v1/models%2Ffoo",
			expected: false,
		},
		{
			// The canonical chat-route mapping (NENYA-52) also switches on the
			// exact path, so it is query-sensitive in the same way.
			name:     "canonical chat entry matches its query-free path",
			key:      writer,
			method:   "POST",
			path:     "/v1/chat/completions",
			expected: true,
		},
		{
			name:     "canonical chat entry grants the query-free messages route",
			key:      writer,
			method:   "POST",
			path:     "/v1/messages",
			expected: true,
		},
		{
			name:     "caller contract: the canonical chat mapping is query-sensitive",
			key:      writer,
			method:   "POST",
			path:     "/v1/chat/completions?foo=1",
			expected: false,
		},
		{
			name:     "caller contract: the messages mapping is query-sensitive",
			key:      writer,
			method:   "POST",
			path:     "/v1/messages?foo=1",
			expected: false,
		},
		{
			// NENYA-131 read-only scoping, re-confirmed for the query shape
			// (the query-free cases live in TestAuthorizeEndpoint).
			name:     "read-only query-bearing path denied (NENYA-131 path scoping)",
			key:      monitoring,
			method:   "GET",
			path:     "/v1/models?foo=1",
			expected: false,
		},
		{
			name:     "read-only trailing slash denied (NENYA-131 path scoping)",
			key:      monitoring,
			method:   "GET",
			path:     "/v1/models/",
			expected: false,
		},
		{
			name:     "read-only proxy passthrough with a query denied (NENYA-131 path scoping)",
			key:      monitoring,
			method:   "GET",
			path:     "/proxy/openai/v1/models?foo=1",
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := AuthorizeEndpoint(tt.key, tt.method, tt.path); got != tt.expected {
				t.Errorf("AuthorizeEndpoint(%q, %q, %q) = %v; want %v", tt.key.Name, tt.method, tt.path, got, tt.expected)
			}
		})
	}
}

func TestHasPermission(t *testing.T) {
	tests := []struct {
		name     string
		role     Role
		perm     Permission
		expected bool
	}{
		{"admin has chat", RoleAdmin, PermissionChat, true},
		{"admin has admin", RoleAdmin, PermissionAdmin, true},
		{"user has chat", RoleUser, PermissionChat, true},
		{"user has models", RoleUser, PermissionModels, true},
		{"user does not have admin", RoleUser, PermissionAdmin, false},
		{"read-only has models", RoleReadOnly, PermissionModels, true},
		{"read-only does not have chat", RoleReadOnly, PermissionChat, false},
		{"unknown role has no permissions", Role("unknown"), PermissionChat, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := HasPermission(tt.role, tt.perm)
			if result != tt.expected {
				t.Errorf("HasPermission(%q, %q) = %v; want %v", tt.role, tt.perm, result, tt.expected)
			}
		})
	}
}

// TestAuthorizeUnknownRoleDenies pins the NENYA-196 fail-closed role check:
// a key carrying an unrecognized role (or no role at all) must not fall
// through to the permissive branches. Load validation rejects such keys, so
// this is the runtime defense-in-depth layer.
func TestAuthorizeUnknownRoleDenies(t *testing.T) {
	unknown := &config.ApiKey{Name: "unknown-role", Roles: []string{"superuser"}, Enabled: true}
	if AuthorizeAgent(unknown, "any-agent") {
		t.Error("unknown role must not authorize an agent")
	}
	if AuthorizeEndpoint(unknown, http.MethodGet, "/v1/models") {
		t.Error("unknown role must not authorize an endpoint")
	}
	if AuthorizeEndpoint(unknown, http.MethodPost, "/v1/chat/completions") {
		t.Error("unknown role must not authorize the chat endpoint")
	}

	roleless := &config.ApiKey{Name: "roleless", Enabled: true}
	if AuthorizeAgent(roleless, "any-agent") || AuthorizeEndpoint(roleless, http.MethodGet, "/v1/models") {
		t.Error("a key with no roles must be denied")
	}

	mixed := &config.ApiKey{Name: "mixed", Roles: []string{"user", "bogus"}, Enabled: true}
	if AuthorizeAgent(mixed, "any-agent") {
		t.Error("a key mixing a known and an unknown role must be denied")
	}

	known := &config.ApiKey{Name: "known", Roles: []string{"user"}, Enabled: true}
	if !AuthorizeAgent(known, "any-agent") {
		t.Error("a recognized role must still authorize")
	}
	if !AuthorizeEndpoint(known, http.MethodPost, "/v1/chat/completions") {
		t.Error("a recognized role must still authorize the chat endpoint")
	}
}

// TestAuthorizeMCPTool pins the NENYA-183 per-key tool grant: the grant caps
// what the agent's MCP configuration exposes, and an ungranted or unscopable
// caller is denied.
func TestAuthorizeMCPTool(t *testing.T) {
	base := func(tools []string) *config.ApiKey {
		return &config.ApiKey{Name: "k", Roles: []string{"user"}, Enabled: true, AllowedTools: tools}
	}

	tests := []struct {
		name  string
		key   *config.ApiKey
		allow bool
	}{
		{"nil key denies", nil, false},
		{"empty grant allows everything", base(nil), true},
		{"exact namespaced entry", base([]string{"memory__search"}), true},
		{"server wildcard", base([]string{"memory__*"}), true},
		{"bare tool name", base([]string{"search"}), true},
		{"different server denies", base([]string{"files__search"}), false},
		{"different tool on same server denies", base([]string{"memory__save"}), false},
		{"wildcard of another server denies", base([]string{"files__*"}), false},
		{"unrecognized role denies", &config.ApiKey{Name: "bad", Roles: []string{"superuser"}, Enabled: true}, false},
		{"roleless key denies", &config.ApiKey{Name: "none", Enabled: true}, false},
		{"admin bypasses the cap", &config.ApiKey{Name: "root", Roles: []string{"admin"}, Enabled: true, AllowedTools: []string{"other__x"}}, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := AuthorizeMCPTool(tc.key, "memory", "search"); got != tc.allow {
				t.Fatalf("AuthorizeMCPTool = %v, want %v", got, tc.allow)
			}
		})
	}
}

// TestMCPGrantTouchesServer pins the conservative reachability test used to
// decide whether a server's credential health matters to a key (NENYA-183).
func TestMCPGrantTouchesServer(t *testing.T) {
	tests := []struct {
		name   string
		key    *config.ApiKey
		server string
		want   bool
	}{
		{"nil key", nil, "memory", false},
		{"empty grant reaches every server", &config.ApiKey{Name: "k", Roles: []string{"user"}, Enabled: true}, "memory", true},
		{"namespaced entry reaches its server", &config.ApiKey{Name: "k", Roles: []string{"user"}, Enabled: true, AllowedTools: []string{"memory__search"}}, "memory", true},
		{"wildcard reaches its server", &config.ApiKey{Name: "k", Roles: []string{"user"}, Enabled: true, AllowedTools: []string{"memory__*"}}, "memory", true},
		{"other server does not", &config.ApiKey{Name: "k", Roles: []string{"user"}, Enabled: true, AllowedTools: []string{"files__*"}}, "memory", false},
		{"bare entry could reach any server", &config.ApiKey{Name: "k", Roles: []string{"user"}, Enabled: true, AllowedTools: []string{"search"}}, "memory", true},
		{"admin reaches every server", &config.ApiKey{Name: "k", Roles: []string{"admin"}, Enabled: true, AllowedTools: []string{"files__*"}}, "memory", true},
		{"unrecognized role", &config.ApiKey{Name: "k", Roles: []string{"superuser"}, Enabled: true}, "memory", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := MCPGrantTouchesServer(tc.key, tc.server); got != tc.want {
				t.Fatalf("MCPGrantTouchesServer = %v, want %v", got, tc.want)
			}
		})
	}
}

// NENYA-195: bring-your-own-key permission. Admin keys hold it implicitly;
// every other key must opt in explicitly, and a nil key never may.
func TestKeyMayBYOK(t *testing.T) {
	cases := []struct {
		name string
		key  *config.ApiKey
		want bool
	}{
		{"nil key", nil, false},
		{"admin", &config.ApiKey{Roles: []string{"admin"}}, true},
		{"user without the permission", &config.ApiKey{Roles: []string{"user"}}, false},
		{"read-only", &config.ApiKey{Roles: []string{"read-only"}}, false},
		{"user opted in", &config.ApiKey{Roles: []string{"user"}, Permissions: map[string]any{"byok": true}}, true},
		{"user opted out explicitly", &config.ApiKey{Roles: []string{"user"}, Permissions: map[string]any{"byok": false}}, false},
		{"non-boolean permission fails closed", &config.ApiKey{Roles: []string{"user"}, Permissions: map[string]any{"byok": "yes"}}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := KeyMayBYOK(tc.key); got != tc.want {
				t.Fatalf("KeyMayBYOK = %v, want %v", got, tc.want)
			}
		})
	}
}

// The permission is not granted by any non-admin role by default.
func TestPermissionBYOKNotGrantedByDefaultRoles(t *testing.T) {
	for _, role := range []Role{RoleUser, RoleReadOnly} {
		if HasPermission(role, PermissionBYOK) {
			t.Fatalf("role %s must not hold PermissionBYOK by default", role)
		}
	}
	if !HasPermission(RoleAdmin, PermissionBYOK) {
		t.Fatal("admin must hold PermissionBYOK")
	}
}

// TestAdminSurfacePermissionSweep pins the FULL method×path×role matrix
// over every registered gateway surface (issue 72939dae, part 2): any
// future surface added without RBAC wiring fails this fixture. Expectations
// encode the documented §16 policy (read-only = GET /v1/models, /healthz,
// /statsz, /metrics only; admin unrestricted; user = every non-admin
// surface; /proxy/* and /debug/pprof require user or admin). Combined-role
// keys are pinned at their CURRENT most-restrictive semantics: a read-only
// role in the list denies every non-GET and every unlisted GET, even
// alongside user (AuthorizeEndpoint returns on the first read-only
// violation). GREEN-by-design coverage fixture — disclosed: the RED here
// would be any code/doc divergence the sweep surfaces.
func TestAdminSurfacePermissionSweep(t *testing.T) {
	key := func(name string, roles ...string) *config.ApiKey {
		return &config.ApiKey{Name: "sweep-" + name, Token: "sweep-token-0123456789", Roles: roles, Enabled: true}
	}
	type surface struct {
		method, path          string
		admin, user, readOnly bool
	}
	surfaces := []surface{
		{"POST", "/v1/chat/completions", true, true, false},
		{"POST", "/v1/messages", true, true, false},
		{"POST", "/v1/embeddings", true, true, false},
		{"POST", "/v1/responses", true, true, false},
		{"POST", "/v1/images/generations", true, true, false},
		{"POST", "/v1/audio/transcriptions", true, true, false},
		{"POST", "/v1/audio/speech", true, true, false},
		{"POST", "/v1/moderations", true, true, false},
		{"POST", "/v1/rerank", true, true, false},
		{"POST", "/v1/a2a", true, true, false},
		{"POST", "/v1/files", true, true, false},
		{"GET", "/v1/files", true, true, false},
		{"GET", "/v1/files/file-1", true, true, false},
		{"DELETE", "/v1/files/file-1", true, true, false},
		{"POST", "/v1/batches", true, true, false},
		{"GET", "/v1/batches", true, true, false},
		{"GET", "/v1/batches/batch-1", true, true, false},
		{"GET", "/proxy/upstream/anything", true, true, false},
		{"POST", "/proxy/upstream/anything", true, true, false},
		{"GET", "/healthz", true, true, true},
		{"GET", "/statsz", true, true, true},
		{"GET", "/metrics", true, true, true},
		{"GET", "/v1/models", true, true, true},
		{"GET", "/debug/pprof/", true, true, false},
		{"GET", "/debug/pprof/profile", true, true, false},
		// RBAC-axis pins (74b28dbf round-2) — the sweep exercises
		// AuthorizeEndpoint only. The role-default grant covers
		// /v1/responses/{id} sub-paths for user; the EXACT-match denial
		// lives on the allowed_endpoints axis, pinned against a real
		// parent entry in TestAuthorizeEndpointAllowedEndpointsOverride.
		// /v1/systemone is user-accessible end to end. /v1/pipeline/
		// preview is user-true on THIS axis but admin-only at the handler
		// (preview.go isAdminKey -> 403 admin_required) — the AGENTS.md
		// user list deliberately omits it.
		{"GET", "/v1/responses/resp_123", true, true, false},
		{"POST", "/v1/systemone", true, true, false},
		{"POST", "/v1/pipeline/preview", true, true, false},
	}
	roles := []struct {
		name string
		key  *config.ApiKey
		want func(surface) bool
	}{
		{"admin", key("admin", "admin"), func(s surface) bool { return s.admin }},
		{"user", key("user", "user"), func(s surface) bool { return s.user }},
		{"read-only", key("ro", "read-only"), func(s surface) bool { return s.readOnly }},
		{"nil-key", nil, func(surface) bool { return false }},
		{"no-roles", key("noroles"), func(surface) bool { return false }},
		{"read-only+user", key("combo", "read-only", "user"), func(s surface) bool { return s.readOnly }},
	}
	for _, r := range roles {
		for _, s := range surfaces {
			got := AuthorizeEndpoint(r.key, s.method, s.path)
			want := r.want(s)
			if got != want {
				t.Errorf("%s: %s %s: got %v want %v", r.name, s.method, s.path, got, want)
			}
		}
	}
}

// TestAuthorizeEndpointAllowedEndpointsOverride pins the allowlist axis
// (round 1 NIT-2): a non-admin key with allowed_endpoints set is judged by
// the allowlist ALONE (AuthorizeEndpoint short-circuits the role matrix
// when the list is non-empty), while an admin role precedes the allowlist
// and stays unrestricted. GREEN-by-design coverage — disclosed: the RED
// would be a semantics change, which this pin makes a conscious decision.
func TestAuthorizeEndpointAllowedEndpointsOverride(t *testing.T) {
	restricted := &config.ApiKey{Name: "restricted", Token: "allowlist-pin-token-0123456789", Roles: []string{"user"}, Enabled: true,
		AllowedEndpoints: []string{"GET /v1/models", "GET /v1/responses"}}
	if !AuthorizeEndpoint(restricted, "GET", "/v1/models") {
		t.Error("allowlisted endpoint must be allowed for a non-admin key")
	}
	if AuthorizeEndpoint(restricted, "POST", "/v1/chat/completions") {
		t.Error("non-allowlisted endpoint must be denied even for a role that would allow it")
	}
	if !AuthorizeEndpoint(restricted, "GET", "/v1/responses") {
		t.Error("the allowlisted parent path itself must stay allowed")
	}
	if AuthorizeEndpoint(restricted, "GET", "/v1/responses/resp_123") {
		t.Error("EXACT-match boundary (74b28dbf): a /v1/responses/{id} sub-path must not be covered by its parent-path allowlist entry (GET /v1/responses)")
	}
	if AuthorizeEndpoint(restricted, "GET", "/healthz") {
		t.Error("a non-allowlisted read-only surface must be denied under an allowlist")
	}
	admin := &config.ApiKey{Name: "admin", Token: "allowlist-pin-token-0123456789", Roles: []string{"admin"}, Enabled: true,
		AllowedEndpoints: []string{"GET /v1/models", "GET /v1/responses"}}
	if !AuthorizeEndpoint(admin, "POST", "/v1/chat/completions") {
		t.Error("admin precedes the allowlist and stays unrestricted")
	}
}

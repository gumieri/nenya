// Package oauth implements the upstream OAuth client for mcp_servers
// (work item b5288a01, part 1 of 2): authorization-server discovery
// (RFC 8414 metadata), PKCE (RFC 7636), dynamic client registration
// (RFC 7591), and the sealed token store. Part 2 wires the
// authorization flow onto the MCP transports.
//
// Standard library only (the repository's zero-dependency policy):
// discovery/registration are plain HTTP + encoding/json; PKCE is
// crypto/rand + crypto/sha256; the token store is crypto/aes GCM.
//
// Security posture:
//   - tokens are sealed at rest (AES-256-GCM under an operator-supplied
//     key reference) — the store file never carries plaintext tokens;
//   - every store read authenticates the ciphertext (GCM) — a tampered
//     or wrong-key file fails closed;
//   - no token material is logged; errors name the server, never the
//     secret.
//
// PART-2 TRACKING (the b5288a01 framing is historical: the flow + wiring
// shipped in 2a, 7915dcf5): the config references (oauth.seal_key,
// oauth.client_secret) do NOT resolve in part 1 — they are
// load-time-validated as env:/file: references only. Part 2a added the
// exported bounded resolver (NENYA-166 LoadSecretsBounded semantics —
// ResolveSecretRef / ResolveSealKey, re-resolved on every session
// construction, so a reload picks up resolved values and a vanished key
// fails the server closed; a seal-key ROTATION on an already-open store
// path is refused until restart — the interning identity is the path), the split contract (EnsureAuthorized
// non-interactive fast path / Authorize interactive grant), the
// process-wide grant single-flight (ErrGrantPending — one consent per
// server URL across generations), and store interning by path (one
// SealedTokenStore instance per token_store_path, unique per-write temp
// files). Part 2b (409, the credential lifecycle) adds the explicit
// ServeContinuityIssues-style reload-REJECTION guard alongside the
// credential state it guards.
package oauth

// ServerMetadata is the subset of RFC 8414 §2 authorization-server
// metadata the upstream MCP client consumes.
type ServerMetadata struct {
	Issuer                string   `json:"issuer"`
	AuthorizationEndpoint string   `json:"authorization_endpoint"`
	TokenEndpoint         string   `json:"token_endpoint"`
	RegistrationEndpoint  string   `json:"registration_endpoint,omitempty"`
	ScopesSupported       []string `json:"scopes_supported,omitempty"`
	GrantTypesSupported   []string `json:"grant_types_supported,omitempty"`
}

// RegistrationRequest is the RFC 7591 §2 client registration payload the
// gateway sends to the authorization server's registration endpoint.
type RegistrationRequest struct {
	ClientName              string   `json:"client_name"`
	RedirectURIs            []string `json:"redirect_uris"`
	GrantTypes              []string `json:"grant_types"`
	ResponseTypes           []string `json:"response_types"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method,omitempty"`
}

// RegistrationResponse is the RFC 7591 §3.2 response subset: a client
// identifier is mandatory; the secret is optional (public clients). The
// negotiated token_endpoint_auth_method is honored at the exchange
// (review round 1, finding 8): "none" strips the issued secret.
type RegistrationResponse struct {
	ClientID                string `json:"client_id"`
	ClientSecret            string `json:"client_secret,omitempty"`
	ClientIDIssuedAt        int64  `json:"client_id_issued_at,omitempty"`
	ClientSecretExpiresAt   int64  `json:"client_secret_expires_at,omitempty"`
	TokenEndpointAuthMethod string `json:"token_endpoint_auth_method,omitempty"`
}

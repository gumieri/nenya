package oauth

import (
	"encoding/json"
	"fmt"
	"net/url"
)

// DefaultGrantTypes / DefaultResponseTypes are the registration values
// for the authorization-code flow the MCP client uses.
var (
	DefaultGrantTypes    = []string{"authorization_code"}
	DefaultResponseTypes = []string{"code"}
	// DefaultAuthMethod: public clients authenticate by client_id alone
	// (RFC 7591 §2 "none"); PKCE carries the proof.
	DefaultAuthMethod = "none"
)

// Marshal encodes the registration request for POST to the
// registration endpoint. RedirectURIs must be absolute URLs — the
// authorization server rejects relative ones, and the gateway would
// fail later at redirect time.
func (r RegistrationRequest) Marshal() ([]byte, error) {
	for _, uri := range r.RedirectURIs {
		u, err := url.Parse(uri)
		// IsAbs alone accepts scheme-shaped junk ("127.0.0.1:0/x" parses
		// with Scheme="127.0.0.1") and non-web schemes ("data:", "javascript:").
		if err != nil || !u.IsAbs() || (u.Scheme != "http" && u.Scheme != "https") {
			return nil, fmt.Errorf("redirect URI must be an absolute http(s) URL (loopback http per RFC 8252), got %q", uri)
		}
	}
	if r.ClientName == "" {
		return nil, fmt.Errorf("registration requires a client_name")
	}
	if len(r.RedirectURIs) == 0 {
		return nil, fmt.Errorf("registration requires at least one redirect_uri")
	}
	return json.Marshal(r)
}

// ParseRegistrationResponse decodes RFC 7591 §3.2 registration response.
// A JSON error object ({"error": ...}) or a missing client_id fails.
func ParseRegistrationResponse(body []byte) (*RegistrationResponse, error) {
	var probe struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(body, &probe); err == nil && probe.Error != "" {
		msg := probe.Error
		if len(msg) > 200 {
			// Cut on a rune boundary: a byte cut can split a multibyte
			// rune into invalid UTF-8 in the error text.
			cut := msg[:200]
			for len(cut) > 0 && cut[len(cut)-1]&0xC0 == 0x80 {
				cut = cut[:len(cut)-1]
			}
			msg = cut + "…"
		}
		return nil, fmt.Errorf("registration rejected: %s", msg)
	}
	var r RegistrationResponse
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, fmt.Errorf("decoding registration response: %w", err)
	}
	if r.ClientID == "" {
		return nil, fmt.Errorf("registration response missing client_id")
	}
	return &r, nil
}

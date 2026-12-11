package oauth

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"
)

// storeMagic prefixes every store file so a wrong-file mistake fails at
// the format check instead of as an opaque GCM error.
var storeMagic = []byte("NENYA-MCP-OAUTH1")

// ErrNoTokens is returned by Load when the server has no stored tokens
// yet (the sentinel callers branch on; any other Load error is fatal).
var ErrNoTokens = errors.New("no stored tokens for server")

// minSealKeyLen is the AES-256 key length: the operator-supplied seal
// key reference must resolve to at least 32 bytes.
const minSealKeyLen = 32

// StoredTokens is one MCP server's OAuth token set. RefreshToken and
// ExpiresAt are optional (a server may hand out long-lived tokens
// without a refresh grant).
type StoredTokens struct {
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token,omitempty"`
	ClientID     string    `json:"client_id,omitempty"`
	ExpiresAt    time.Time `json:"expires_at,omitempty"`
}

// SealedTokenStore persists per-server OAuth tokens in ONE file sealed
// at rest: AES-256-GCM under the operator-supplied key (a resolved
// secret reference — never an inline value). The file carries no
// plaintext token material; every read authenticates the ciphertext, so
// a tampered or wrong-key file fails closed. Writes are atomic
// (temp file + rename) at mode 0600.
type SealedTokenStore struct {
	path string
	key  []byte
	aead cipher.AEAD
}

// OpenSealedTokenStore opens (or creates on first Save) the store at
// path under key. The key must resolve to at least 32 bytes.
func OpenSealedTokenStore(path string, key []byte) (*SealedTokenStore, error) {
	if path == "" {
		return nil, fmt.Errorf("token store requires a path")
	}
	if len(key) < minSealKeyLen {
		return nil, fmt.Errorf("token store seal key must be at least %d bytes, got %d", minSealKeyLen, len(key))
	}
	block, err := aes.NewCipher(key[:32])
	if err != nil {
		return nil, fmt.Errorf("token store cipher: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("token store GCM: %w", err)
	}
	return &SealedTokenStore{path: path, key: key, aead: aead}, nil
}

// storePayload is the sealed plaintext: every server's tokens in one
// document (one file, one key, one atomic write per mutation).
type storePayload map[string]StoredTokens

func (s *SealedTokenStore) loadRaw() (storePayload, error) {
	raw, err := os.ReadFile(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			return storePayload{}, nil
		}
		return nil, fmt.Errorf("reading token store: %w", err)
	}
	if len(raw) < len(storeMagic)+s.aead.NonceSize() {
		return nil, fmt.Errorf("token store file too short")
	}
	if string(raw[:len(storeMagic)]) != string(storeMagic) {
		return nil, fmt.Errorf("token store file has a foreign format")
	}
	nonce := raw[len(storeMagic) : len(storeMagic)+s.aead.NonceSize()]
	plaintext, err := s.aead.Open(nil, nonce, raw[len(storeMagic)+s.aead.NonceSize():], storeMagic)
	if err != nil {
		return nil, fmt.Errorf("token store failed authentication (wrong key or tampered file)")
	}
	var payload storePayload
	if err := json.Unmarshal(plaintext, &payload); err != nil {
		return nil, fmt.Errorf("decoding token store payload: %w", err)
	}
	return payload, nil
}

func (s *SealedTokenStore) saveRaw(payload storePayload) error {
	plaintext, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("encoding token store payload: %w", err)
	}
	nonce := make([]byte, s.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return fmt.Errorf("token store nonce: %w", err)
	}
	sealed := s.aead.Seal(nil, nonce, plaintext, storeMagic)
	out := append(append(append([]byte{}, storeMagic...), nonce...), sealed...)
	// Atomic replace: a crashed write leaves the previous store intact.
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, out, 0o600); err != nil {
		return fmt.Errorf("writing token store: %w", err)
	}
	if err := os.Rename(tmp, s.path); err != nil {
		return fmt.Errorf("replacing token store: %w", err)
	}
	return nil
}

// Save stores (or replaces) one server's tokens.
func (s *SealedTokenStore) Save(server string, t StoredTokens) error {
	if server == "" {
		return fmt.Errorf("token store requires a server key")
	}
	payload, err := s.loadRaw()
	if err != nil {
		return err
	}
	payload[server] = t
	return s.saveRaw(payload)
}

// Load returns one server's stored tokens, or ErrNoTokens when the
// server has none yet.
func (s *SealedTokenStore) Load(server string) (StoredTokens, error) {
	if server == "" {
		return StoredTokens{}, fmt.Errorf("token store requires a server key")
	}
	payload, err := s.loadRaw()
	if err != nil {
		return StoredTokens{}, err
	}
	t, ok := payload[server]
	if !ok {
		return StoredTokens{}, ErrNoTokens
	}
	return t, nil
}

// Clear removes one server's tokens (an idempotent no-op when absent).
func (s *SealedTokenStore) Clear(server string) error {
	payload, err := s.loadRaw()
	if err != nil {
		return err
	}
	if _, ok := payload[server]; !ok {
		return nil
	}
	delete(payload, server)
	return s.saveRaw(payload)
}

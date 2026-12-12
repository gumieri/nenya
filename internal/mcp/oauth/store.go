package oauth

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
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
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token,omitempty"`
	ClientID     string `json:"client_id,omitempty"`
	// ExpiresAt serializes unconditionally (omitempty is a no-op on a
	// struct); the zero time means the server handed out no expiry.
	ExpiresAt time.Time `json:"expires_at"`
}

// SealedTokenStore persists per-server OAuth tokens in ONE file sealed
// at rest: AES-256-GCM under the operator-supplied key (a resolved
// secret reference — never an inline value). The file carries no
// plaintext token material; every read authenticates the ciphertext, so
// a tampered or wrong-key file fails closed. Writes are atomic
// (temp file + rename) at mode 0600.
type SealedTokenStore struct {
	path string
	aead cipher.AEAD

	// key retains the derived AES key for the interning identity check
	// (review round 2, finding 1): a same-path reopen under a DIFFERENT
	// key is refused rather than silently reading with the first key.
	key []byte

	// mu serializes the whole-file read-modify-write cycles: Save/
	// Load/Clear each rewrite the store, and part 2's refresh loops run
	// concurrently per server — without the lock, concurrent Saves lose
	// updates (the whole-file model amplifies one server's lost write
	// across every server).
	mu sync.Mutex
}

// storeMu / storeByPath intern instances by path (review round 2,
// finding 1): the gateway constructs one store per armed server per boot
// AND per reload, and the deliberate all-servers-in-one-file design
// points several servers at ONE path — without interning, two instances
// over the same file raced their whole-file read-merge-write cycles and,
// through the old fixed temp filename, their Remove/Write/Rename.
var (
	storeMu     sync.Mutex
	storeByPath = map[string]*SealedTokenStore{}
)

// OpenSealedTokenStore opens (or creates on first Save) the store at
// path under key. The key must resolve to at least 32 bytes. Instances
// are INTERNED by path: the same path+key returns the one shared
// instance, so its mutex also serializes the write cycle across gateway
// generations and armed servers sharing the file; the same path under a
// DIFFERENT key is refused outright (a misconfiguration that would
// otherwise fail every later read on one of the two keys).
func OpenSealedTokenStore(path string, key []byte) (*SealedTokenStore, error) {
	// The floor guards the interning identity check below, not just the
	// constructor (review round 3, finding 1): key[:32] on the HIT path
	// panicked for a short key where the miss path refused — one exported
	// contract, enforced once, up front.
	if len(key) < minSealKeyLen {
		return nil, fmt.Errorf("seal key must be at least %d bytes", minSealKeyLen)
	}
	storeMu.Lock()
	defer storeMu.Unlock()
	if s, ok := storeByPath[path]; ok {
		if string(s.key) != string(key[:32]) {
			return nil, fmt.Errorf("token store %s is already open under a different seal key", path)
		}
		return s, nil
	}
	s, err := openSealedTokenStore(path, key)
	if err != nil {
		return nil, err
	}
	storeByPath[path] = s
	return s, nil
}

// openSealedTokenStore is the bare constructor; OpenSealedTokenStore
// interns around it.
func openSealedTokenStore(path string, key []byte) (*SealedTokenStore, error) {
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
	return &SealedTokenStore{path: path, aead: aead, key: key[:32]}, nil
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
	if _, nerr := rand.Read(nonce); nerr != nil {
		return fmt.Errorf("token store nonce: %w", nerr)
	}
	sealed := s.aead.Seal(nil, nonce, plaintext, storeMagic)
	out := append(append(append([]byte{}, storeMagic...), nonce...), sealed...)
	// Atomic replace (no fsync — a power cut can leave the new file
	// short; tokens are recoverable by re-authorization, and a crashed
	// write still leaves the PREVIOUS store intact on disk). The temp
	// file is UNIQUE per write (review round 2, finding 1): a fixed name
	// let two writers' Remove/Write/Rename interleave into an ENOENT
	// rename or a torn ciphertext renamed into place — CreateTemp keeps
	// each writer's rename atomic and per-writer (created 0600).
	tmp, err := os.CreateTemp(filepath.Dir(s.path), filepath.Base(s.path)+".*.tmp")
	if err != nil {
		return fmt.Errorf("creating token store temp file: %w", err)
	}
	tmpName := tmp.Name()
	_, werr := tmp.Write(out)
	cerr := tmp.Close()
	if werr != nil || cerr != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("writing token store: %w", errors.Join(werr, cerr))
	}
	if err := os.Rename(tmpName, s.path); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("replacing token store: %w", err)
	}
	return nil
}

// Save stores (or replaces) one server's tokens.
func (s *SealedTokenStore) Save(server string, t StoredTokens) error {
	if server == "" {
		return fmt.Errorf("token store requires a server key")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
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
	s.mu.Lock()
	defer s.mu.Unlock()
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
	s.mu.Lock()
	defer s.mu.Unlock()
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

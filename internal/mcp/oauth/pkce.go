package oauth

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
)

// pkceCharset is RFC 7636 §4.1's unreserved set: the code verifier may
// only carry [A-Za-z0-9-._~].
const pkceCharset = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-._~"

// pkceVerifierLen is within RFC 7636's 43..128 character bound; 64 bytes
// of entropy is the common practice (e.g. the RFC's own example).
const pkceVerifierLen = 64

// pkceRejectAbove is the rejection threshold that keeps the draw
// unbiased: bytes at/above it are discarded because 256 % 66 != 0.
const pkceRejectAbove = 256 - 256%len(pkceCharset)

// NewCodeVerifier returns a fresh PKCE code verifier: pkceVerifierLen
// characters drawn uniformly from the RFC 7636 unreserved set. Rejection
// sampling keeps the draw unbiased (256 % 66 != 0, so raw modulo would
// skew the leading characters of the set).
func NewCodeVerifier() (string, error) {
	buf := make([]byte, pkceVerifierLen*2)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	n := len(pkceCharset)
	out := make([]byte, pkceVerifierLen)
	for i := 0; i < pkceVerifierLen; {
		if len(buf) == 0 {
			buf = make([]byte, pkceVerifierLen*2)
			if _, err := rand.Read(buf); err != nil {
				return "", err
			}
		}
		b := buf[len(buf)-1]
		buf = buf[:len(buf)-1]
		if int(b) >= pkceRejectAbove {
			continue // reject: would bias the uniform draw
		}
		out[i] = pkceCharset[int(b)%n]
		i++
	}
	return string(out), nil
}

// ChallengeS256 derives the RFC 7636 §4.2 "S256" code challenge:
// BASE64URL-ENCODE(SHA256(ASCII(code_verifier))), padding stripped.
func ChallengeS256(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

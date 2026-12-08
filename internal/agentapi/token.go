package agentapi

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base32"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

const joinTokenPrefix = "fcs1"

// JoinToken lets one or more servers join. Its secret is only ever held by
// the operator and the agent: the controller keeps its hash.
type JoinToken struct {
	ID     string
	Secret string
	// CA is the controller's CA certificate (DER), which the agent trusts to
	// reach the controller, or nil when the controller serves a certificate
	// from a CA the agent trusts already.
	CA []byte
}

var idEncoding = base32.StdEncoding.WithPadding(base32.NoPadding)

// NewJoinToken makes a token with a random ID and secret.
func NewJoinToken(caDER []byte) JoinToken {
	id := make([]byte, 5)
	secret := make([]byte, 32)
	rand.Read(id)
	rand.Read(secret)
	return JoinToken{
		ID:     strings.ToLower(idEncoding.EncodeToString(id)),
		Secret: base64.RawURLEncoding.EncodeToString(secret),
		CA:     caDER,
	}
}

// String is the token as the operator copies it: fcs1.<id>.<secret>.<CA>.
func (t JoinToken) String() string {
	return strings.Join([]string{joinTokenPrefix, t.ID, t.Secret, base64.RawURLEncoding.EncodeToString(t.CA)}, ".")
}

// SecretHash is what the controller keeps.
func (t JoinToken) SecretHash() []byte {
	sum := sha256.Sum256([]byte(t.Secret))
	return sum[:]
}

// ParseJoinToken parses a token, and its CA certificate if it has one.
func ParseJoinToken(s string) (JoinToken, error) {
	parts := strings.Split(strings.TrimSpace(s), ".")
	if len(parts) != 4 || parts[0] != joinTokenPrefix || parts[1] == "" || len(parts[2]) != 43 {
		return JoinToken{}, errors.New("not a join token: expected fcs1.<id>.<secret>.<CA>")
	}
	t := JoinToken{ID: parts[1], Secret: parts[2]}
	if _, err := base64.RawURLEncoding.DecodeString(t.Secret); err != nil {
		return JoinToken{}, errors.New("not a join token: its secret isn't base64url")
	}
	if parts[3] != "" {
		der, err := base64.RawURLEncoding.DecodeString(parts[3])
		if err != nil {
			return JoinToken{}, fmt.Errorf("the join token's CA isn't base64url: %w", err)
		}
		cert, err := x509.ParseCertificate(der)
		if err != nil {
			return JoinToken{}, fmt.Errorf("the join token's CA isn't a certificate: %w", err)
		}
		if !cert.IsCA {
			return JoinToken{}, errors.New("the join token's CA certificate isn't a CA")
		}
		t.CA = der
	}
	return t, nil
}

// NewServerToken makes a server's bearer token: 32 random bytes. The agent
// keeps it; the controller only ever sees HashServerToken of it.
func NewServerToken() string {
	b := make([]byte, 32)
	rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// HashServerToken is the SHA-256 of a server token, in hex.
func HashServerToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

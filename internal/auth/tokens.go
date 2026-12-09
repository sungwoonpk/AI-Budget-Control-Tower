package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"strings"

	"github.com/sungwoonpk/ai-budget-control-tower/internal/db"
)

// ErrBadToken is returned for any token that is malformed, unknown, expired, used or revoked. One error for all of
// them, so a caller cannot learn which.
var ErrBadToken = errors.New("auth: invalid or expired token")

// newSecret returns 32 random bytes as URL-safe text.
func newSecret() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// hashSecret is what the database stores. The secret is random and long, so a plain hash is enough.
func hashSecret(secret string) []byte {
	sum := sha256.Sum256([]byte(secret))
	return sum[:]
}

// formatToken joins the organization id and the secret: the holder carries both, the database stores only the hash.
func formatToken(orgID, secret string) string { return orgID + "." + secret }

// parseToken splits a token into organization id and secret.
func parseToken(token string) (orgID, secret string, err error) {
	orgID, secret, ok := strings.Cut(token, ".")
	if !ok || !db.IsUUID(orgID) || len(secret) < 40 || len(secret) > 64 {
		return "", "", ErrBadToken
	}
	return orgID, secret, nil
}

// equal compares two secrets without leaking where they differ.
func equal(a, b string) bool { return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }

// ParseToken checks that a token has the right shape. It does not check the database.
func ParseToken(token string) (orgID string, err error) {
	orgID, _, err = parseToken(token)
	return orgID, err
}

// Equal compares two secrets without leaking where they differ.
func Equal(a, b string) bool { return equal(a, b) }

// NewSecret returns a new random secret for a token.
func NewSecret() (string, error) { return newSecret() }

// HashSecret is what the database stores for a secret.
func HashSecret(secret string) []byte { return hashSecret(secret) }

// FormatToken joins the organization id and the secret into the token a holder carries.
func FormatToken(orgID, secret string) string { return formatToken(orgID, secret) }

// SplitToken splits a token into organization id and secret, checking only its shape.
func SplitToken(token string) (orgID, secret string, err error) { return parseToken(token) }

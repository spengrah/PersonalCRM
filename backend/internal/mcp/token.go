package mcp

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"strings"

	"github.com/google/uuid"
)

const tokenPrefix = "crm_"

// NewToken returns a new agent token crm_<key id>_<secret>, its key id and the
// SHA-256 digest of its secret. The secret is 32 bytes from crypto/rand,
// written in hex, and the key id is a random UUID read from crypto/rand.
// Only the digest is stored; the token is shown once.
func NewToken() (token string, keyID uuid.UUID, secretSHA256 [32]byte, err error) {
	keyID, err = uuid.NewRandomFromReader(rand.Reader)
	if err != nil {
		return "", uuid.Nil, [32]byte{}, err
	}
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return "", uuid.Nil, [32]byte{}, err
	}
	return tokenPrefix + keyID.String() + "_" + hex.EncodeToString(secret), keyID, sha256.Sum256(secret), nil
}

// ParseToken returns the key id of a token NewToken made and the SHA-256
// digest of its secret. ok is false for any other shape.
func ParseToken(token string) (keyID uuid.UUID, secretSHA256 [32]byte, ok bool) {
	rest, found := strings.CutPrefix(token, tokenPrefix)
	if !found {
		return uuid.Nil, [32]byte{}, false
	}
	idText, secretText, found := strings.Cut(rest, "_")
	if !found {
		return uuid.Nil, [32]byte{}, false
	}
	id, err := uuid.Parse(idText)
	// uuid.Parse also reads braced, URN and undashed forms; a token holds the
	// canonical form only.
	// best-effort: every malformed token is answered by ok == false; its parse error tells the caller nothing more.
	if err != nil || id.String() != idText {
		return uuid.Nil, [32]byte{}, false
	}
	secret, err := hex.DecodeString(secretText)
	// best-effort: every malformed token is answered by ok == false; its decode error tells the caller nothing more.
	if err != nil || len(secret) != 32 {
		return uuid.Nil, [32]byte{}, false
	}
	return id, sha256.Sum256(secret), true
}

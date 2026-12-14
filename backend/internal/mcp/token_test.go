package mcp_test

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"

	"personal-crm/backend/internal/mcp"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestToken observes the token format the spec's "Agents, tokens and grants"
// gives: crm_<key id>_<secret>. Authentication compares ParseToken's digest
// with the digest NewToken returned, the only form of the secret stored.
func TestToken(t *testing.T) {
	t.Parallel()

	t.Run("a round trip of a generated token", func(t *testing.T) {
		t.Parallel()
		token, keyID, digest, err := mcp.NewToken()
		require.NoError(t, err)
		require.True(t, strings.HasPrefix(token, "crm_"+keyID.String()+"_"), token)

		// The digest is SHA-256 of the secret's 32 bytes, computed here
		// independently of package mcp.
		secret, err := hex.DecodeString(strings.TrimPrefix(token, "crm_"+keyID.String()+"_"))
		require.NoError(t, err)
		require.Len(t, secret, 32)
		assert.Equal(t, sha256.Sum256(secret), digest)

		parsedID, parsedDigest, ok := mcp.ParseToken(token)
		require.True(t, ok)
		assert.Equal(t, keyID, parsedID)
		assert.Equal(t, sha256.Sum256(secret), parsedDigest)

		other, otherID, otherDigest, err := mcp.NewToken()
		require.NoError(t, err)
		assert.NotEqual(t, token, other)
		assert.NotEqual(t, keyID, otherID)
		assert.NotEqual(t, digest, otherDigest)
	})

	token, keyID, _, err := mcp.NewToken()
	require.NoError(t, err)
	secret := strings.TrimPrefix(token, "crm_"+keyID.String()+"_")
	short := hex.EncodeToString(make([]byte, 31))

	refused := map[string]string{
		"a token without the crm_ prefix":                           strings.TrimPrefix(token, "crm_"),
		"a token with another prefix":                               "crx_" + keyID.String() + "_" + secret,
		"a key id that is not a UUID":                               "crm_not-a-uuid_" + secret,
		"a secret that does not decode to 32 bytes":                 "crm_" + keyID.String() + "_" + short,
		"a secret of 33 bytes":                                      "crm_" + keyID.String() + "_" + secret + "00",
		"no secret":                                                 "crm_" + keyID.String(),
		"the empty string":                                          "",
		"a key id and secret with the separator in the wrong place": "crm_" + keyID.String() + secret,
	}
	for name, input := range refused {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			id, digest, ok := mcp.ParseToken(input)
			assert.False(t, ok)
			assert.Equal(t, uuid.Nil, id)
			assert.Equal(t, [32]byte{}, digest)
		})
	}
}

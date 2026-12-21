package gateway

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// On the operations open to visitors, a request without an access token is answered as a visitor's: their 401 is
// only for an access token that is invalid or has expired, and the document must not tell clients to sign in first.
func TestOpenAPIDocumentsTheVisitorOperationsUnauthorizedAsAnInvalidSession(t *testing.T) {
	document, err := OpenAPIDocument()
	require.NoError(t, err)

	var parsed struct {
		Paths map[string]map[string]struct {
			OperationID string                `json:"operationId"`
			Security    []map[string][]string `json:"security"`
			Responses   map[string]struct {
				Description string `json:"description"`
			} `json:"responses"`
		} `json:"paths"`
	}
	require.NoError(t, json.Unmarshal(document, &parsed))

	optional, required := 0, 0

	for _, item := range parsed.Paths {
		for _, op := range item {
			unauthorized, ok := op.Responses["401"]
			if !ok {
				continue
			}

			if len(op.Security) > 1 {
				optional++
				assert.Equal(t, errorDescriptionInvalidSession, unauthorized.Description, op.OperationID)
			} else {
				required++
				assert.Equal(t, errorDescriptions[401], unauthorized.Description, op.OperationID)
			}
		}
	}

	assert.Equal(t, 8, optional, "the operations open to visitors, search included")
	assert.Positive(t, required)
}

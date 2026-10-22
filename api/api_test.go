package api

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Empty hooks are left out of a CreateSpec's JSON; set ones ride as a
// mapping of their non-empty lists.
func TestCreateSpecHooksOmitZero(t *testing.T) {
	b, err := json.Marshal(CreateSpec{Name: "demo"})
	require.NoError(t, err)
	assert.NotContains(t, string(b), `"hooks"`)
	b, err = json.Marshal(CreateSpec{Name: "demo", Hooks: Hooks{OnCreate: []string{"true"}}})
	require.NoError(t, err)
	assert.Contains(t, string(b), `"hooks":{"on_create":["true"]}`)
}

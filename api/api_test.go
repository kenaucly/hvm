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

// The ssh_key flag is left out of a Secret's and a SecretInfo's JSON unless
// set.
func TestSecretSSHKeyOmitted(t *testing.T) {
	b, err := json.Marshal(Secret{Name: "k", Value: []byte("v")})
	require.NoError(t, err)
	assert.NotContains(t, string(b), "ssh_key")
	b, err = json.Marshal(Secret{Name: "k", SSHKey: true, Value: []byte("v")})
	require.NoError(t, err)
	assert.Contains(t, string(b), `"ssh_key":true`)

	b, err = json.Marshal(SecretInfo{Name: "k"})
	require.NoError(t, err)
	assert.NotContains(t, string(b), "ssh_key")
	b, err = json.Marshal(SecretInfo{Name: "k", SSHKey: true})
	require.NoError(t, err)
	assert.Contains(t, string(b), `"ssh_key":true`)
}

// The build_only flag is left out of a Secret's JSON unless set.
func TestSecretBuildOnlyOmitted(t *testing.T) {
	b, err := json.Marshal(Secret{Name: "k", Value: []byte("v")})
	require.NoError(t, err)
	assert.NotContains(t, string(b), "build_only")
	b, err = json.Marshal(Secret{Name: "k", BuildOnly: true, Value: []byte("v")})
	require.NoError(t, err)
	assert.Contains(t, string(b), `"build_only":true`)
}

// A hook timeout rides in the hooks mapping and alone makes it non-zero.
func TestHooksTimeout(t *testing.T) {
	assert.False(t, Hooks{Timeout: "1s"}.IsZero())
	b, err := json.Marshal(CreateSpec{Name: "demo", Hooks: Hooks{Timeout: "10m"}})
	require.NoError(t, err)
	assert.Contains(t, string(b), `"hooks":{"timeout":"10m"}`)
}

// A workspace reports its agent protocol, 0 included.
func TestWorkspaceAgentProtocol(t *testing.T) {
	b, err := json.Marshal(Workspace{})
	require.NoError(t, err)
	assert.Contains(t, string(b), `"agent_protocol":0`)
	b, err = json.Marshal(Workspace{AgentProtocol: 9})
	require.NoError(t, err)
	assert.Contains(t, string(b), `"agent_protocol":9`)
}

// on_data_create alone makes hooks non-zero and rides under its name.
func TestHooksOnDataCreate(t *testing.T) {
	assert.False(t, Hooks{OnDataCreate: []string{"true"}}.IsZero())
	b, err := json.Marshal(CreateSpec{Name: "demo", Hooks: Hooks{OnDataCreate: []string{"true"}}})
	require.NoError(t, err)
	assert.Contains(t, string(b), `"hooks":{"on_data_create":["true"]}`)
}

// hooks.env or hooks.workdir alone makes hooks non-zero.
func TestHooksIsZeroWithEnvOrWorkdir(t *testing.T) {
	assert.False(t, Hooks{Env: map[string]string{"A": "1"}}.IsZero())
	assert.False(t, Hooks{Workdir: "~/"}.IsZero())
}

// env and workdir are left out of a CreateSpec's JSON unless set.
func TestCreateSpecEnvWorkdir(t *testing.T) {
	b, err := json.Marshal(CreateSpec{Name: "demo"})
	require.NoError(t, err)
	assert.NotContains(t, string(b), `"env"`)
	assert.NotContains(t, string(b), `"workdir"`)
	b, err = json.Marshal(CreateSpec{Name: "demo", Env: map[string]string{"A": "b"}, Workdir: "~/app"})
	require.NoError(t, err)
	assert.Contains(t, string(b), `"env":{"A":"b"}`)
	assert.Contains(t, string(b), `"workdir":"~/app"`)
}

// A workspace reports data_create_pending always and its environment when set.
func TestWorkspaceEnvFields(t *testing.T) {
	b, err := json.Marshal(Workspace{})
	require.NoError(t, err)
	assert.Contains(t, string(b), `"data_create_pending":false`)
	for _, k := range []string{`"env"`, `"workdir"`, `"image_env"`, `"image_workdir"`} {
		assert.NotContains(t, string(b), k)
	}
	b, err = json.Marshal(Workspace{DataCreatePending: true, Env: map[string]string{"A": "b"}, Workdir: "/w", ImageEnv: []string{"P=/x"}, ImageWorkdir: "/i"})
	require.NoError(t, err)
	for _, k := range []string{`"data_create_pending":true`, `"env":{"A":"b"}`, `"workdir":"/w"`, `"image_env":["P=/x"]`, `"image_workdir":"/i"`} {
		assert.Contains(t, string(b), k)
	}
}

// A workspace leaves memory out unless set, and a memory object without
// guest figures reports the host figure and the balloon alone.
func TestWorkspaceMemory(t *testing.T) {
	b, err := json.Marshal(Workspace{})
	require.NoError(t, err)
	assert.NotContains(t, string(b), `"memory"`)
	b, err = json.Marshal(Memory{HostMiB: 5})
	require.NoError(t, err)
	assert.JSONEq(t, `{"host_mib":5,"balloon":false}`, string(b))
}

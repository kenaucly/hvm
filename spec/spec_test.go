package spec

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/kenaucly/hvm/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoadDefaults(t *testing.T) {
	w, err := Load("testdata/minimal/hvm.yaml") // contains only: name: demo
	require.NoError(t, err)
	dir, _ := filepath.Abs("testdata/minimal")
	assert.Equal(t, "demo", w.Name)
	assert.Equal(t, dir, w.Build.Context)
	assert.Equal(t, filepath.Join(dir, "Dockerfile.hvm"), w.Build.Dockerfile)
	assert.Equal(t, Resources{VCPUs: 2, MemoryMiB: 2048, DiskGiB: 10}, w.Resources)
	assert.Empty(t, w.Network.DNS, "hvmd fills the resolvers")
}

func TestLoadRejectsUnknownKey(t *testing.T) {
	_, err := Load("testdata/unknown-key/hvm.yaml") // name: demo, resources: {memory_mb: 512}
	require.ErrorContains(t, err, "memory_mb")
}

func TestValidateRejects(t *testing.T) {
	base := func() Workspace {
		return Workspace{Name: "demo", Resources: Resources{2, 2048, 10}, Network: Network{DNS: []string{"1.1.1.1"}}}
	}
	cases := map[string]func(*Workspace){
		"uppercase name":  func(w *Workspace) { w.Name = "My_Workspace" },
		"32-char name":    func(w *Workspace) { w.Name = "a" + strings.Repeat("b", 31) },
		"trailing hyphen": func(w *Workspace) { w.Name = "demo-" },
		"only a hyphen":   func(w *Workspace) { w.Name = "-" },
		"zero vcpus":      func(w *Workspace) { w.Resources.VCPUs = 0 },
		"33 vcpus":        func(w *Workspace) { w.Resources.VCPUs = 33 },
		"128 MiB memory":  func(w *Workspace) { w.Resources.MemoryMiB = 128 },
		"zero disk":       func(w *Workspace) { w.Resources.DiskGiB = 0 },
		"bad dns":         func(w *Workspace) { w.Network.DNS = []string{"dns.google"} },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) { w := base(); mutate(&w); assert.Error(t, w.Validate()) })
	}
}

func TestValidateAcceptsNameBoundaries(t *testing.T) {
	for _, name := range []string{"a", "a-b", "a1", "a" + strings.Repeat("-", 29) + "z", "a" + strings.Repeat("b", 30)} {
		w := Workspace{Name: name, Resources: Resources{2, 2048, 10}, Network: Network{DNS: []string{"1.1.1.1"}}}
		assert.NoError(t, w.Validate(), name)
	}
}

func TestNamePattern(t *testing.T) {
	assert.True(t, NamePattern.MatchString("clean"))
	assert.False(t, NamePattern.MatchString("Clean"))
	assert.False(t, NamePattern.MatchString("a"+strings.Repeat("b", 31)))
}

func TestLoadRejectsExplicitZero(t *testing.T) {
	_, err := Load("testdata/zero-vcpus/hvm.yaml") // resources: {vcpus: 0}
	require.ErrorContains(t, err, "resources.vcpus: must not be 0")
}

func TestLoadKeepsSetResourcesAndDefaultsTheRest(t *testing.T) {
	w, err := Load("testdata/resources/hvm.yaml") // resources: {vcpus: 4, disk_gib: 20}
	require.NoError(t, err)
	assert.Equal(t, Resources{VCPUs: 4, MemoryMiB: 2048, DiskGiB: 20}, w.Resources)
}

func TestLoadRejectsMultipleDocuments(t *testing.T) {
	_, err := Load("testdata/multi-doc/hvm.yaml") // name: demo, then a second document
	require.ErrorContains(t, err, "more than one YAML document")
}

func TestValidateNamesField(t *testing.T) {
	w := Workspace{Name: "demo", Resources: Resources{2, 2048, 10}, Network: Network{DNS: []string{"1.1.1.1"}}}
	require.NoError(t, w.Validate())
	w.Resources.VCPUs = 33
	assert.EqualError(t, w.Validate(), "resources.vcpus: must be 1-32, got 33")
}

// TestApplyDefaults pins the resources and the Dockerfile ApplyDefaults
// fills, and that it keeps an absent dns list absent, for hvmd to fill from
// its --default-dns, with such a spec valid.
func TestApplyDefaults(t *testing.T) {
	w := Workspace{Name: "demo"}
	w.ApplyDefaults()
	assert.Equal(t, Resources{VCPUs: 2, MemoryMiB: 2048, DiskGiB: 10}, w.Resources)
	assert.Equal(t, "Dockerfile.hvm", w.Build.Dockerfile)
	assert.Nil(t, w.Network.DNS)
	require.NoError(t, w.Validate())
	w.Network.DNS = []string{"10.0.0.2", "dns.google"}
	assert.EqualError(t, w.Validate(), `network.dns[1]: must be an IP address, got "dns.google"`)
}

func TestDefaultDNS(t *testing.T) {
	assert.Equal(t, []string{"1.1.1.1"}, DefaultDNS)
}

// loadErr writes body to a temp hvm.yaml and loads it.
func loadErr(t *testing.T, body string) (*Workspace, error) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "hvm.yaml")
	require.NoError(t, os.WriteFile(p, []byte(body), 0o644))
	return Load(p)
}

// load is loadErr for a body that must load.
func load(t *testing.T, body string) *Workspace {
	t.Helper()
	w, err := loadErr(t, body)
	require.NoError(t, err)
	return w
}

func TestLoadDataDefaults(t *testing.T) {
	w := load(t, "name: demo\ndata: {}\n")
	require.NotNil(t, w.Data)
	assert.Equal(t, Data{Mount: "/home", SizeGiB: 10}, *w.Data)
}

func TestLoadWithoutDataHasNone(t *testing.T) {
	assert.Nil(t, load(t, "name: demo\n").Data)
	assert.Nil(t, load(t, "name: demo\ndata:\n").Data, "a null value is the same as no key")
}

func TestLoadDataKeepsGiven(t *testing.T) {
	w := load(t, "name: demo\ndata:\n  mount: /work\n  size_gib: 40\n")
	require.NotNil(t, w.Data)
	assert.Equal(t, Data{Mount: "/work", SizeGiB: 40}, *w.Data)
}

func TestLoadDataRejectsZeroAndUnknownKey(t *testing.T) {
	_, err := loadErr(t, "name: demo\ndata:\n  size_gib: 0\n")
	assert.ErrorContains(t, err, "data.size_gib: must not be 0; leave it out for the default")
	_, err = loadErr(t, "name: demo\ndata:\n  size: 1\n")
	assert.ErrorContains(t, err, "line 3: field size not found in type spec.Data")
	_, err = loadErr(t, "name: demo\ndata:\n  size_gib: -1\n")
	assert.ErrorContains(t, err, "data.size_gib: must be 1-1024, got -1")
}

func TestLoadResourcesRejectsUnknownKey(t *testing.T) {
	_, err := loadErr(t, "name: demo\nresources:\n  vcpus: 2\n  memory_mb: 512\n")
	assert.ErrorContains(t, err, "line 4: field memory_mb not found in type spec.Resources")
}

func TestLoadDataEmptyMountTakesDefault(t *testing.T) {
	w := load(t, "name: demo\ndata: {mount: \"\"}\n")
	require.NotNil(t, w.Data)
	assert.Equal(t, "/home", w.Data.Mount)
}

func TestLoadJoinsMissingHomeWithValidation(t *testing.T) {
	t.Setenv("HOME", "")
	_, err := loadErr(t, "name: demo\nsecrets:\n  - {name: npmrc, file: ~/x}\n  - {name: my-token}\n")
	require.Error(t, err)
	assert.ErrorContains(t, err, "secret npmrc: $HOME is not defined")
	assert.ErrorContains(t, err, `secrets[1].name: "my-token" is not a valid name; use letters, digits and _`)
}

func TestCheckMount(t *testing.T) {
	for _, p := range []string{"/home", "/work", "/srv/data", "/var", "/var/lib/docker", "/usrx", "/opt", "/home/dev"} {
		assert.NoError(t, CheckMount(p), p)
	}
	for p, msg := range map[string]string{
		"home":       `data.mount: must be an absolute path, got "home"`,
		"/home/":     `data.mount: must be a clean path, got "/home/"`,
		"/home/../x": `data.mount: must be a clean path, got "/home/../x"`,
		"/":          "data.mount: must not be /",
		"/usr":       "data.mount: /usr is a path the image owns",
		"/usr/local": "data.mount: /usr/local is under /usr, which the image owns",
		"/lib64/x":   "data.mount: /lib64/x is under /lib64, which the image owns",
		"/tmp":       "data.mount: /tmp is a path the image owns",
		"/var/run":   "data.mount: /var/run is a path the image owns",
		"/var/run/x": "data.mount: /var/run/x is under /var/run, which the image owns",
		"/var/lock":  "data.mount: /var/lock is a path the image owns",
	} {
		assert.EqualError(t, CheckMount(p), msg, p)
	}
}

func TestValidateData(t *testing.T) {
	w := Workspace{Name: "demo", Data: &Data{Mount: "/usr", SizeGiB: 2000}}
	w.ApplyDefaults()
	err := w.Validate()
	assert.ErrorContains(t, err, "data.mount: /usr is a path the image owns")
	assert.ErrorContains(t, err, "data.size_gib: must be 1-1024, got 2000")
}

func TestLoadHooks(t *testing.T) {
	w := load(t, "name: demo\nhooks:\n  on_create:\n    - git clone x ~/app\n    - cd ~/app && make\n"+
		"  on_start: [\"true\"]\n  on_secrets:\n")
	assert.Equal(t, api.Hooks{OnCreate: []string{"git clone x ~/app", "cd ~/app && make"}, OnStart: []string{"true"}, OnSecrets: nil}, w.Hooks)
	assert.True(t, load(t, "name: demo\n").Hooks.IsZero())
	assert.True(t, load(t, "name: demo\nhooks: {on_create: [], on_start: []}\n").Hooks.IsZero(), "an empty list is the same as none")
	assert.Equal(t, api.Hooks{Timeout: "10m", OnStart: []string{"true"}}, load(t, "name: demo\nhooks: {timeout: 10m, on_start: [\"true\"]}\n").Hooks)
	assert.False(t, api.Hooks{Timeout: "1s"}.IsZero(), "a timeout alone is not zero")
}

func TestLoadHooksRejectsUnknownKey(t *testing.T) {
	_, err := loadErr(t, "name: demo\nhooks: {on_stop: [x]}\n")
	assert.ErrorContains(t, err, "field on_stop not found in type api.Hooks")
}

func TestValidateHooks(t *testing.T) {
	many := func(n int) []string {
		c := make([]string, n)
		for i := range c {
			c[i] = "true"
		}
		return c
	}
	validate := func(h api.Hooks) error {
		w := Workspace{Name: "demo", Hooks: h}
		w.ApplyDefaults()
		return w.Validate()
	}
	for name, c := range map[string]struct {
		hooks api.Hooks
		msg   string
	}{
		"empty command":     {api.Hooks{OnCreate: []string{"true", ""}}, "hooks.on_create[1]: command is empty"},
		"too long":          {api.Hooks{OnCreate: []string{strings.Repeat("x", 4097)}}, "hooks.on_create[0]: command is longer than 4096 bytes"},
		"too many commands": {api.Hooks{OnStart: many(65)}, "hooks.on_start: 65 commands is over the limit of 64"},
		"on_secrets":        {api.Hooks{OnSecrets: []string{""}}, "hooks.on_secrets[0]: command is empty"},
		"timeout zero":      {api.Hooks{Timeout: "0s"}, "hooks.timeout: must be a positive duration such as 10m"},
		"timeout negative":  {api.Hooks{Timeout: "-1m"}, "hooks.timeout: must be a positive duration such as 10m"},
		"timeout garbage":   {api.Hooks{Timeout: "soon"}, "hooks.timeout: must be a positive duration such as 10m"},
	} {
		t.Run(name, func(t *testing.T) { assert.EqualError(t, validate(c.hooks), c.msg) })
	}
	assert.NoError(t, validate(api.Hooks{
		OnCreate:  []string{strings.Repeat("x", MaxHookCommand)},
		OnStart:   many(MaxHookCommands),
		OnSecrets: many(MaxHookCommands),
	}), "a 4096-byte command and 64 commands pass")
	assert.NoError(t, validate(api.Hooks{Timeout: "250ms"}), "any positive duration passes")
	assert.Equal(t, 4096, MaxHookCommand)
	assert.Equal(t, 64, MaxHookCommands)
}

func TestLoadDataHook(t *testing.T) {
	w := load(t, "name: demo\ndata: {}\nhooks:\n  on_data_create: [echo]\n")
	assert.Equal(t, []string{"echo"}, w.Hooks.OnDataCreate)
	assert.False(t, api.Hooks{OnDataCreate: []string{"echo"}}.IsZero(), "on_data_create alone is not zero")

	_, err := loadErr(t, "name: demo\nhooks:\n  on_data_create: [echo]\n")
	assert.ErrorContains(t, err, "hooks.on_data_create: needs a data disk")
	_, err = loadErr(t, "name: demo\nhooks:\n  on_data_create: []\n")
	assert.NoError(t, err, "an empty list needs no data disk")

	validate := func(h api.Hooks, data *Data) error {
		w := Workspace{Name: "demo", Hooks: h, Data: data}
		w.ApplyDefaults()
		return w.Validate()
	}
	many := make([]string, 65)
	for i := range many {
		many[i] = "true"
	}
	assert.EqualError(t, validate(api.Hooks{OnDataCreate: many}, &Data{}), "hooks.on_data_create: 65 commands is over the limit of 64")
	assert.EqualError(t, validate(api.Hooks{OnDataCreate: []string{""}}, &Data{}), "hooks.on_data_create[0]: command is empty")
	assert.EqualError(t, validate(api.Hooks{OnDataCreate: []string{""}}, nil),
		"hooks.on_data_create: needs a data disk\nhooks.on_data_create[0]: command is empty",
		"the missing disk comes before the per-command checks")
	assert.EqualError(t, validate(api.Hooks{OnCreate: []string{""}, OnDataCreate: []string{""}, OnStart: []string{""}}, &Data{}),
		"hooks.on_create[0]: command is empty\nhooks.on_data_create[0]: command is empty\nhooks.on_start[0]: command is empty",
		"on_data_create is checked between on_create and on_start")
}

func TestLoadEnvAndWorkdir(t *testing.T) {
	w := load(t, "name: demo\nenv:\n  PATH: \"$HOME/.local/bin:$PATH\"\n  LANG: C\n  TILDE: ~/x\nworkdir: ~/app\n")
	assert.Equal(t, map[string]string{"PATH": "$HOME/.local/bin:$PATH", "LANG": "C", "TILDE": "~/x"}, w.Env, "values load as given, unexpanded")
	assert.Equal(t, "~/app", w.Workdir)
	assert.Equal(t, "/srv/app", load(t, "name: demo\nworkdir: /srv/app\n").Workdir)
	w = load(t, "name: demo\n")
	assert.Nil(t, w.Env)
	assert.Empty(t, w.Workdir)

	const msg = "workdir: must be an absolute path or start with ~/"
	assert.Equal(t, "~/", load(t, "name: demo\nworkdir: ~/\n").Workdir, "~/ alone names the home")
	assert.NoError(t, CheckWorkdir("~/a/b"))
	for _, p := range []string{"app", "/srv/../app", "/srv/app/", `"~"`, "~/a/../b", "~/app/", "~//a", "~/..", "~/../x", "~/.", "/" + strings.Repeat("a", 4096)} {
		_, err := loadErr(t, "name: demo\nworkdir: "+p+"\n")
		assert.ErrorContains(t, err, msg, p)
	}
	assert.EqualError(t, CheckWorkdir("/a\x00b"), msg, "a NUL")
	assert.NoError(t, CheckWorkdir("/"+strings.Repeat("a", 4095)), "4096 bytes pass")
	assert.NoError(t, CheckWorkdir("/"))
	assert.Equal(t, 4096, MaxWorkdir)
}

// sixtyFive is an env of 65 valid entries.
func sixtyFive() map[string]string {
	env := make(map[string]string, 65)
	for i := range 65 {
		env["V"+strconv.Itoa(i)] = "x"
	}
	return env
}

func TestValidateEnv(t *testing.T) {
	validate := func(env map[string]string) error {
		w := Workspace{Name: "a", Env: env}
		w.ApplyDefaults()
		return w.Validate()
	}
	for _, c := range []struct {
		env  map[string]string
		want string
	}{
		{map[string]string{"1X": "a"}, "env.1X: name must match [A-Za-z_][A-Za-z0-9_]*"},
		{map[string]string{"A-B": "a"}, "env.A-B: name must match [A-Za-z_][A-Za-z0-9_]*"},
		{map[string]string{"": "a"}, "env.: name must match [A-Za-z_][A-Za-z0-9_]*"},
		{map[string]string{"HOME": "/x"}, "env.HOME: name is reserved"},
		{map[string]string{"USER": "x"}, "env.USER: name is reserved"},
		{map[string]string{"HVM_WORKSPACE": "x"}, "env.HVM_WORKSPACE: name is reserved"},
		{map[string]string{"HVM_HOOK": "x"}, "env.HVM_HOOK: name is reserved"},
		{map[string]string{"SSH_AUTH_SOCK": "/x"}, "env.SSH_AUTH_SOCK: name is reserved"},
		{map[string]string{"SSH_AUTH_SOCK_FORWARDED": "/x"}, "env.SSH_AUTH_SOCK_FORWARDED: name is reserved"},
		{map[string]string{"X": strings.Repeat("v", 4097)}, "env.X: value is longer than 4096 bytes"},
		{sixtyFive(), "env: 65 entries is over the limit of 64"},
	} {
		assert.EqualError(t, validate(c.env), c.want)
	}
	ok := sixtyFive()
	delete(ok, "V0")
	ok["V1"] = strings.Repeat("v", 4096)
	assert.NoError(t, validate(ok), "64 entries and a 4096-byte value pass")
	assert.NoError(t, validate(map[string]string{"PATH": "/x", "LANG": "C", "TERM": "xterm", "_a1": ""}), "PATH, LANG and TERM are allowed")
	assert.EqualError(t, validate(map[string]string{"Z": strings.Repeat("v", 4097), "HOME": "/x", "1A": "a"}),
		"env.1A: name must match [A-Za-z_][A-Za-z0-9_]*\nenv.HOME: name is reserved\nenv.Z: value is longer than 4096 bytes",
		"errors come out sorted by name")
	assert.Equal(t, []string{"HOME", "USER", "HVM_WORKSPACE", "HVM_HOOK", "SSH_AUTH_SOCK", "SSH_AUTH_SOCK_FORWARDED"}, EnvReservedNames)
	assert.Equal(t, 64, MaxEnvEntries)
	assert.Equal(t, 4096, MaxEnvValue)
}

func TestHooksEnvAndWorkdir(t *testing.T) {
	w := load(t, "name: demo\nhooks:\n  workdir: ~/app\n  env:\n    PATH: $HOME/.local/bin:$PATH\n    A: \"1\"\n  on_start: [\"true\"]\n")
	assert.Equal(t, map[string]string{"PATH": "$HOME/.local/bin:$PATH", "A": "1"}, w.Hooks.Env)
	assert.Equal(t, "~/app", w.Hooks.Workdir)
}

// hooks.env and hooks.workdir break the rules of env and workdir with the
// hooks. prefix, and the top-level messages keep theirs.
func TestHooksEnvRefusals(t *testing.T) {
	var big strings.Builder
	big.WriteString("name: demo\nhooks:\n  env:\n")
	for i := range 65 {
		fmt.Fprintf(&big, "    V%d: x\n", i)
	}
	for body, want := range map[string]string{
		"name: demo\nhooks:\n  env:\n    HOME: /x\n":                             "hooks.env.HOME: name is reserved",
		"name: demo\nhooks:\n  env:\n    1A: a\n":                                "hooks.env.1A: name must match [A-Za-z_][A-Za-z0-9_]*",
		"name: demo\nhooks:\n  env:\n    X: " + strings.Repeat("v", 4097) + "\n": "hooks.env.X: value is longer than 4096 bytes",
		big.String():                           "hooks.env: 65 entries is over the limit of 64",
		"name: demo\nhooks:\n  workdir: app\n": "hooks.workdir: must be an absolute path or start with ~/",
		"name: demo\nenv:\n  HOME: /x\n":       "env.HOME: name is reserved",
	} {
		_, err := loadErr(t, body)
		require.Error(t, err)
		assert.True(t, strings.HasSuffix(err.Error(), ".yaml: "+want), "%q does not end with %q", err, want)
	}
}

// Validate reports the hooks, then env, then workdir.
func TestValidateOrderHooksEnvWorkdir(t *testing.T) {
	w := Workspace{Name: "a", Hooks: api.Hooks{OnStart: []string{""}}, Env: map[string]string{"HOME": "x"}, Workdir: "app"}
	w.ApplyDefaults()
	assert.EqualError(t, w.Validate(),
		"hooks.on_start[0]: command is empty\nenv.HOME: name is reserved\nworkdir: must be an absolute path or start with ~/")
}

func TestLoadAsReplacesName(t *testing.T) {
	w, err := LoadAs("testdata/minimal/hvm.yaml", "web-2") // the file says name: demo
	require.NoError(t, err)
	assert.Equal(t, "web-2", w.Name)

	w, err = LoadAs("testdata/minimal/hvm.yaml", "")
	require.NoError(t, err)
	assert.Equal(t, "demo", w.Name)

	_, err = LoadAs("testdata/minimal/hvm.yaml", "Bad")
	require.ErrorContains(t, err, `name: must match`)
	require.ErrorContains(t, err, `got "Bad"`)
}

func TestLoadAsAcceptsMissingName(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hvm.yaml")
	require.NoError(t, os.WriteFile(path, []byte("resources:\n  vcpus: 1\n"), 0o644))
	w, err := LoadAs(path, "web-2")
	require.NoError(t, err)
	assert.Equal(t, "web-2", w.Name)
	assert.Equal(t, 1, w.Resources.VCPUs)

	for _, load := range []func() (*Workspace, error){
		func() (*Workspace, error) { return LoadAs(path, "") },
		func() (*Workspace, error) { return Load(path) },
	} {
		_, err := load()
		require.ErrorContains(t, err, `name: must match`)
		require.ErrorContains(t, err, `got ""`)
	}
}

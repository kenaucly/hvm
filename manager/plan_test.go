package manager_test

import (
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/kenaucly/hvm/api"
	. "github.com/kenaucly/hvm/manager"
	"github.com/kenaucly/hvm/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPlan(t *testing.T) {
	// demoSpec is the spec demo was created with: the defaults and a 10 GiB
	// data disk at /home.
	demoSpec := func() api.CreateSpec {
		return api.CreateSpec{Name: "demo", Data: &api.DataSpec{Mount: "/home", SizeGiB: api.Int(10)}}
	}
	two := []api.Secret{{Name: "A"}, {Name: "B", Value: []byte("ignored")}}
	start := api.PlanStep{Op: "start"}
	// secretRow writes d as the row's build-secrets digest.
	secretRow := func(d string) func(t *testing.T, f *fixture, row store.Workspace) {
		return func(t *testing.T, f *fixture, row store.Workspace) {
			row.BuildSecretsDigest = d
			require.NoError(t, f.st.UpdateSpec(ctx, row.ID, SpecUpdateOf(row)))
		}
	}
	// agentRow writes p as the row's agent protocol.
	agentRow := func(p int) func(t *testing.T, f *fixture, row store.Workspace) {
		return func(t *testing.T, f *fixture, row store.Workspace) {
			row.AgentProtocol = p
			require.NoError(t, f.st.UpdateSpec(ctx, row.ID, SpecUpdateOf(row)))
		}
	}
	// secretsPending sets the row's secrets_pending flag, as a delivery that
	// failed leaves it.
	secretsPending := func(t *testing.T, f *fixture, row store.Workspace) {
		require.NoError(t, f.st.SetSecretsPending(ctx, row.ID, true))
	}
	// defaultDNS points the manager at an hvmd run with --default-dns
	// 10.0.0.2, demo's row keeping the 1.1.1.1 it was created with.
	defaultDNS := func(t *testing.T, f *fixture, _ store.Workspace) {
		f.m = New(f.cfgWith(func(c *Config) { c.DefaultDNS = []string{"10.0.0.2"} }), f.st)
	}
	for _, c := range []struct {
		name string
		// state, pending and dataPending, the create_pending and
		// data_create_pending flags, are written to demo's row before the
		// plan; state "" keeps it stopped.
		state       string
		pending     bool
		dataPending bool
		// stored, when set, is stored as demo's secrets with SetSecrets
		// while it is stopped, before state is written.
		stored []api.Secret
		// setup, when set, changes the fixture before the plan.
		setup func(t *testing.T, f *fixture, row store.Workspace)
		// target is the workspace planned, demo when empty.
		target string
		spec   func() api.CreateSpec
		// digest is the request's digest; "" means the row's own.
		digest string
		// secretDigest is the request's build-secrets digest; "" means
		// the row's own.
		secretDigest string
		dropData     bool
		noStart      bool
		want         []api.PlanStep
		drops        string
		err          error
		msg          string
	}{
		{name: "unknown name", target: "other", spec: func() api.CreateSpec { return api.CreateSpec{Name: "other"} },
			want: []api.PlanStep{{Op: "create", Reason: "no such workspace"}, start}},
		{name: "unknown name no start", target: "other", noStart: true, spec: func() api.CreateSpec { return api.CreateSpec{Name: "other"} },
			want: []api.PlanStep{{Op: "create", Reason: "no such workspace"}}},
		{name: "stopped same spec", want: []api.PlanStep{start}},
		{name: "stopped same spec no start", noStart: true, want: []api.PlanStep{}},
		{name: "running same spec", state: store.StateRunning, want: []api.PlanStep{}},
		{name: "running, two stored, none declared", state: store.StateRunning, stored: two,
			want: []api.PlanStep{{Op: "secrets", Reason: "none declared, 2 stored"}}},
		{name: "stopped, two stored, none declared", stored: two,
			want: []api.PlanStep{{Op: "secrets", Reason: "none declared, 2 stored"}, start}},
		{name: "running, none stored, secrets pending", state: store.StateRunning, setup: secretsPending,
			want: []api.PlanStep{{Op: "secrets", Reason: "none declared, delivery pending"}}},
		{name: "running, two stored, secrets pending", state: store.StateRunning, stored: two, setup: secretsPending,
			want: []api.PlanStep{{Op: "secrets", Reason: "none declared, 2 stored"}}},
		{name: "two stored, none declared, context changed", state: store.StateRunning, stored: two, digest: "E",
			want: []api.PlanStep{{Op: "stop", Reason: "workspace is running"}, {Op: "rebuild", Reason: "build context changed"}, start}},
		{name: "running with secrets", state: store.StateRunning,
			spec: func() api.CreateSpec { cs := demoSpec(); cs.Secrets = two; return cs },
			want: []api.PlanStep{{Op: "secrets", Reason: "2 declared"}}},
		{name: "stopped with secrets", spec: func() api.CreateSpec { cs := demoSpec(); cs.Secrets = two; return cs },
			want: []api.PlanStep{{Op: "secrets", Reason: "2 declared"}, start}},
		{name: "suspended same spec", state: store.StateSuspended, want: []api.PlanStep{}},
		{name: "suspended with secrets", state: store.StateSuspended,
			spec: func() api.CreateSpec { cs := demoSpec(); cs.Secrets = two; return cs },
			want: []api.PlanStep{{Op: "secrets", Reason: "2 declared"}}},
		{name: "suspended create pending", state: store.StateSuspended, pending: true,
			want: []api.PlanStep{{Op: "stop", Reason: "workspace is suspended"}, start}},
		{name: "stopped create pending", pending: true, want: []api.PlanStep{start}},
		{name: "running create pending", state: store.StateRunning, pending: true,
			want: []api.PlanStep{{Op: "stop", Reason: "on_create pending"}, start}},
		{name: "running data create pending", state: store.StateRunning, dataPending: true,
			want: []api.PlanStep{{Op: "stop", Reason: "on_data_create pending"}, start}},
		{name: "running both pending", state: store.StateRunning, pending: true, dataPending: true,
			want: []api.PlanStep{{Op: "stop", Reason: "on_create pending"}, start}},
		{name: "suspended data create pending", state: store.StateSuspended, dataPending: true,
			want: []api.PlanStep{{Op: "stop", Reason: "workspace is suspended"}, start}},
		{name: "stopped data create pending", dataPending: true, want: []api.PlanStep{start}},
		{name: "running digest changed", state: store.StateRunning, digest: "E",
			want: []api.PlanStep{{Op: "stop", Reason: "workspace is running"}, {Op: "rebuild", Reason: "build context changed"}, start}},
		{name: "suspended digest changed", state: store.StateSuspended, digest: "E",
			want: []api.PlanStep{{Op: "stop", Reason: "workspace is suspended"}, {Op: "rebuild", Reason: "build context changed"}, start}},
		{name: "rebuild takes the secrets", digest: "E",
			spec: func() api.CreateSpec { cs := demoSpec(); cs.Secrets = two; return cs },
			want: []api.PlanStep{{Op: "rebuild", Reason: "build context changed"}, start}},
		{name: "image unknown",
			setup: func(t *testing.T, f *fixture, row store.Workspace) {
				require.NoError(t, f.st.UpdateSpec(ctx, row.ID, store.SpecUpdate{
					VCPUs: row.VCPUs, MemoryMiB: row.MemoryMiB, DiskGiB: row.DiskGiB, DNS: row.DNS,
					DataMount: row.DataMount, DataGiB: row.DataGiB, DefaultUser: row.DefaultUser, Hooks: row.Hooks,
				}))
			},
			digest: "E",
			want:   []api.PlanStep{{Op: "rebuild", Reason: "image unknown"}, start}},
		{name: "adds a data disk", target: "bare",
			setup: func(t *testing.T, f *fixture, _ store.Workspace) { f.create(t, 1000, "bare") },
			spec: func() api.CreateSpec {
				return api.CreateSpec{Name: "bare", Data: &api.DataSpec{Mount: "/home", SizeGiB: api.Int(10)}}
			},
			want: []api.PlanStep{{Op: "rebuild", Reason: "hvm.yaml adds a data disk"}, start}},
		{name: "drops the data disk", spec: func() api.CreateSpec { return api.CreateSpec{Name: "demo"} },
			want:  []api.PlanStep{{Op: "rebuild", Reason: "data disk dropped; /home will be lost"}, start},
			drops: "/home"},
		{name: "drops the data disk on a changed context", state: store.StateRunning, digest: "E",
			spec:  func() api.CreateSpec { return api.CreateSpec{Name: "demo"} },
			want:  []api.PlanStep{{Op: "stop", Reason: "workspace is running"}, {Op: "rebuild", Reason: "build context changed"}, start},
			drops: "/home"},
		{name: "drops the data disk with the flag", dropData: true, spec: func() api.CreateSpec { return api.CreateSpec{Name: "demo"} },
			want:  []api.PlanStep{{Op: "rebuild", Reason: "data disk dropped; /home will be lost"}, start},
			drops: "/home"},
		{name: "resize memory and disk",
			spec: func() api.CreateSpec {
				cs := demoSpec()
				cs.Resources = api.Resources{MemoryMiB: api.Int(4096), DiskGiB: api.Int(20)}
				return cs
			},
			want: []api.PlanStep{{Op: "resize", Reason: "memory_mib 2048 to 4096, disk_gib 10 to 20"}, start}},
		{name: "resize every field", state: store.StateRunning,
			spec: func() api.CreateSpec {
				return api.CreateSpec{Name: "demo", Resources: res(4, 4096, 20),
					Data:    &api.DataSpec{Mount: "/srv", SizeGiB: api.Int(20)},
					Network: api.Network{DNS: []string{"9.9.9.9"}},
					Hooks:   api.Hooks{OnStart: []string{"true"}}}
			},
			want: []api.PlanStep{{Op: "stop", Reason: "workspace is running"},
				{Op: "resize", Reason: "vcpus 2 to 4, memory_mib 2048 to 4096, disk_gib 10 to 20, data.size_gib 10 to 20, data.mount /home to /srv, dns, hooks"}, start}},
		{name: "resize dns and hooks",
			spec: func() api.CreateSpec {
				cs := demoSpec()
				cs.Network = api.Network{DNS: []string{"9.9.9.9"}}
				cs.Hooks = api.Hooks{OnCreate: []string{"make"}}
				return cs
			},
			want: []api.PlanStep{{Op: "resize", Reason: "dns, hooks"}, start}},
		{name: "changed default dns", setup: defaultDNS,
			want: []api.PlanStep{{Op: "resize", Reason: "dns"}, start}},
		{name: "explicit dns under a changed default", setup: defaultDNS,
			spec: func() api.CreateSpec { cs := demoSpec(); cs.Network = api.Network{DNS: []string{"1.1.1.1"}}; return cs },
			want: []api.PlanStep{start}},
		{name: "resize data hook",
			spec: func() api.CreateSpec {
				cs := demoSpec()
				cs.Hooks = api.Hooks{OnDataCreate: []string{"seed"}}
				return cs
			},
			want: []api.PlanStep{{Op: "resize", Reason: "hooks"}, start}},
		{name: "resize env",
			spec: func() api.CreateSpec { cs := demoSpec(); cs.Env = map[string]string{"A": "1"}; return cs },
			want: []api.PlanStep{{Op: "resize", Reason: "env"}, start}},
		{name: "resize workdir",
			spec: func() api.CreateSpec { cs := demoSpec(); cs.Workdir = "~/app"; return cs },
			want: []api.PlanStep{{Op: "resize", Reason: "workdir"}, start}},
		{name: "resize hooks env and workdir", state: store.StateRunning,
			spec: func() api.CreateSpec {
				cs := demoSpec()
				cs.Hooks = api.Hooks{OnStart: []string{"serve"}}
				cs.Env = map[string]string{"A": "1"}
				cs.Workdir = "/srv"
				return cs
			},
			want: []api.PlanStep{{Op: "stop", Reason: "workspace is running"}, {Op: "resize", Reason: "hooks, env, workdir"}, start}},
		{name: "rebuild replaces a resize", digest: "E",
			spec: func() api.CreateSpec {
				cs := demoSpec()
				cs.Resources = api.Resources{MemoryMiB: api.Int(4096)}
				return cs
			},
			want: []api.PlanStep{{Op: "rebuild", Reason: "build context changed"}, start}},
		{name: "data shrink",
			spec: func() api.CreateSpec {
				return api.CreateSpec{Name: "demo", Data: &api.DataSpec{Mount: "/home", SizeGiB: api.Int(5)}}
			},
			err: ErrInvalid, msg: "data disk is 10 GiB; 5 GiB would shrink it"},
		{name: "root shrink",
			spec: func() api.CreateSpec { cs := demoSpec(); cs.Resources = api.Resources{DiskGiB: api.Int(8)}; return cs },
			err:  ErrInvalid, msg: "root disk is 10 GiB; 8 GiB would shrink it"},
		{name: "name mismatch", spec: func() api.CreateSpec { cs := demoSpec(); cs.Name = "other"; return cs },
			err: ErrInvalid, msg: "spec name other does not match workspace demo"},
		{name: "invalid spec", spec: func() api.CreateSpec { cs := demoSpec(); cs.Resources = api.Resources{VCPUs: api.Int(0)}; return cs },
			err: ErrInvalid},
		{name: "starting", state: store.StateStarting, err: ErrState, msg: "workspace is starting"},
		{name: "data disk missing",
			setup: func(t *testing.T, f *fixture, row store.Workspace) {
				require.NoError(t, os.Remove(filepath.Join(f.data, "vms", row.ID, "data.ext4")))
			},
			want: []api.PlanStep{{Op: "rebuild", Reason: "data disk is missing"}, start}},
		{name: "running build secret changed", state: store.StateRunning,
			setup: secretRow("sha256:aa"), secretDigest: "sha256:bb",
			want: []api.PlanStep{{Op: "stop", Reason: "workspace is running"}, {Op: "rebuild", Reason: "build secret changed"}, start}},
		{name: "stopped build secret changed",
			setup: secretRow("sha256:aa"), secretDigest: "sha256:bb",
			want: []api.PlanStep{{Op: "rebuild", Reason: "build secret changed"}, start}},
		{name: "context and build secret changed", digest: "E",
			setup: secretRow("sha256:aa"), secretDigest: "sha256:bb",
			want: []api.PlanStep{{Op: "rebuild", Reason: "build context changed"}, start}},
		{name: "no build secret on either side",
			setup: secretRow(""),
			spec:  func() api.CreateSpec { cs := demoSpec(); cs.Secrets = two; return cs },
			want:  []api.PlanStep{{Op: "secrets", Reason: "2 declared"}, start}},
		{name: "build secret added", setup: secretRow(""), secretDigest: "sha256:bb",
			want: []api.PlanStep{{Op: "rebuild", Reason: "build secret changed"}, start}},
		{name: "agent outdated", setup: agentRow(7),
			want: []api.PlanStep{{Op: "rebuild", Reason: "agent outdated"}, start}},
		{name: "running agent outdated", state: store.StateRunning, setup: agentRow(7),
			want: []api.PlanStep{{Op: "stop", Reason: "workspace is running"}, {Op: "rebuild", Reason: "agent outdated"}, start}},
		{name: "agent outdated after image unknown",
			setup: func(t *testing.T, f *fixture, row store.Workspace) {
				row.AgentProtocol, row.ContextDigest = 7, ""
				require.NoError(t, f.st.UpdateSpec(ctx, row.ID, SpecUpdateOf(row)))
			},
			want: []api.PlanStep{{Op: "rebuild", Reason: "image unknown"}, start}},
		{name: "agent outdated before build context changed", setup: agentRow(7), digest: "sha256:other",
			want: []api.PlanStep{{Op: "rebuild", Reason: "agent outdated"}, start}},
		{name: "unknown protocol plans nothing", setup: agentRow(0), noStart: true,
			want: []api.PlanStep{}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			w := f.createWithData(t, 1000, "demo", "/home", 10)
			row := storeRow(t, f, w.ID)
			require.NotEmpty(t, row.ContextDigest)
			if c.stored != nil {
				_, _, err := f.m.SetSecrets(ctx, 1000, "demo", c.stored, io.Discard)
				require.NoError(t, err)
			}
			if c.state != "" {
				require.NoError(t, f.st.SetState(ctx, w.ID, c.state, ""))
			}
			require.NoError(t, f.st.SetCreatePending(ctx, w.ID, c.pending))
			require.NoError(t, f.st.SetDataCreatePending(ctx, w.ID, c.dataPending))
			if c.setup != nil {
				c.setup(t, f, row)
			}
			target, cs, digest := c.target, demoSpec(), c.digest
			if target == "" {
				target = "demo"
			}
			if c.spec != nil {
				cs = c.spec()
			}
			if digest == "" {
				digest = row.ContextDigest
			}
			before := storeRow(t, f, w.ID)
			secretDigest := c.secretDigest
			if secretDigest == "" {
				secretDigest = before.BuildSecretsDigest
			}
			n := len(f.r.calls())
			got, err := f.m.Plan(ctx, 1000, target, api.PlanRequest{Spec: cs, ContextDigest: digest,
				BuildSecretsDigest: secretDigest, DropData: c.dropData, NoStart: c.noStart})
			assert.Len(t, f.r.calls(), n, "a plan runs nothing")
			assert.Equal(t, before, storeRow(t, f, w.ID), "a plan writes nothing")
			if c.err != nil {
				require.ErrorIs(t, err, c.err)
				if c.msg != "" {
					assert.Equal(t, c.err.Error()+": "+c.msg, err.Error())
				}
				return
			}
			require.NoError(t, err)
			assert.Equal(t, api.Plan{Steps: c.want, DropsData: c.drops}, got)
		})
	}
}

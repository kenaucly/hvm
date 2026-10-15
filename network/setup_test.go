package network

import (
	"context"
	"errors"
	"testing"

	"github.com/kenaucly/hvm/internal/run"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var ctx = context.Background()

func TestSetupTearsDownFirst(t *testing.T) {
	f := &run.Fake{Fail: map[string]error{"ip link del": errors.New("Cannot find device \"hvm0\"")}}
	p, _ := PlanFor(0)
	require.NoError(t, Setup(ctx, f, p, 10000))
	assert.Equal(t, []string{
		"ip link del hvm0",
		"ip tuntap add dev hvm0 mode tap user 10000",
		"ip link set dev hvm0 address 06:01:AC:10:00:01",
		"ip addr add 172.16.0.1/30 dev hvm0",
		"ip link set dev hvm0 up",
		"sysctl -w net.ipv4.ip_forward=1",
	}, f.Calls)
}

func TestTeardownPropagatesOtherErrors(t *testing.T) {
	f := &run.Fake{Fail: map[string]error{"ip link del": errors.New("Operation not permitted")}}
	p, _ := PlanFor(0)
	require.Error(t, Teardown(ctx, f, p))
	require.Error(t, Setup(ctx, f, p, 10000))
	assert.Equal(t, []string{"ip link del hvm0", "ip link del hvm0"}, f.Calls)
}

func TestEnsurePolicyIsIdempotent(t *testing.T) {
	f := &run.Fake{}
	require.NoError(t, EnsurePolicy(ctx, f))
	assert.Equal(t, []string{
		"nft add table ip hvm",
		"nft add set ip hvm owners { type ifname . uid ; }",
		"nft list chain ip hvm postrouting",
		"nft list chain ip hvm forward",
		"nft list chain ip hvm input",
		"nft list chain ip hvm output",
	}, f.Calls)
}

func TestEnsurePolicyCreatesMissingChains(t *testing.T) {
	f := &run.Fake{Fail: map[string]error{"nft list chain": errors.New("No such file or directory")}}
	require.NoError(t, EnsurePolicy(ctx, f))
	assert.Equal(t, []string{
		"nft add table ip hvm",
		"nft add set ip hvm owners { type ifname . uid ; }",
		"nft list chain ip hvm postrouting",
		"nft add chain ip hvm postrouting { type nat hook postrouting priority 100 ; }",
		`nft add rule ip hvm postrouting ip saddr 172.16.0.0/16 oifname != "hvm*" masquerade`,
		"nft list chain ip hvm forward",
		"nft add chain ip hvm forward { type filter hook forward priority 0 ; }",
		`nft add rule ip hvm forward iifname "hvm*" oifname "hvm*" drop`,
		`nft add rule ip hvm forward oifname "hvm*" ct state established,related accept`,
		`nft add rule ip hvm forward oifname "hvm*" drop`,
		"nft list chain ip hvm input",
		"nft add chain ip hvm input { type filter hook input priority 0 ; }",
		`nft add rule ip hvm input iifname "hvm*" ct state established,related accept`,
		`nft add rule ip hvm input iifname "hvm*" icmp type echo-request accept`,
		`nft add rule ip hvm input iifname "hvm*" drop`,
		"nft list chain ip hvm output",
		"nft add chain ip hvm output { type filter hook output priority 0 ; }",
		`nft add rule ip hvm output oifname "hvm*" ct state established,related accept`,
		`nft add rule ip hvm output oifname "hvm*" meta skuid 0 accept`,
		`nft add rule ip hvm output oifname . meta skuid @owners accept`,
		`nft add rule ip hvm output oifname "hvm*" drop`,
	}, f.Calls)
}

func TestEnsurePolicyAddsOnlyTheMissingChain(t *testing.T) {
	f := &run.Fake{Fail: map[string]error{"nft list chain ip hvm output": errors.New("No such file or directory")}}
	require.NoError(t, EnsurePolicy(ctx, f))
	assert.Len(t, f.Calls, 2+4+1+4, "table, set, four list calls, one chain and its four rules")
	assert.Equal(t, "nft add chain ip hvm output { type filter hook output priority 0 ; }", f.Calls[6])
}

func TestEnsurePolicyStopsAtFirstError(t *testing.T) {
	f := &run.Fake{Fail: map[string]error{"nft add set": errors.New("Operation not permitted")}}
	require.Error(t, EnsurePolicy(ctx, f))
	assert.Len(t, f.Calls, 2)
}

func TestAllowAndRevokeOwner(t *testing.T) {
	f := &run.Fake{}
	p, _ := PlanFor(3)
	require.NoError(t, AllowOwner(ctx, f, p, 1000))
	require.NoError(t, RevokeOwner(ctx, f, p, 1000))
	assert.Equal(t, []string{
		`nft add element ip hvm owners { "hvm3" . 1000 }`,
		`nft delete element ip hvm owners { "hvm3" . 1000 }`,
	}, f.Calls)
}

func TestRevokeOwnerIgnoresMissing(t *testing.T) {
	f := &run.Fake{Fail: map[string]error{"nft delete element": errors.New("Error: Could not process rule: No such file or directory")}}
	p, _ := PlanFor(0)
	require.NoError(t, RevokeOwner(ctx, f, p, 1000))
	f.Fail["nft delete element"] = errors.New("Operation not permitted")
	require.Error(t, RevokeOwner(ctx, f, p, 1000))
}

func TestAllowForwardThroughDockerSkipsWithoutDocker(t *testing.T) {
	f := &run.Fake{Fail: map[string]error{"iptables -n -L DOCKER-USER": errors.New("No chain")}}
	require.NoError(t, AllowForwardThroughDocker(ctx, f))
	assert.Len(t, f.Calls, 1)
}

func TestAllowForwardThroughDockerInsertsMissingRules(t *testing.T) {
	f := &run.Fake{Fail: map[string]error{"iptables -C DOCKER-USER": errors.New("Bad rule")}}
	require.NoError(t, AllowForwardThroughDocker(ctx, f))
	assert.Contains(t, f.Calls, "iptables -I DOCKER-USER -i hvm+ -j ACCEPT")
	assert.Contains(t, f.Calls, "iptables -I DOCKER-USER -o hvm+ -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT")
}

func TestAllowForwardThroughDockerKeepsPresentRules(t *testing.T) {
	f := &run.Fake{}
	require.NoError(t, AllowForwardThroughDocker(ctx, f))
	assert.Equal(t, []string{
		"iptables -n -L DOCKER-USER",
		"iptables -C DOCKER-USER -i hvm+ -j ACCEPT",
		"iptables -C DOCKER-USER -o hvm+ -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT",
	}, f.Calls)
}

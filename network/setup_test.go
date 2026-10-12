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

func TestEnsureNATIsIdempotent(t *testing.T) {
	f := &run.Fake{}
	require.NoError(t, EnsureNAT(ctx, f))
	assert.Equal(t, []string{"nft list table ip hvm"}, f.Calls)
}

func TestEnsureNATCreatesTable(t *testing.T) {
	f := &run.Fake{Fail: map[string]error{"nft list table ip hvm": errors.New("No such file or directory")}}
	require.NoError(t, EnsureNAT(ctx, f))
	assert.Equal(t, []string{
		"nft list table ip hvm",
		"nft add table ip hvm",
		"nft add chain ip hvm postrouting { type nat hook postrouting priority 100 ; }",
		`nft add rule ip hvm postrouting ip saddr 172.16.0.0/16 oifname != "hvm*" masquerade`,
	}, f.Calls)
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

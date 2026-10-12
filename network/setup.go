package network

import (
	"context"
	"strconv"
	"strings"

	"github.com/kenaucly/hvm/internal/run"
)

// Setup (re)creates the VM's tap device, owned by ownerUID, with the host
// address assigned, and enables IPv4 forwarding. Any existing tap of the same
// name is removed first. It does not roll back on failure.
func Setup(ctx context.Context, r run.Runner, p Plan, ownerUID int) error {
	if err := Teardown(ctx, r, p); err != nil {
		return err
	}
	cmds := [][]string{
		{"ip", "tuntap", "add", "dev", p.Tap, "mode", "tap", "user", strconv.Itoa(ownerUID)},
		{"ip", "addr", "add", p.HostAddr.String(), "dev", p.Tap},
		{"ip", "link", "set", "dev", p.Tap, "up"},
		{"sysctl", "-w", "net.ipv4.ip_forward=1"},
	}
	return runAll(ctx, r, cmds)
}

// Teardown deletes the VM's tap device. A missing device counts as success.
func Teardown(ctx context.Context, r run.Runner, p Plan) error {
	err := r.Run(ctx, "ip", "link", "del", p.Tap)
	if err != nil && strings.Contains(err.Error(), "Cannot find device") {
		return nil
	}
	return err
}

// EnsureNAT creates the "ip hvm" nftables table that masquerades guest
// traffic leaving the host, unless the table already exists.
func EnsureNAT(ctx context.Context, r run.Runner) error {
	if r.Run(ctx, "nft", "list", "table", "ip", "hvm") == nil {
		return nil
	}
	cmds := [][]string{
		{"nft", "add", "table", "ip", "hvm"},
		{"nft", "add", "chain", "ip", "hvm", "postrouting", "{", "type", "nat", "hook", "postrouting", "priority", "100", ";", "}"},
		{"nft", "add", "rule", "ip", "hvm", "postrouting", "ip", "saddr", "172.16.0.0/16", "oifname", "!=", `"hvm*"`, "masquerade"},
	}
	return runAll(ctx, r, cmds)
}

// dockerUserRules are the DOCKER-USER rule specs that let guest traffic pass
// Docker's FORWARD drop policy.
var dockerUserRules = [][]string{
	{"-i", "hvm+", "-j", "ACCEPT"},
	{"-o", "hvm+", "-m", "conntrack", "--ctstate", "RELATED,ESTABLISHED", "-j", "ACCEPT"},
}

// AllowForwardThroughDocker inserts the DOCKER-USER rules that are missing.
// It does nothing when the DOCKER-USER chain does not exist (no Docker).
func AllowForwardThroughDocker(ctx context.Context, r run.Runner) error {
	if r.Run(ctx, "iptables", "-n", "-L", "DOCKER-USER") != nil {
		return nil
	}
	for _, spec := range dockerUserRules {
		if r.Run(ctx, "iptables", append([]string{"-C", "DOCKER-USER"}, spec...)...) == nil {
			continue
		}
		if err := r.Run(ctx, "iptables", append([]string{"-I", "DOCKER-USER"}, spec...)...); err != nil {
			return err
		}
	}
	return nil
}

// runAll runs each command in order, stopping at the first error.
func runAll(ctx context.Context, r run.Runner, cmds [][]string) error {
	for _, c := range cmds {
		if err := r.Run(ctx, c[0], c[1:]...); err != nil {
			return err
		}
	}
	return nil
}

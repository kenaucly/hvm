package network

import (
	"context"
	"strconv"
	"strings"

	"github.com/kenaucly/hvm/internal/run"
)

// Setup (re)creates the VM's tap device, owned by ownerUID, with p.HostMAC as
// its address and the host address assigned, and enables IPv4 forwarding.
// Any existing tap of the same name is removed first. The tap's MAC is fixed
// rather than random because a guest resumed from a snapshot keeps the
// gateway's MAC in its neighbour table: a tap with a new one would drop the
// guest's frames until that entry expired. It does not roll back on failure.
func Setup(ctx context.Context, r run.Runner, p Plan, ownerUID int) error {
	if err := Teardown(ctx, r, p); err != nil {
		return err
	}
	cmds := [][]string{
		{"ip", "tuntap", "add", "dev", p.Tap, "mode", "tap", "user", strconv.Itoa(ownerUID)},
		{"ip", "link", "set", "dev", p.Tap, "address", p.HostMAC},
		{"ip", "addr", "add", p.HostAddr.String(), "dev", p.Tap},
		{"ip", "link", "set", "dev", p.Tap, "up"},
		{"sysctl", "-w", "net.ipv4.ip_forward=1"},
	}
	return runAll(ctx, r, cmds)
}

// Teardown deletes the VM's tap device. A missing device counts as success.
// It does not touch the owners set: see RevokeOwner.
func Teardown(ctx context.Context, r run.Runner, p Plan) error {
	err := r.Run(ctx, "ip", "link", "del", p.Tap)
	if err != nil && strings.Contains(err.Error(), "Cannot find device") {
		return nil
	}
	return err
}

// chain is one chain of the "ip hvm" nftables table, with its rules.
type chain struct {
	name  string
	def   string // the chain's hook and priority, in nft syntax
	rules []string
}

// policy is the "ip hvm" table: the guest NAT plus the policy between guests,
// the host and the rest of the network. All four chains have policy accept
// and act only on hvm* interfaces, so other traffic on the host is untouched:
//
//   - postrouting masquerades guest traffic leaving the host.
//   - forward drops traffic between guests and anything else forwarded
//     into a guest that is not a reply, so one workspace cannot reach
//     another and nothing routes into a guest from outside the host.
//   - input lets a guest ping its gateway and get replies, and drops every
//     other connection a guest opens to the host itself: on a shared host
//     the host's services belong to other users too.
//   - output lets root and the workspace's owner (the owners set, kept by
//     AllowOwner and RevokeOwner) reach the guest and drops other local
//     users.
var policy = []chain{
	{"postrouting", "type nat hook postrouting priority 100", []string{
		`ip saddr 172.16.0.0/16 oifname != "hvm*" masquerade`,
	}},
	{"forward", "type filter hook forward priority 0", []string{
		`iifname "hvm*" oifname "hvm*" drop`,
		`oifname "hvm*" ct state established,related accept`,
		`oifname "hvm*" drop`,
	}},
	{"input", "type filter hook input priority 0", []string{
		`iifname "hvm*" ct state established,related accept`,
		`iifname "hvm*" icmp type echo-request accept`,
		`iifname "hvm*" drop`,
	}},
	{"output", "type filter hook output priority 0", []string{
		`oifname "hvm*" ct state established,related accept`,
		`oifname "hvm*" meta skuid 0 accept`,
		`oifname . meta skuid @owners accept`,
		`oifname "hvm*" drop`,
	}},
}

// EnsurePolicy creates the "ip hvm" nftables table, its owners set and each
// chain of policy that is missing. It is safe to call on every start: a
// chain that exists is left alone, so a host upgraded from a table that
// held only the NAT chain gains the others.
func EnsurePolicy(ctx context.Context, r run.Runner) error {
	cmds := [][]string{
		{"nft", "add", "table", "ip", "hvm"},
		{"nft", "add", "set", "ip", "hvm", "owners", "{", "type", "ifname", ".", "uid", ";", "}"},
	}
	if err := runAll(ctx, r, cmds); err != nil {
		return err
	}
	for _, c := range policy {
		if r.Run(ctx, "nft", "list", "chain", "ip", "hvm", c.name) == nil {
			continue
		}
		cmds := [][]string{append([]string{"nft", "add", "chain", "ip", "hvm", c.name, "{"}, append(strings.Fields(c.def), ";", "}")...)}
		for _, rule := range c.rules {
			cmds = append(cmds, append([]string{"nft", "add", "rule", "ip", "hvm", c.name}, strings.Fields(rule)...))
		}
		if err := runAll(ctx, r, cmds); err != nil {
			return err
		}
	}
	return nil
}

// AllowOwner lets ownerUID's processes on the host reach the VM on p.Tap by
// adding the pair to the owners set. Adding a pair that is present is not an
// error. EnsurePolicy must have run.
func AllowOwner(ctx context.Context, r run.Runner, p Plan, ownerUID int) error {
	return r.Run(ctx, "nft", "add", "element", "ip", "hvm", "owners", "{", `"`+p.Tap+`"`, ".", strconv.Itoa(ownerUID), "}")
}

// RevokeOwner undoes AllowOwner. A pair, set or table that is missing counts
// as success.
func RevokeOwner(ctx context.Context, r run.Runner, p Plan, ownerUID int) error {
	err := r.Run(ctx, "nft", "delete", "element", "ip", "hvm", "owners", "{", `"`+p.Tap+`"`, ".", strconv.Itoa(ownerUID), "}")
	if err != nil && strings.Contains(err.Error(), "No such file or directory") {
		return nil
	}
	return err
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

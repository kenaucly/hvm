// Package network plans per-VM guest addressing and configures the host-side
// tap device, NAT and Docker forwarding rules.
package network

import (
	"fmt"
	"net/netip"
)

// MaxIndex is the largest VM index: 172.16.0.0/16 holds 16384 /30 subnets.
const MaxIndex = 16383

// base is the start of the guest network 172.16.0.0/16.
var base = netip.AddrFrom4([4]byte{172, 16, 0, 0})

// Plan is the deterministic network layout for one VM.
type Plan struct {
	Index     int
	Tap       string       // "hvm<Index>"
	HostAddr  netip.Prefix // base + 4*Index + 1, /30
	GuestAddr netip.Prefix // base + 4*Index + 2, /30
	Gateway   netip.Addr   // HostAddr.Addr()
	MAC       string       // "06:00:" + the 4 guest IPv4 bytes as uppercase hex, colon-separated
	HostMAC   string       // the tap's: "06:01:" + the 4 host IPv4 bytes, as MAC
}

// PlanFor returns the network plan for VM index (0..MaxIndex).
func PlanFor(index int) (Plan, error) {
	if index < 0 || index > MaxIndex {
		return Plan{}, fmt.Errorf("network index %d out of range 0..%d", index, MaxIndex)
	}
	host := offset(4*index + 1)
	guest := offset(4*index + 2)
	g, h := guest.As4(), host.As4()
	return Plan{
		Index:     index,
		Tap:       fmt.Sprintf("hvm%d", index),
		HostAddr:  netip.PrefixFrom(host, 30),
		GuestAddr: netip.PrefixFrom(guest, 30),
		Gateway:   host,
		MAC:       fmt.Sprintf("06:00:%02X:%02X:%02X:%02X", g[0], g[1], g[2], g[3]),
		HostMAC:   fmt.Sprintf("06:01:%02X:%02X:%02X:%02X", h[0], h[1], h[2], h[3]),
	}, nil
}

// offset returns base + n, for n below 65536.
func offset(n int) netip.Addr {
	b := base.As4()
	b[2] += byte(n >> 8)
	b[3] += byte(n)
	return netip.AddrFrom4(b)
}

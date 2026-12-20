// Package dhcp implements the built-in DHCP, DNS & NAT gateway
// ("Head-Node Mode", docs/DHCP_GATEWAY.md): an opt-in (FF_DHCP_ENABLED=true,
// off by default) managed dnsmasq subprocess strictly bound to an
// operator-specified cluster NIC, optional cluster-IP assignment, and scoped
// NAT masquerade in dedicated FASTFARM_* iptables chains.
//
// All host-mutating operations (ip, iptables, dnsmasq, the raw-socket
// conflict probe) sit behind injectable seams so the guardrail, config-
// rendering, lease-parsing, and NAT lifecycle suites run hermetically under
// `go test -race` with zero root/network privileges (decision D7).
package dhcp

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"net"
	"time"
)

// DefaultLeaseTime is the FF_DHCP_LEASE_TIME default (docs/DHCP_GATEWAY.md §4).
const DefaultLeaseTime = 12 * time.Hour

// Config is the resolved Head-Node Mode configuration. It is filled from the
// FF_DHCP_* environment variables by cmd/fastfarm (Track B) and validated by
// Resolve in guardrails.go before anything touches the host.
type Config struct {
	// Interface is FF_DHCP_INTERFACE: the isolated cluster NIC (e.g. enp2s0).
	// Required when enabled — never auto-detected (guardrail 2).
	Interface string
	// CIDR is FF_DHCP_CIDR (e.g. "10.77.0.1/24"): when set, the address is
	// (re)assigned to Interface on startup; when empty, the existing IPv4 on
	// Interface is used (decision D3).
	CIDR string
	// RangeStart / RangeEnd are FF_DHCP_RANGE_START / FF_DHCP_RANGE_END.
	// Empty defaults to the pool computed by DefaultPool (subnet .50–.250
	// for /24).
	RangeStart string
	RangeEnd   string
	// LeaseTime is FF_DHCP_LEASE_TIME (default DefaultLeaseTime).
	LeaseTime time.Duration
	// NAT enables ip_forward + the MASQUERADE/FORWARD rules (FF_DHCP_NAT,
	// default true when DHCP is enabled; false for airgapped labs).
	NAT bool
	// Upstream is FF_DHCP_UPSTREAM: the NAT egress NIC. Empty auto-resolves
	// to the default-route interface. Must differ from Interface when NAT
	// is on.
	Upstream string
	// DNSServers are the upstream resolvers dnsmasq forwards to
	// (FF_DHCP_DNS; empty → caller resolved host /etc/resolv.conf).
	DNSServers []string
	// AllowDefaultRoute is the FF_DHCP_ALLOW_DEFAULT_ROUTE danger override
	// (guardrail 3 bypass for single-NIC airgapped switches).
	AllowDefaultRoute bool
	// SkipConflictCheck is the FF_DHCP_SKIP_CONFLICT_CHECK danger override
	// (guardrail 4 bypass).
	SkipConflictCheck bool
	// DataDir is the FF_DATA_DIR root; the gateway keeps its dnsmasq config
	// and lease file under <DataDir>/dhcp/.
	DataDir string
}

// dhcpDir is the subdirectory of DataDir holding the generated dnsmasq
// config and the persistent lease file (docs/DHCP_GATEWAY.md §4).
const dhcpDir = "dhcp"

// ConfFileName is the generated dnsmasq config file name inside dhcpDir.
const ConfFileName = "dnsmasq.conf"

// LeaseFileName is the persistent dnsmasq lease file name inside dhcpDir
// (docs/DHCP_GATEWAY.md §4: /data/dhcp/dnsmasq.leases).
const LeaseFileName = "dnsmasq.leases"

// Bootfile names served via RFC 4578 Option 93 tagging + Option 175 iPXE
// loop-breaking (must stay in sync with internal/pxe/health.go,
// internal/pxe/autoexec.go, and docs/MIXED_ARCH_PXE.md §3).
const (
	BootfileAutoexec = "autoexec.ipxe" // Option 175 (already in iPXE; breaks BIOS chainload loop)
	BootfileBIOS     = "undionly.kpxe"
	BootfileUEFIX86  = "ipxe-x86_64.efi" // Option 93 client-arch 7 or 9
	BootfileUEFIARM  = "ipxe-arm64.efi"  // Option 93 client-arch 11
)

// validate checks the config fields that can be validated without touching
// the host (the guardrail battery in guardrails.go does the rest).
func (c Config) validate() error {
	if c.LeaseTime <= 0 {
		return fmt.Errorf("dhcp: FF_DHCP_LEASE_TIME must be positive")
	}
	return nil
}

// DefaultPool computes the default DHCP pool for subnet using 32-bit
// arithmetic: network+50 through min(network+250, broadcast−1) — exactly
// ".50–.250" for a /24 (docs/DHCP_GATEWAY.md §4). Subnets too small to hold
// offset 50 (prefixes longer than /26… anything where base+50 > broadcast−1)
// return an error rather than an empty pool.
func DefaultPool(subnet *net.IPNet) (start, end net.IP, err error) {
	v4 := subnet.IP.To4()
	if v4 == nil {
		return nil, nil, fmt.Errorf("dhcp: cluster subnet %s is not IPv4", subnet)
	}
	// Derive the 32-bit mask from the IPNet mask.
	maskUint, ok := maskToUint32(subnet.Mask)
	if !ok {
		return nil, nil, fmt.Errorf("dhcp: cluster subnet %s has unsupported mask width", subnet)
	}
	base := binary.BigEndian.Uint32(v4) & maskUint
	broadcast := base | ^maskUint
	lastHost := uint64(broadcast) - 1 // broadcast−1 is the last assignable address

	startOff, endOff := uint64(50), uint64(250)
	if uint64(base)+startOff > lastHost {
		return nil, nil, fmt.Errorf("dhcp: default pool (network+50) does not fit in cluster subnet %s", subnet)
	}
	endOff = min(endOff, lastHost-uint64(base))

	start = make(net.IP, 4)
	end = make(net.IP, 4)
	binary.BigEndian.PutUint32(start, base+uint32(startOff))
	binary.BigEndian.PutUint32(end, base+uint32(endOff))
	return start, end, nil
}

// min returns the smaller of two uint64 values (Go 1.21 builtin kept explicit
// for readability at the clamp site above).
func min(a, b uint64) uint64 {
	if a < b {
		return a
	}
	return b
}

// validateRange checks the resolved pool against the cluster subnet and the
// gateway IP: both bounds must be inside the subnet, start ≤ end, and neither
// may equal the gateway (docs/DHCP_GATEWAY.md §4 "Validation").
func validateRange(startIP, endIP, gateway net.IP, subnet *net.IPNet) error {
	if !subnet.Contains(startIP) {
		return fmt.Errorf("dhcp: FF_DHCP_RANGE_START %s is outside cluster subnet %s", startIP, subnet)
	}
	if !subnet.Contains(endIP) {
		return fmt.Errorf("dhcp: FF_DHCP_RANGE_END %s is outside cluster subnet %s", endIP, subnet)
	}
	if bytes.Compare(startIP.To4(), endIP.To4()) > 0 {
		return fmt.Errorf("dhcp: FF_DHCP_RANGE_START %s must not exceed FF_DHCP_RANGE_END %s", startIP, endIP)
	}
	if startIP.Equal(gateway) || endIP.Equal(gateway) {
		return fmt.Errorf("dhcp: pool bounds must not equal the gateway IP %s", gateway)
	}
	return nil
}

// maskToUint32 renders an IPNet mask as a 32-bit big-endian uint (accepting
// both 4-byte and IPv4-mapped 16-byte masks).
func maskToUint32(m net.IPMask) (uint32, bool) {
	switch len(m) {
	case 4:
		return binary.BigEndian.Uint32(m), true
	case 16:
		return binary.BigEndian.Uint32(m[12:]), true
	default:
		return 0, false
	}
}

// networksOverlap reports whether two IPv4 subnets share any address (one
// contains the other, or their host ranges intersect). The test masks both
// bases with the broader of the two masks and compares: equal means overlap.
func networksOverlap(a, b *net.IPNet) bool {
	a4, b4 := a.IP.To4(), b.IP.To4()
	if a4 == nil || b4 == nil {
		return false
	}
	am, ok := maskToUint32(a.Mask)
	if !ok {
		return false
	}
	bm, ok := maskToUint32(b.Mask)
	if !ok {
		return false
	}
	broader := am
	if bitsOn(bm) < bitsOn(am) {
		broader = bm
	}
	ab := binary.BigEndian.Uint32(a4) & am
	bb := binary.BigEndian.Uint32(b4) & bm
	return (ab & broader) == (bb & broader)
}

// bitsOn counts the set bits of a 32-bit mask.
func bitsOn(m uint32) int {
	n := 0
	for m != 0 {
		n += int(m & 1)
		m >>= 1
	}
	return n
}

// FormatLeaseTime renders d in the compact dnsmasq lease-time notation
// (dnsmasq accepts a unit suffix, not Go's "12h0m0s" Duration.String()):
// whole days → "Nd", whole hours → "Nh", whole minutes → "Nm", else "Ns".
func FormatLeaseTime(d time.Duration) string {
	s := int64(d / time.Second)
	switch {
	case s%86400 == 0 && s > 0:
		return fmt.Sprintf("%dd", s/86400)
	case s%3600 == 0:
		return fmt.Sprintf("%dh", s/3600)
	case s%60 == 0:
		return fmt.Sprintf("%dm", s/60)
	default:
		return fmt.Sprintf("%ds", s)
	}
}

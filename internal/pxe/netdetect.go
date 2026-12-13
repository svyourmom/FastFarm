package pxe

import (
	"errors"
	"fmt"
	"net"
	"sort"
	"strings"
	"time"
)

// netdetect.go auto-detects the primary LAN interface + IPv4 that FastFarm
// advertises (DHCP Option 66 / Option 67 card, health bar) and binds its
// boot services to, unless an explicit FF_BIND_INTERFACE override is given
// (docs/DESIGN_SPEC.md §2, §8).
//
// The selection is deterministic and testable: real interface enumeration and
// the default-route probe sit behind injectable function types, so unit tests
// run entirely on fixture data without touching the host.

// Detection is the result of interface detection.
type Detection struct {
	// Interface is the chosen interface name (e.g. "enp3s0").
	Interface string
	// IP is the chosen IPv4 address in dotted-quad form.
	IP string
	// IPNet is the chosen address as a *net.IPNet (nil only if unset).
	IPNet *net.IPNet
	// Source is "override" when an explicit FF_BIND_INTERFACE value won,
	// "auto" when the heuristics picked the interface.
	Source string
}

// IfaceSnapshot is one network interface as observed by an Enumerator.
// It mirrors the fields of net.Interface that detection needs, so tests can
// build fixtures without real host interfaces.
type IfaceSnapshot struct {
	Name  string
	MAC   string
	Flags net.Flags
	Addrs []net.Addr
}

// Enumerator returns the host's interfaces. The default implementation is
// SystemEnumerator; tests inject fixture slices.
type Enumerator func() ([]IfaceSnapshot, error)

// RouteProbe reports the local IPv4 the kernel would source for off-link
// (default-route) traffic, or "" when it cannot be determined. The default
// implementation is DefaultRouteProbe; tests inject a fake.
type RouteProbe func() string

const (
	// DefaultRouteProbeTarget is an off-link TEST-NET-1 address: a UDP dial
	// sends no packets, it only asks the kernel to pick a source address via
	// the routing table.
	DefaultRouteProbeTarget  = "192.0.2.1:9"
	defaultRouteProbeTimeout = 500 * time.Millisecond
)

// SystemEnumerator enumerates real host interfaces via net.Interfaces.
func SystemEnumerator() ([]IfaceSnapshot, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	out := make([]IfaceSnapshot, 0, len(ifaces))
	for _, ifi := range ifaces {
		addrs, err := ifi.Addrs()
		if err != nil {
			addrs = nil // best effort: keep the interface, addresses unknown
		}
		out = append(out, IfaceSnapshot{Name: ifi.Name, MAC: ifi.HardwareAddr.String(), Flags: ifi.Flags, Addrs: addrs})
	}
	return out, nil
}

// DefaultRouteProbe dials an off-link UDP address (no packets are sent) and
// returns the local IPv4 the kernel would use, or "" on any failure.
func DefaultRouteProbe() string {
	conn, err := net.DialTimeout("udp4", DefaultRouteProbeTarget, defaultRouteProbeTimeout)
	if err != nil {
		return ""
	}
	defer conn.Close()
	host, _, err := net.SplitHostPort(conn.LocalAddr().String())
	if err != nil {
		return ""
	}
	return host
}

// Detect auto-detects the primary LAN interface and IPv4, honoring an
// explicit override (the FF_BIND_INTERFACE value; "" means auto-detect).
func Detect(bindInterface string) (Detection, error) {
	return detect(bindInterface, SystemEnumerator, DefaultRouteProbe)
}

// detect is the testable core of Detect: enumeration and route probing are
// injected. Skip rules (docs/WORK_PLAN.md §4 Track 1D): loopback, docker*,
// veth*, br-*, tailscale*, zero/169.254 addresses, and down interfaces.
func detect(bindInterface string, enum Enumerator, probe RouteProbe) (Detection, error) {
	snaps, err := enum()
	if err != nil {
		return Detection{}, fmt.Errorf("pxe: enumerate interfaces: %w", err)
	}

	// Explicit override wins outright: the operator asked for this interface
	// by name, so the name-based skip list does not apply. It still must
	// exist and carry a usable IPv4.
	if bindInterface != "" {
		for _, sn := range snaps {
			if sn.Name != bindInterface {
				continue
			}
			ip, ipn, ok := pickAddress(sn)
			if !ok {
				return Detection{}, fmt.Errorf("pxe: FF_BIND_INTERFACE=%q: interface has no usable IPv4 address (skipping zero/link-local)", bindInterface)
			}
			return Detection{Interface: sn.Name, IP: ip.String(), IPNet: ipn, Source: "override"}, nil
		}
		return Detection{}, fmt.Errorf("pxe: FF_BIND_INTERFACE=%q: interface not found", bindInterface)
	}

	routeIP := ""
	if probe != nil {
		routeIP = probe()
	}

	type candidate struct {
		name    string
		ip      net.IP
		ipn     *net.IPNet
		private bool
		running bool
		route   bool // owns the kernel's default-route source address
	}
	var cands []candidate
	for _, sn := range snaps {
		if shouldSkipName(sn.Name) || sn.Flags&net.FlagUp == 0 {
			continue
		}
		ip, ipn, ok := pickAddress(sn)
		if !ok {
			continue
		}
		cands = append(cands, candidate{
			name:    sn.Name,
			ip:      ip,
			ipn:     ipn,
			private: ip.IsPrivate(),
			running: sn.Flags&net.FlagRunning != 0,
			route:   routeIP != "" && ownsIP(sn, routeIP),
		})
	}
	if len(cands) == 0 {
		return Detection{}, errors.New("pxe: no usable LAN interface with a non-link-local IPv4 address found")
	}

	// Deterministic ranking: default-route owner first, then private RFC1918,
	// then interfaces with carrier, then name ascending (stable tie-break).
	sort.SliceStable(cands, func(i, j int) bool {
		a, b := cands[i], cands[j]
		if a.route != b.route {
			return a.route
		}
		if a.private != b.private {
			return a.private
		}
		if a.running != b.running {
			return a.running
		}
		return a.name < b.name
	})
	best := cands[0]
	return Detection{Interface: best.name, IP: best.ip.String(), IPNet: best.ipn, Source: "auto"}, nil
}

// shouldSkipName reports whether an interface name is excluded from
// auto-detection (virtual/container/VPN interfaces that are never the
// primary LAN).
func shouldSkipName(name string) bool {
	if name == "lo" {
		return true
	}
	for _, prefix := range []string{"docker", "veth", "br-", "tailscale"} {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

// pickAddress chooses the best usable IPv4 of one interface: non-zero,
// non-loopback, non-link-local (169.254/16), preferring private RFC1918
// addresses; ties are broken by IP string order for determinism.
func pickAddress(sn IfaceSnapshot) (net.IP, *net.IPNet, bool) {
	var best net.IP
	var bestNet *net.IPNet
	bestPrivate := false
	for _, addr := range sn.Addrs {
		ipn, ok := addr.(*net.IPNet)
		if !ok {
			continue
		}
		ip := ipn.IP.To4()
		if ip == nil {
			continue // IPv4 only (contract: Option 66 is an IPv4)
		}
		if ip.IsUnspecified() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsMulticast() {
			continue
		}
		private := ip.IsPrivate()
		if best == nil || private && !bestPrivate || private == bestPrivate && ip.String() < best.String() {
			best, bestNet, bestPrivate = ip, ipn, private
		}
	}
	return best, bestNet, best != nil
}

// ownsIP reports whether the snapshot carries the given IPv4 string.
func ownsIP(sn IfaceSnapshot, ipStr string) bool {
	for _, addr := range sn.Addrs {
		ipn, ok := addr.(*net.IPNet)
		if !ok {
			continue
		}
		if ip := ipn.IP.To4(); ip != nil && ip.String() == ipStr {
			return true
		}
	}
	return false
}

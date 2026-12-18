package dhcp

import (
	"net"
	"strings"
	"testing"
	"time"
)

func TestDefaultPoolSlash24(t *testing.T) {
	_, subnet, err := net.ParseCIDR("10.77.0.1/24")
	if err != nil {
		t.Fatal(err)
	}
	start, end, err := DefaultPool(subnet)
	if err != nil {
		t.Fatal(err)
	}
	if start.String() != "10.77.0.50" || end.String() != "10.77.0.250" {
		t.Fatalf("got %s–%s, want 10.77.0.50–10.77.0.250", start, end)
	}
}

func TestDefaultPoolNonNetworkBase(t *testing.T) {
	// A host-form CIDR must still produce the network-relative pool.
	_, subnet, err := net.ParseCIDR("192.168.5.137/24")
	if err != nil {
		t.Fatal(err)
	}
	start, end, err := DefaultPool(subnet)
	if err != nil {
		t.Fatal(err)
	}
	if start.String() != "192.168.5.50" || end.String() != "192.168.5.250" {
		t.Fatalf("got %s–%s, want 192.168.5.50–192.168.5.250", start, end)
	}
}

func TestDefaultPoolClampSmallerSubnets(t *testing.T) {
	cases := []struct {
		cidr    string
		wantEnd string
		wantErr bool
	}{
		{cidr: "10.0.0.1/25", wantEnd: "10.0.0.126"}, // broadcast−1 clamp
		{cidr: "10.0.0.1/26", wantEnd: "10.0.0.62"},  // broadcast−1 clamp
		{cidr: "10.0.0.1/28", wantErr: true},         // network+50 does not fit
	}
	for _, tc := range cases {
		_, subnet, err := net.ParseCIDR(tc.cidr)
		if err != nil {
			t.Fatal(err)
		}
		start, end, err := DefaultPool(subnet)
		if tc.wantErr {
			if err == nil {
				t.Fatalf("%s: expected error, got pool %s–%s", tc.cidr, start, end)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s: %v", tc.cidr, err)
		}
		if start.String() != "10.0.0.50" {
			t.Fatalf("%s: start = %s, want 10.0.0.50", tc.cidr, start)
		}
		if end.String() != tc.wantEnd {
			t.Fatalf("%s: end = %s, want %s", tc.cidr, end, tc.wantEnd)
		}
	}
}

func TestValidateRange(t *testing.T) {
	_, subnet, err := net.ParseCIDR("10.77.0.1/24")
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name       string
		start, end string
		gateway    string
		wantErr    string
	}{
		{name: "valid", start: "10.77.0.50", end: "10.77.0.250", gateway: "10.77.0.1"},
		{name: "outside subnet", start: "192.168.1.50", end: "10.77.0.250", gateway: "10.77.0.1", wantErr: "outside cluster subnet"},
		{name: "end outside", start: "10.77.0.50", end: "192.168.1.250", gateway: "10.77.0.1", wantErr: "outside cluster subnet"},
		{name: "start after end", start: "10.77.0.200", end: "10.77.0.100", gateway: "10.77.0.1", wantErr: "must not exceed"},
		{name: "start is gateway", start: "10.77.0.1", end: "10.77.0.250", gateway: "10.77.0.1", wantErr: "gateway IP"},
		// Mid-subnet gateway: start < end passes the ordering check, so the
		// gateway check is what fires (the gateway sits at the subnet base
		// in every other case, where ordering would fire first).
		{name: "end is gateway", start: "10.77.0.50", end: "10.77.0.100", gateway: "10.77.0.100", wantErr: "gateway IP"},
	}
	for _, tc := range cases {
		err := validateRange(net.ParseIP(tc.start), net.ParseIP(tc.end), net.ParseIP(tc.gateway), subnet)
		if tc.wantErr == "" {
			if err != nil {
				t.Fatalf("%s: unexpected error: %v", tc.name, err)
			}
			continue
		}
		if err == nil {
			t.Fatalf("%s: expected error containing %q", tc.name, tc.wantErr)
		}
		if !strings.Contains(err.Error(), tc.wantErr) {
			t.Fatalf("%s: error %q does not contain %q", tc.name, err, tc.wantErr)
		}
	}
}

func TestFormatLeaseTime(t *testing.T) {
	cases := []struct {
		d    time.Duration
		want string
	}{
		{12 * time.Hour, "12h"},
		{24 * time.Hour, "1d"},
		{90 * time.Minute, "90m"},
		{45 * time.Second, "45s"},
		{time.Hour, "1h"},
	}
	for _, tc := range cases {
		if got := FormatLeaseTime(tc.d); got != tc.want {
			t.Fatalf("FormatLeaseTime(%v) = %q, want %q", tc.d, got, tc.want)
		}
	}
}

func TestNetworksOverlap(t *testing.T) {
	mustNet := func(cidr string) *net.IPNet {
		_, n, err := net.ParseCIDR(cidr)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	cases := []struct {
		a, b string
		want bool
	}{
		{"10.77.0.0/24", "192.168.1.0/24", false},
		{"10.77.0.0/24", "10.77.0.0/24", true},
		{"10.77.0.0/24", "10.77.0.0/16", true},  // /24 inside /16
		{"10.77.0.0/16", "10.77.0.0/24", true},  // symmetric
		{"10.77.0.0/16", "10.78.0.0/16", false}, // adjacent, no overlap
		{"192.168.1.0/24", "192.168.0.0/16", true},
		{"10.0.0.0/8", "11.0.0.0/8", false},
		{"10.77.0.0/24", "10.77.0.128/25", true},
	}
	for _, tc := range cases {
		if got := networksOverlap(mustNet(tc.a), mustNet(tc.b)); got != tc.want {
			t.Fatalf("overlap(%s, %s) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
}

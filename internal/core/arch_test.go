package core

import "testing"

// TestNormalizeArch pins the frozen normalization table from
// docs/PLANS/mixed-arch-pxe.md Track 0 / D4: only the two 64-bit arches
// (plus their common buildarch / uname -m spellings) are accepted; true
// 32-bit and unknown values are rejected so callers can serve
// ScriptArchMissing instead of guessing.
func TestNormalizeArch(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
		ok   bool
	}{
		{name: "canonical x86_64", in: "x86_64", want: ArchX86_64, ok: true},
		{name: "canonical arm64", in: "arm64", want: ArchARM64, ok: true},
		{name: "buildarch x86 alias", in: "x86", want: ArchX86_64, ok: true},
		{name: "oci amd64 alias", in: "amd64", want: ArchX86_64, ok: true},
		{name: "uname aarch64 alias", in: "aarch64", want: ArchARM64, ok: true},
		{name: "case insensitive", in: "AARCH64", want: ArchARM64, ok: true},
		{name: "surrounding whitespace", in: "  x86_64\n", want: ArchX86_64, ok: true},
		{name: "empty rejected", in: "", ok: false},
		{name: "whitespace only rejected", in: "   ", ok: false},
		{name: "true 32-bit x86 rejected", in: "i386", ok: false},
		{name: "32-bit ARM rejected", in: "arm32", ok: false},
		{name: "ARMv7 rejected", in: "armv7l", ok: false},
		{name: "garbage rejected", in: "riscv64", ok: false},
		{name: "near-miss rejected", in: "x86_32", ok: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := NormalizeArch(tc.in)
			if ok != tc.ok {
				t.Fatalf("NormalizeArch(%q) ok = %v, want %v", tc.in, ok, tc.ok)
			}
			if got != tc.want {
				t.Fatalf("NormalizeArch(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// TestSupportedArches pins the canonical arch list and its ordering; the
// health payload, bundle seeder, and error-script diagnostics all iterate it.
func TestSupportedArches(t *testing.T) {
	want := []string{"x86_64", "arm64"}
	if len(SupportedArches) != len(want) {
		t.Fatalf("SupportedArches = %v, want %v", SupportedArches, want)
	}
	for i, a := range want {
		if SupportedArches[i] != a {
			t.Fatalf("SupportedArches = %v, want %v", SupportedArches, want)
		}
	}
	// Every supported arch must normalize to itself.
	for _, a := range SupportedArches {
		got, ok := NormalizeArch(a)
		if !ok || got != a {
			t.Errorf("NormalizeArch(%q) = %q, %v; want %q, true", a, got, ok, a)
		}
	}
}

package pxe

import (
	"strings"
	"testing"
)

func TestAutoexecName(t *testing.T) {
	if AutoexecName != "autoexec.ipxe" {
		t.Errorf("AutoexecName = %q, want %q (iPXE looks for this exact name)", AutoexecName, "autoexec.ipxe")
	}
}

func TestRenderAutoexec(t *testing.T) {
	got := RenderAutoexec("8080")
	if !strings.HasPrefix(got, "#!ipxe\n") {
		t.Fatalf("script must start with the #!ipxe magic line:\n%s", got)
	}
	// The command block is the contract; the comment header may change
	// freely, so compare only the non-comment lines.
	want := "#!ipxe\n" +
		"set fastfarm-port 8080\n" +
		"dhcp\n" +
		"isset ${next-server} || exit 1\n" +
		"set arch ${buildarch}\n" +
		"iseq ${buildarch} i386 && cpuid --ext 29 && set arch x86_64 ||\n" +
		"chain http://${next-server}:${fastfarm-port}/boot/${mac:hexraw}.ipxe?arch=${arch}"
	if cmds := commandLines(got); cmds != want {
		t.Fatalf("autoexec command block mismatch\ngot:\n%s\nwant:\n%s", cmds, want)
	}
}

// TestRenderAutoexecArchPromotion pins the mixed-arch boot chain
// (docs/PLANS/mixed-arch-pxe.md D4): the arch is seeded from ${buildarch},
// the i386 (Legacy BIOS) build is promoted with the documented
// "cpuid --ext 29" long-mode check, and the chain line — which always
// runs, carrying ?arch=${arch} — is the final command. The trailing "||"
// on the promotion line runs an empty command ("do nothing,
// successfully") whenever iseq/cpuid fails or is skipped, so a failed
// check can never abort the script before the chain line.
func TestRenderAutoexecArchPromotion(t *testing.T) {
	got := RenderAutoexec("8080")
	for _, want := range []string{
		"set arch ${buildarch}\n",
		"iseq ${buildarch} i386 && cpuid --ext 29 && set arch x86_64 ||\n",
		".ipxe?arch=${arch}",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("autoexec missing %q:\n%s", want, got)
		}
	}
	cmds := strings.Split(strings.TrimRight(commandLines(got), "\n"), "\n")
	if last := cmds[len(cmds)-1]; !strings.HasPrefix(last, "chain ") {
		t.Errorf("chain line must be the last command, got %q", last)
	}
}

func TestRenderAutoexecPortInterpolation(t *testing.T) {
	got := RenderAutoexec("9090")
	if !strings.Contains(got, "set fastfarm-port 9090\n") {
		t.Errorf("port not baked into script:\n%s", got)
	}
	if strings.Contains(got, "8080") {
		t.Errorf("stale port in script:\n%s", got)
	}
}

func TestRenderAutoexecDeterministic(t *testing.T) {
	if a, b := RenderAutoexec("8080"), RenderAutoexec("8080"); a != b {
		t.Errorf("render is not deterministic:\n%s\n!=\n%s", a, b)
	}
}

// commandLines strips comment lines (everything after the #!ipxe magic
// line that starts with #) so tests can pin the command block only.
func commandLines(script string) string {
	lines := strings.Split(script, "\n")
	out := make([]string, 0, len(lines))
	for i, line := range lines {
		if i > 0 && strings.HasPrefix(line, "#") {
			continue
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

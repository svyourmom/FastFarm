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
		"chain http://${next-server}:${fastfarm-port}/boot/${mac:hexraw}.ipxe"
	if cmds := commandLines(got); cmds != want {
		t.Fatalf("autoexec command block mismatch\ngot:\n%s\nwant:\n%s", cmds, want)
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

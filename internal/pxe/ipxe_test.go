package pxe

import (
	"strings"
	"testing"

	"github.com/svyourmom/fastfarm/internal/core"
)

func TestRenderDiscovery(t *testing.T) {
	got := RenderDiscovery(DiscoveryParams{
		BaseURL:    "http://192.168.1.50:8080",
		KernelPath: "/assets/discovery/vmlinuz",
		InitrdPath: "/assets/discovery/initrd.img",
		KernelArgs: "console=ttyS0 fastfarm.role=discovery",
	})
	want := "#!ipxe\n" +
		"kernel http://192.168.1.50:8080/assets/discovery/vmlinuz console=ttyS0 fastfarm.role=discovery\n" +
		"initrd http://192.168.1.50:8080/assets/discovery/initrd.img\n" +
		"boot"
	if got != want {
		t.Fatalf("discovery script mismatch\ngot:\n%s\nwant:\n%s", got, want)
	}
}

func TestRenderDiscoveryNoArgs(t *testing.T) {
	got := RenderDiscovery(DiscoveryParams{
		BaseURL:    "http://10.0.0.5:8080",
		KernelPath: "assets/discovery/vmlinuz", // no leading slash
		InitrdPath: "assets/discovery/initrd.img",
	})
	want := "#!ipxe\n" +
		"kernel http://10.0.0.5:8080/assets/discovery/vmlinuz\n" +
		"initrd http://10.0.0.5:8080/assets/discovery/initrd.img\n" +
		"boot"
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
	if strings.Contains(got, "kernel http://10.0.0.5:8080/assets/discovery/vmlinuz ") {
		t.Fatal("trailing space after URL when args empty")
	}
}

func TestRenderImageWithKernelArgs(t *testing.T) {
	got := RenderImage(ImageParams{
		KernelURL:  "http://192.168.1.50:8080/assets/img-42/vmlinuz",
		InitrdURL:  "http://192.168.1.50:8080/assets/img-42/initrd.img",
		RootfsURL:  "http://192.168.1.50:8080/assets/img-42/rootfs.squashfs",
		KernelArgs: "console=ttyS0 quiet",
	})
	want := "#!ipxe\n" +
		"kernel http://192.168.1.50:8080/assets/img-42/vmlinuz console=ttyS0 quiet rootfs=http://192.168.1.50:8080/assets/img-42/rootfs.squashfs\n" +
		"initrd http://192.168.1.50:8080/assets/img-42/initrd.img\n" +
		"boot"
	if got != want {
		t.Fatalf("image script mismatch\ngot:\n%s\nwant:\n%s", got, want)
	}
}

func TestRenderImageNoArgs(t *testing.T) {
	got := RenderImage(ImageParams{
		KernelURL: "http://h:8080/k",
		InitrdURL: "http://h:8080/i",
		RootfsURL: "http://h:8080/r.squashfs",
	})
	want := "#!ipxe\n" +
		"kernel http://h:8080/k rootfs=http://h:8080/r.squashfs\n" +
		"initrd http://h:8080/i\n" +
		"boot"
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestRenderImageNoRootfs(t *testing.T) {
	got := RenderImage(ImageParams{
		KernelURL:  "http://h:8080/k",
		InitrdURL:  "http://h:8080/i",
		KernelArgs: "quiet",
	})
	want := "#!ipxe\nkernel http://h:8080/k quiet\ninitrd http://h:8080/i\nboot"
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestRenderExitExact(t *testing.T) {
	// DESIGN_SPEC §4: disabled → exactly "#!ipxe\nexit", no trailing newline.
	got := RenderExit()
	if got != "#!ipxe\nexit" {
		t.Fatalf("disabled script must be exactly %q, got %q", "#!ipxe\nexit", got)
	}
	if strings.HasSuffix(got, "\n") {
		t.Fatal("exit script must not have a trailing newline")
	}
}

func TestRenderScriptDispatch(t *testing.T) {
	disc := DiscoveryParams{BaseURL: "http://b:8080", KernelPath: "/d/k", InitrdPath: "/d/i"}
	img := ImageParams{KernelURL: "http://b:8080/k", InitrdURL: "http://b:8080/i", RootfsURL: "http://b:8080/r"}

	if got := RenderScript(ScriptDiscovery, disc, img); got != RenderDiscovery(disc) {
		t.Fatal("discovery kind did not render discovery script")
	}
	if got := RenderScript(ScriptImage, disc, img); got != RenderImage(img) {
		t.Fatal("image kind did not render image script")
	}
	if got := RenderScript(ScriptExit, disc, img); got != "#!ipxe\nexit" {
		t.Fatal("exit kind did not render exit script")
	}
	// Unrecognized kind falls back to discovery (unknown MAC → Discovery OS).
	if got := RenderScript(ScriptKind("bogus"), disc, img); got != RenderDiscovery(disc) {
		t.Fatal("unknown kind did not fall back to discovery script")
	}
}

func TestResolveKind(t *testing.T) {
	tests := []struct {
		name     string
		status   core.NodeStatus
		hasImage bool
		want     ScriptKind
	}{
		{"disabled exits to local disk", core.StatusDisabled, true, ScriptExit},
		{"disabled exits even without image", core.StatusDisabled, false, ScriptExit},
		{"known node with image boots image", core.StatusBooting, true, ScriptImage},
		{"online node with image boots image", core.StatusOnline, true, ScriptImage},
		{"offline node with image boots image", core.StatusOffline, true, ScriptImage},
		{"unknown MAC (discovering) falls to discovery", core.StatusDiscovering, false, ScriptDiscovery},
		{"no image selected falls to discovery", core.StatusBooting, false, ScriptDiscovery},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := ResolveKind(tc.status, tc.hasImage); got != tc.want {
				t.Fatalf("ResolveKind(%q, %v) = %q, want %q", tc.status, tc.hasImage, got, tc.want)
			}
		})
	}
}

func TestJoinURL(t *testing.T) {
	tests := []struct{ base, p, want string }{
		{"http://h:8080", "/a/b", "http://h:8080/a/b"},
		{"http://h:8080/", "/a/b", "http://h:8080/a/b"},
		{"http://h:8080", "a/b", "http://h:8080/a/b"},
		{"http://h:8080/", "", "http://h:8080/"},
		{"http://h:8080", "http://other/x", "http://other/x"}, // absolute passes through
	}
	for _, tc := range tests {
		if got := JoinURL(tc.base, tc.p); got != tc.want {
			t.Fatalf("JoinURL(%q, %q) = %q, want %q", tc.base, tc.p, got, tc.want)
		}
	}
}

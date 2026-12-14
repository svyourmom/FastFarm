package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/svyourmom/fastfarm/internal/builder"
	"github.com/svyourmom/fastfarm/internal/core"
	"github.com/svyourmom/fastfarm/internal/store"
)

// TestBannerMatchesGettingStartedDoc renders the banner with the doc's own
// placeholder values and compares it, line for line, against the fenced
// block in docs/GETTING_STARTED.md ("What Happens Automatically on
// Startup"). Any drift between the printed banner and the documented one
// fails here.
func TestBannerMatchesGettingStartedDoc(t *testing.T) {
	doc, err := os.ReadFile(filepath.Join("..", "..", "docs", "GETTING_STARTED.md"))
	if err != nil {
		t.Fatalf("read doc: %v", err)
	}

	// Extract the first fenced code block that starts with "FastFarm ready".
	lines := strings.Split(string(doc), "\n")
	var block []string
	inBlock := false
	for _, ln := range lines {
		trimmed := strings.TrimSpace(ln)
		if !inBlock {
			if trimmed == "```text" {
				inBlock = true
			}
			continue
		}
		if trimmed == "```" {
			break
		}
		// Strip the list indentation; internal alignment is significant and
		// must match the banner exactly.
		block = append(block, strings.TrimSpace(ln))
	}
	if len(block) == 0 {
		t.Fatal("no fenced block found in docs/GETTING_STARTED.md")
	}
	if block[0] != "FastFarm ready" {
		t.Fatalf("first fenced block is not the banner: %q", block[0])
	}
	want := strings.Join(block, "\n") + "\n"

	got := renderBanner("<detected-iface>", "<host-ip>", "8080")
	if got != want {
		t.Errorf("banner drifted from docs/GETTING_STARTED.md:\ngot:\n%q\nwant:\n%q", got, want)
	}
}

// TestBannerSubstitution verifies the placeholders are filled from the
// detected interface, host IP, and configured port.
func TestBannerSubstitution(t *testing.T) {
	got := renderBanner("eth0", "192.168.1.10", "9090")
	for _, want := range []string{
		"Web UI:      http://192.168.1.10:9090  (no login required)",
		"Interface:   eth0 (192.168.1.10)",
		"TFTP:        udp://0.0.0.0:69 (next-server: 192.168.1.10)",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("banner missing %q:\n%s", want, got)
		}
	}
}

// TestLoadConfigDefaults covers the FF_* environment defaults and the derived
// data layout (docs/DESIGN_SPEC.md §8).
func TestLoadConfigDefaults(t *testing.T) {
	cfg := LoadConfig(func(string) string { return "" })
	if cfg.BindInterface != "" {
		t.Errorf("BindInterface = %q, want empty (auto-detect)", cfg.BindInterface)
	}
	if cfg.HTTPPort != DefaultHTTPPort {
		t.Errorf("HTTPPort = %q, want %q", cfg.HTTPPort, DefaultHTTPPort)
	}
	if cfg.DataDir != DefaultDataDir {
		t.Errorf("DataDir = %q, want %q", cfg.DataDir, DefaultDataDir)
	}
	if cfg.SSHPubkey != "" {
		t.Errorf("SSHPubkey = %q, want empty", cfg.SSHPubkey)
	}
	for _, tc := range []struct{ got, want string }{
		{cfg.DBPath, filepath.Join("/data", "db", "fastfarm.db")},
		{cfg.DiscoveryDir, filepath.Join("/data", "discovery")},
		{cfg.ImageDir, filepath.Join("/data", "images")},
		{cfg.BootloaderDir, filepath.Join("/data", "bootloaders")},
		{cfg.GitWorkDir, filepath.Join("/data", "gitsync")},
		{cfg.OCICacheDir, filepath.Join("/data", "cache", "oci")},
		{cfg.DefaultImgDir, filepath.Join("/data", "images", "default")},
	} {
		if tc.got != tc.want {
			t.Errorf("path = %q, want %q", tc.got, tc.want)
		}
	}
}

// TestLoadConfigEnvOverrides verifies every FF_* variable is honored.
func TestLoadConfigEnvOverrides(t *testing.T) {
	env := map[string]string{
		"FF_BIND_INTERFACE": "eth0",
		"FF_HTTP_PORT":      "9090",
		"FF_SSH_PUBKEY":     "ssh-ed25519 AAAA test",
		"FF_DATA_DIR":       "/var/lib/fastfarm",
	}
	cfg := LoadConfig(func(k string) string { return env[k] })
	if cfg.BindInterface != "eth0" || cfg.HTTPPort != "9090" ||
		cfg.SSHPubkey != env["FF_SSH_PUBKEY"] || cfg.DataDir != "/var/lib/fastfarm" {
		t.Fatalf("env not applied: %+v", cfg)
	}
	if cfg.DBPath != filepath.Join("/var/lib/fastfarm", "db", "fastfarm.db") {
		t.Errorf("DBPath = %q", cfg.DBPath)
	}
	if cfg.DefaultImgDir != filepath.Join("/var/lib/fastfarm", "images", "default") {
		t.Errorf("DefaultImgDir = %q", cfg.DefaultImgDir)
	}
}

func TestValidPort(t *testing.T) {
	for _, ok := range []string{"1", "8080", "65535"} {
		if !validPort(ok) {
			t.Errorf("validPort(%q) = false, want true", ok)
		}
	}
	for _, bad := range []string{"", "0", "-1", "65536", "abc", "80x0"} {
		if validPort(bad) {
			t.Errorf("validPort(%q) = true, want false", bad)
		}
	}
}

// TestEnsureDirs verifies the data layout directories are created (idempotent).
func TestEnsureDirs(t *testing.T) {
	root := t.TempDir()
	cfg := LoadConfig(func(k string) string {
		if k == "FF_DATA_DIR" {
			return root
		}
		return ""
	})
	for i := 0; i < 2; i++ { // idempotent
		if err := cfg.ensureDirs(); err != nil {
			t.Fatalf("ensureDirs: %v", err)
		}
	}
	for _, dir := range []string{
		filepath.Dir(cfg.DBPath),
		cfg.DiscoveryDir, cfg.ImageDir, cfg.BootloaderDir,
		cfg.GitWorkDir, cfg.OCICacheDir,
	} {
		if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
			t.Errorf("missing dir %s: %v", dir, err)
		}
	}
}

// TestBuilderWiring pins the real builder's startup contract (Track 2A
// landed): it satisfies core.ImageBuilder, and with no default source
// configured (the source ships with the runtime image in Wave 3A)
// EnsureDefault reports ErrNoDefaultSource so main.go can warn and
// continue instead of failing startup.
func TestBuilderWiring(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "fastfarm.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = st.Close() }()

	var b core.ImageBuilder = builder.New(st, builder.WithDataDir(t.TempDir()))

	if _, err := b.EnsureDefault(context.Background()); !errors.Is(err, builder.ErrNoDefaultSource) {
		t.Errorf("EnsureDefault err = %v, want ErrNoDefaultSource", err)
	}
}

// TestRegisterDefaultImage verifies the built-in default starter image is
// idempotently registered in SQLite and wins fallback selection for a matching
// discovered node.
func TestRegisterDefaultImage(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "fastfarm.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = st.Close() }()

	img := &core.Image{
		ID:          builder.DefaultImageID,
		Name:        builder.DefaultImageName,
		Arch:        "x86_64",
		BuildStatus: core.BuildReady,
		KernelPath:  "/data/images/default/vmlinuz",
		InitrdPath:  "/data/images/default/initrd.img",
		RootfsPath:  "/data/images/default/rootfs.squashfs",
		KernelArgs:  "console=tty0 console=ttyS0,115200",
		IsDefault:   true,
		Enabled:     true,
		Source:      core.SourceBuiltin,
	}

	// First registration inserts the row; second call is idempotent.
	for i := 0; i < 2; i++ {
		if err := registerDefaultImage(ctx, st, img); err != nil {
			t.Fatalf("call %d: registerDefaultImage: %v", i+1, err)
		}
	}

	ready, err := st.ListReadyImages(ctx)
	if err != nil {
		t.Fatalf("ListReadyImages: %v", err)
	}
	sel, _, reason, ok := core.SelectImage([]string{"#x86_64"}, "x86_64", ready, "")
	if !ok {
		t.Fatalf("SelectImage found no eligible image (ready=%+v)", ready)
	}
	if sel.ID != builder.DefaultImageID || reason != core.ReasonFallbackDefault || sel.Source != core.SourceBuiltin {
		t.Errorf("selected = %q (%q, source=%q), want %q (%q, source=%q)", sel.ID, reason, sel.Source, builder.DefaultImageID, core.ReasonFallbackDefault, core.SourceBuiltin)
	}
}

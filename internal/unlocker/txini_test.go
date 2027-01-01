package unlocker

import (
	"strings"
	"testing"
)

func TestValidateExtraTxINI(t *testing.T) {
	valid := []string{
		"",
		"# comment\n; another\nrebar = auto\nrebar_realloc = best-effort\n",
		"rebar = 01:00.0=13/7\nrebar = 02:00.0=14/8\n",
		"tpc_unlock = all-off\ngpc_unlock = all-off\ncmp_gen3\n",
	}
	for _, s := range valid {
		if err := ValidateExtraTxINI(s, false); err != nil {
			t.Fatalf("expected valid %q, got err: %v", s, err)
		}
	}

	invalidGlobal := []struct {
		name string
		raw  string
	}{
		{"utf16 le", "\xff\xferebar = auto"},
		{"reserved exit_fw", "exit_fw = false"},
		{"reserved no_log", "no_log = false"},
		{"reserved chain_target", "chain_target = \\EFI\\ubuntu\\grubx64.efi"},
		{"managed reconnect in global", "reconnect = off"},
		{"managed quadro in global", "quadro = false"},
		{"quiet incompatible with no_log", "output = quiet"},
		{"duplicate non-repeatable", "msix = true\nmsix = false"},
		{"bad key syntax", "bad key = 1"},
		{"empty key", "= 1"},
	}
	for _, tt := range invalidGlobal {
		t.Run(tt.name, func(t *testing.T) {
			if err := ValidateExtraTxINI(tt.raw, false); err == nil {
				t.Fatalf("expected error for %s (%q)", tt.name, tt.raw)
			}
		})
	}

	// Per-node override allows managed keys (reconnect, quadro, countdown).
	if err := ValidateExtraTxINI("reconnect = off\nquadro = false\ni_know_what_i_am_doing = 3\n", true); err != nil {
		t.Fatalf("expected per-node managed overrides allowed, got: %v", err)
	}
	// Reserved keys remain refused even per-node.
	if err := ValidateExtraTxINI("exit_fw = false\n", true); err == nil {
		t.Fatal("expected exit_fw refused in per-node override")
	}
}

func TestRenderTxINIAndOverrides(t *testing.T) {
	cfg := DefaultConfig()
	cfg.CountdownSec = 2
	cfg.ExtraTxINI = "rebar = auto\nrebar_realloc = best-effort\n"

	nodeOverride := "reconnect = off\nrebar = 01:00.0=13/7\nrebar = 02:00.0=14/8\ncmp_gen3\n"
	out, cmpGen3, err := RenderTxINI("aa:bb:cc:dd:ee:01", cfg, nodeOverride)
	if err != nil {
		t.Fatalf("RenderTxINI: %v", err)
	}
	if !cmpGen3 {
		t.Fatal("expected cmpGen3=true")
	}
	for _, want := range []string{
		"i_know_what_i_am_doing = 2\n",
		"exit_fw = true\n",
		"no_log = true\n",
		"console = on\n",
		"reconnect = off\n",
		"quadro = true\n",
		"rebar = 01:00.0=13/7\n",
		"rebar = 02:00.0=14/8\n",
		"rebar_realloc = best-effort\n",
		"cmp_gen3\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("rendered tx.ini missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "rebar = auto") {
		t.Errorf("expected node rebar override to replace global rebar = auto:\n%s", out)
	}
	if strings.Contains(out, "reconnect = on") {
		t.Errorf("expected node reconnect = off to replace global reconnect = on:\n%s", out)
	}
}

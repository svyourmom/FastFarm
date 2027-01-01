package unlocker

import (
	"bytes"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/svyourmom/fastfarm/internal/core"
)

// MaxExtraTxINIBytes bounds operator-supplied extra_tx_ini text well below
// nv-uefi-unlocker's 64 KiB raw tx.ini limit.
const MaxExtraTxINIBytes = 16 * 1024

// MaxUnlockDetailLen caps nv_unlock_detail persisted on nodes.
const MaxUnlockDetailLen = 256

// repeatableKeys mirrors txini/src/lib.rs::REPEATABLE_KEYS.
var repeatableKeys = map[string]bool{
	"ignore_key":     true,
	"input_reset":    true,
	"gop_hide":       true,
	"rebar":          true,
	"rebar_place_at": true,
}

// reservedKeys are owned by FastFarm's netboot delivery contract and must not
// be overridden by operator extra_tx_ini (doing so would break return-to-iPXE
// or attempt writes against iPXE's read-only virtual SimpleFileSystem).
var reservedKeys = map[string]bool{
	"exit_fw":           true,
	"no_log":            true,
	"preserve_log":      true,
	"log_commit":        true,
	"chain_target":      true,
	"chain_target_disk": true,
}

// managedKeys are controlled by structured global settings; per-node overrides
// may override them (e.g. reconnect = off on a stubborn headless node), while
// global extra_tx_ini must not duplicate them.
var managedGlobalKeys = map[string]bool{
	"i_know_what_i_am_doing": true,
	"reconnect":              true,
	"quadro":                 true,
}

// DefaultConfig returns the safe, disabled-by-default unlocker configuration.
func DefaultConfig() core.UnlockerConfigDTO {
	return core.UnlockerConfigDTO{
		Mode:         ModeOff,
		CountdownSec: 0,
		Reconnect:    ReconnectOn,
		Quadro:       true,
		FailPolicy:   FailPolicyContinue,
		Tu10xPayload: Tu10xPayloadAllGates,
		ExtraTxINI:   "",
	}
}

// ValidateConfig validates a complete UnlockerConfigDTO before saving.
func ValidateConfig(cfg core.UnlockerConfigDTO) error {
	switch cfg.Mode {
	case ModeOff, ModeTagged, ModeAll:
	default:
		return fmt.Errorf("unlocker: invalid mode %q (want off, tagged, or all)", cfg.Mode)
	}
	if cfg.CountdownSec < 0 || cfg.CountdownSec > 30 {
		return fmt.Errorf("unlocker: countdown_sec %d out of range 0..30", cfg.CountdownSec)
	}
	switch cfg.Reconnect {
	case ReconnectOn, ReconnectOff:
	default:
		return fmt.Errorf("unlocker: invalid reconnect %q (want on or off)", cfg.Reconnect)
	}
	switch cfg.FailPolicy {
	case FailPolicyContinue, FailPolicyHalt:
	default:
		return fmt.Errorf("unlocker: invalid fail_policy %q (want continue or halt)", cfg.FailPolicy)
	}
	switch cfg.Tu10xPayload {
	case Tu10xPayloadAllGates, Tu10xPayloadSS:
	default:
		return fmt.Errorf("unlocker: invalid tu10x_payload %q (want all-gates or ss)", cfg.Tu10xPayload)
	}
	return ValidateExtraTxINI(cfg.ExtraTxINI, false)
}

type iniEntry struct {
	key      string
	hasValue bool
	value    string
	line     int
}

// ValidateExtraTxINI validates operator-supplied tx.ini lines.
// allowManagedOverrides is false for global extra_tx_ini (to avoid contradicting
// the structured global fields) and true for per-node overrides (so a single
// node can override e.g. reconnect = off or quadro = false).
func ValidateExtraTxINI(raw string, allowManagedOverrides bool) error {
	_, err := parseExtraTxINI(raw, allowManagedOverrides)
	return err
}

func parseExtraTxINI(raw string, allowManagedOverrides bool) ([]iniEntry, error) {
	if len(raw) > MaxExtraTxINIBytes {
		return nil, fmt.Errorf("unlocker: extra_tx_ini exceeds %d bytes", MaxExtraTxINIBytes)
	}
	b := []byte(raw)
	if bytes.HasPrefix(b, []byte{0xff, 0xfe}) || bytes.HasPrefix(b, []byte{0xfe, 0xff}) {
		return nil, errors.New("unlocker: extra_tx_ini must be UTF-8, not UTF-16")
	}
	b = bytes.TrimPrefix(b, []byte{0xef, 0xbb, 0xbf})
	if !utf8.Valid(b) {
		return nil, errors.New("unlocker: extra_tx_ini must be valid UTF-8")
	}
	text := strings.ReplaceAll(string(b), "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")

	lines := strings.Split(text, "\n")
	seen := make(map[string]int)
	var entries []iniEntry
	for idx, line := range lines {
		lineNum := idx + 1
		t := strings.Trim(line, " \t")
		if t == "" || strings.HasPrefix(t, "#") || strings.HasPrefix(t, ";") {
			continue
		}
		var key, val string
		var hasVal bool
		if eq := strings.IndexByte(t, '='); eq >= 0 {
			key = strings.Trim(t[:eq], " \t")
			val = strings.Trim(t[eq+1:], " \t")
			hasVal = true
		} else {
			key = t
		}
		if key == "" {
			return nil, fmt.Errorf("unlocker: tx.ini line %d: empty key", lineNum)
		}
		if !isValidINIKey(key) {
			return nil, fmt.Errorf("unlocker: tx.ini line %d: invalid key %q (allowed: A-Z a-z 0-9 _ -)", lineNum, key)
		}
		if reservedKeys[key] {
			return nil, fmt.Errorf("unlocker: tx.ini line %d: key %q is managed by FastFarm netboot and cannot be set here", lineNum, key)
		}
		if !allowManagedOverrides && managedGlobalKeys[key] {
			return nil, fmt.Errorf("unlocker: tx.ini line %d: key %q is configured via the structured settings above", lineNum, key)
		}
		if key == "output" && strings.EqualFold(val, "quiet") {
			return nil, fmt.Errorf("unlocker: tx.ini line %d: output = quiet is incompatible with no_log = true in netboot mode", lineNum)
		}
		if !repeatableKeys[key] {
			if prev, dup := seen[key]; dup {
				return nil, fmt.Errorf("unlocker: tx.ini line %d: duplicate key %q (already set on line %d)", lineNum, key, prev)
			}
			seen[key] = lineNum
		}
		entries = append(entries, iniEntry{
			key:      key,
			hasValue: hasVal,
			value:    val,
			line:     lineNum,
		})
	}
	return entries, nil
}

func isValidINIKey(k string) bool {
	for i := 0; i < len(k); i++ {
		c := k[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') || c == '_' || c == '-'
		if !ok {
			return false
		}
	}
	return len(k) > 0
}

// RenderTxINI builds the final UTF-8 \tx.ini served at GET /boot/{mac}/unlocker.ini
// and reports whether cmp_gen3 is active (so iPXE knows to include
// v67-cmp40hx-gen3.bin for tu10x nodes).
//
// Precedence:
//  1. Netboot invariants (exit_fw = true, no_log = true, console = on unless overridden)
//  2. Structured global settings (i_know_what_i_am_doing, reconnect, quadro)
//  3. Global extra_tx_ini
//  4. Per-node override (replaces matching keys, including managed keys & repeatable key lists)
func RenderTxINI(mac string, global core.UnlockerConfigDTO, nodeOverride string) (string, bool, error) {
	globalEntries, err := parseExtraTxINI(global.ExtraTxINI, false)
	if err != nil {
		return "", false, err
	}
	nodeEntries, err := parseExtraTxINI(nodeOverride, true)
	if err != nil {
		return "", false, err
	}

	// Build ordered key list so output is deterministic and free of duplicates.
	order := []string{
		"i_know_what_i_am_doing",
		"exit_fw",
		"no_log",
		"console",
		"reconnect",
		"quadro",
	}
	values := map[string][]iniEntry{
		"i_know_what_i_am_doing": {{key: "i_know_what_i_am_doing", hasValue: true, value: strconv.Itoa(global.CountdownSec)}},
		"exit_fw":                {{key: "exit_fw", hasValue: true, value: "true"}},
		"no_log":                 {{key: "no_log", hasValue: true, value: "true"}},
		"console":                {{key: "console", hasValue: true, value: "on"}},
		"reconnect":              {{key: "reconnect", hasValue: true, value: global.Reconnect}},
		"quadro":                 {{key: "quadro", hasValue: true, value: strconv.FormatBool(global.Quadro)}},
	}

	apply := func(list []iniEntry) {
		// Group repeatable keys per layer so a node override replaces the
		// global list for that repeatable key rather than appending duplicates.
		replaced := make(map[string]bool)
		for _, e := range list {
			if _, exists := values[e.key]; !exists {
				order = append(order, e.key)
			}
			if repeatableKeys[e.key] {
				if !replaced[e.key] {
					values[e.key] = nil
					replaced[e.key] = true
				}
				values[e.key] = append(values[e.key], e)
			} else {
				values[e.key] = []iniEntry{e}
			}
		}
	}
	apply(globalEntries)
	apply(nodeEntries)

	// If operator explicitly set legacy no_console, drop default console = on so
	// nv-uefi-unlocker does not treat the pair as INI-REFUSED.
	if _, hasLegacy := values["no_console"]; hasLegacy {
		delete(values, "console")
	}

	var b strings.Builder
	b.WriteString("# Generated by FastFarm")
	if mac != "" {
		b.WriteString(" for ")
		b.WriteString(mac)
	}
	b.WriteString(" — do not edit.\n")

	cmpGen3 := false
	for _, k := range order {
		list, ok := values[k]
		if !ok {
			continue
		}
		for _, e := range list {
			if e.key == "cmp_gen3" && isTruthyINI(e) {
				cmpGen3 = true
			}
			if e.hasValue {
				b.WriteString(e.key)
				b.WriteString(" = ")
				b.WriteString(e.value)
			} else {
				b.WriteString(e.key)
			}
			b.WriteByte('\n')
		}
	}
	return b.String(), cmpGen3, nil
}

func isTruthyINI(e iniEntry) bool {
	if !e.hasValue {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(e.value)) {
	case "", "true", "1", "yes", "on":
		return true
	default:
		return false
	}
}

// NormalizeUnlockStatus validates a reported per-boot unlock verdict string.
func NormalizeUnlockStatus(raw string) (string, bool) {
	s := strings.ToLower(strings.TrimSpace(raw))
	switch s {
	case "", "unlocked", "partial", "locked", "error":
		return s, true
	default:
		return "", false
	}
}

// SanitizeUnlockDetail strips control characters and caps length to MaxUnlockDetailLen.
func SanitizeUnlockDetail(raw string) string {
	clean := strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, strings.TrimSpace(raw))
	if len(clean) > MaxUnlockDetailLen {
		clean = clean[:MaxUnlockDetailLen]
	}
	return clean
}

// Package unlocker implements FastFarm's diskless NVIDIA UEFI unlocker
// (physicsdolphin/nv-uefi-unlocker) domain logic: PCI Device ID → asset-family
// mapping, validated \tx.ini generation, pinned asset manifest definitions,
// and on-demand SHA-256-verified staging into /data/unlocker/.
//
// Normative plan: docs/PLANS/nv-uefi-unlocker.md.
package unlocker

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/svyourmom/fastfarm/internal/core"
)

// Canonical GPU asset families matching nv-uefi-unlocker/loader/src/main.rs.
const (
	FamilyTU10X = "tu10x" // RTX 20 (TU102/104/106, CMP 40/50HX)
	FamilyTU11X = "tu11x" // GTX 16 (TU116/117), CMP 30HX
	FamilyGA102 = "ga102" // RTX 30 (GA10x, CMP 70/90HX)
	FamilyAD102 = "ad102" // RTX 40 (AD10x)
)

// AllFamilies lists every supported nv-uefi-unlocker asset family in canonical order.
var AllFamilies = []string{FamilyTU10X, FamilyTU11X, FamilyGA102, FamilyAD102}

// Common unlocker filenames served under /assets/unlocker/.
const (
	BootEFIName          = "BOOTX64.EFI"
	NoEarlyReconnectFile = "tx-no-early-reconnect.txt"
	ScrubberFile         = "scrubber_ad10x.bin"
	CMP40HXGen3Payload   = "v67-cmp40hx-gen3.bin"
	Tu10xPayloadAllGates = "all-gates"
	Tu10xPayloadSS       = "ss"
	ModeOff              = "off"
	ModeTagged           = "tagged"
	ModeAll              = "all"
	ReconnectOn          = "on"
	ReconnectOff         = "off"
	FailPolicyContinue   = "continue"
	FailPolicyHalt       = "halt"
)

const (
	pciVendorNVIDIA = 0x10de
	pciClassDisplay = 0x03
)

// AssetFamily maps one PCI device's (vendor, device, class) hex IDs to its
// nv-uefi-unlocker asset family. Mirrors loader/src/main.rs::asset_family
// verbatim: only NVIDIA (0x10de) display-class (0x03xx) devices in the four
// supported Turing/Ampere/Ada ID ranges match. Pascal, GA100 (0x20b0/0x20c2/
// 0x20f1), Hopper (0x23xx), Blackwell (0x2bxx+), and audio functions (0x2240+)
// return ("", false).
func AssetFamily(vendorID, deviceID, class string) (string, bool) {
	vendor, ok := parseHexID(vendorID)
	if !ok || vendor != pciVendorNVIDIA {
		return "", false
	}
	cls, ok := parseHexID(class)
	if !ok || pciClassBase(cls) != pciClassDisplay {
		return "", false
	}
	dev, ok := parseHexID(deviceID)
	if !ok || dev > 0xffff {
		return "", false
	}
	switch {
	case dev >= 0x1e02 && dev <= 0x1f80:
		return FamilyTU10X, true
	case (dev >= 0x1f81 && dev <= 0x1fff) || (dev >= 0x2182 && dev <= 0x21d1):
		return FamilyTU11X, true
	case (dev >= 0x2200 && dev <= 0x223f) || (dev >= 0x2400 && dev <= 0x25ff):
		return FamilyGA102, true
	case dev >= 0x2600 && dev <= 0x28ff:
		return FamilyAD102, true
	default:
		return "", false
	}
}

// DetectFamilies inspects a node's HardwareReport and returns the deduplicated
// list of supported nv-uefi-unlocker asset families in canonical AllFamilies
// order. Returns nil when no in-scope NVIDIA GPU is present.
func DetectFamilies(report core.HardwareReport) []string {
	found := make(map[string]bool, len(AllFamilies))
	for _, dev := range report.PCIDevices {
		if fam, ok := AssetFamily(dev.VendorID, dev.DeviceID, dev.Class); ok {
			found[fam] = true
		}
	}
	if len(found) == 0 {
		return nil
	}
	out := make([]string, 0, len(found))
	for _, fam := range AllFamilies {
		if found[fam] {
			out = append(out, fam)
		}
	}
	return out
}

// IsValidFamily reports whether fam is one of the four canonical family names.
func IsValidFamily(fam string) bool {
	switch fam {
	case FamilyTU10X, FamilyTU11X, FamilyGA102, FamilyAD102:
		return true
	}
	return false
}

// NormalizeFamilies validates and normalizes a requested family list (supporting
// aliases rtx20/20, rtx16/16, rtx30/30, rtx40/40, all) into canonical order.
// An empty slice defaults to AllFamilies.
func NormalizeFamilies(raw []string) ([]string, error) {
	if len(raw) == 0 {
		out := make([]string, len(AllFamilies))
		copy(out, AllFamilies)
		return out, nil
	}
	want := make(map[string]bool, len(AllFamilies))
	for _, item := range raw {
		tok := strings.ToLower(strings.TrimSpace(item))
		if tok == "" {
			continue
		}
		switch tok {
		case "all":
			for _, f := range AllFamilies {
				want[f] = true
			}
		case FamilyTU10X, "rtx20", "20":
			want[FamilyTU10X] = true
		case FamilyTU11X, "rtx16", "16":
			want[FamilyTU11X] = true
		case FamilyGA102, "ga10x", "rtx30", "30":
			want[FamilyGA102] = true
		case FamilyAD102, "ad10x", "rtx40", "40":
			want[FamilyAD102] = true
		default:
			return nil, fmt.Errorf("unlocker: unknown GPU family %q (allowed: tu10x, tu11x, ga102, ad102, all)", item)
		}
	}
	if len(want) == 0 {
		out := make([]string, len(AllFamilies))
		copy(out, AllFamilies)
		return out, nil
	}
	out := make([]string, 0, len(want))
	for _, f := range AllFamilies {
		if want[f] {
			out = append(out, f)
		}
	}
	return out, nil
}

// FilesForFamily returns every staged asset filename required on disk for fam.
// For tu10x this includes v67-cmp40hx-gen3.bin so CMP 40/50HX rigs can opt into
// cmp_gen3 via extra_tx_ini without re-staging.
func FilesForFamily(fam string) []string {
	switch fam {
	case FamilyTU10X:
		return []string{
			"booter_load_tu10x.bin",
			"gsp_boot_desc_tu10x.bin",
			"gsp_boot_tu10x.bin",
			"fwimage_tu10x.bin",
			"fwsignature_tu10x.bin",
			"sec2_bl_tu10x.bin",
			"v67-tu10x-four-plm.bin",
			CMP40HXGen3Payload,
		}
	case FamilyTU11X:
		return []string{
			"booter_load_tu11x.bin",
			"gsp_boot_desc_tu11x.bin",
			"gsp_boot_tu11x.bin",
			"fwimage_tu11x.bin",
			"fwsignature_tu11x.bin",
			"sec2_bl_tu11x.bin",
			"v67-tu11x-four-plm.bin",
		}
	case FamilyGA102:
		return []string{
			"booter_load_ga102.bin",
			"gsp_boot_desc_ga102.bin",
			"gsp_boot_ga102.bin",
			"fwimage_ga102.bin",
			"fwsignature_ga102.bin",
			ScrubberFile,
			"v67-ga102-four-plm.bin",
		}
	case FamilyAD102:
		return []string{
			"booter_load_ad102.bin",
			"gsp_boot_desc_ad102.bin",
			"gsp_boot_ad102.bin",
			"fwimage_ad102.bin",
			"fwsignature_ad102.bin",
			ScrubberFile,
			"v67-ad102-four-plm.bin",
		}
	default:
		return nil
	}
}

// BootFilesForFamilies returns the deduplicated list of .bin asset files iPXE
// must fetch for a node carrying families. v67-cmp40hx-gen3.bin is included
// for tu10x only when cmpGen3 is enabled in the node's effective tx.ini.
func BootFilesForFamilies(families []string, cmpGen3 bool) []string {
	seen := make(map[string]bool)
	var out []string
	for _, fam := range families {
		for _, f := range FilesForFamily(fam) {
			if f == CMP40HXGen3Payload && !cmpGen3 {
				continue
			}
			if seen[f] {
				continue
			}
			seen[f] = true
			out = append(out, f)
		}
	}
	return out
}

// AllowedAssetFiles returns the strict whitelist of filenames servable under
// GET /assets/unlocker/{file}.
func AllowedAssetFiles() map[string]bool {
	m := map[string]bool{
		BootEFIName:          true,
		NoEarlyReconnectFile: true,
	}
	for _, fam := range AllFamilies {
		for _, f := range FilesForFamily(fam) {
			m[f] = true
		}
	}
	return m
}

func pciClassBase(class int64) int64 {
	if class > 0xffff {
		return (class >> 16) & 0xff
	}
	return (class >> 8) & 0xff
}

func parseHexID(s string) (int64, bool) {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(strings.ToLower(s), "0x")
	if s == "" {
		return 0, false
	}
	v, err := strconv.ParseInt(s, 16, 64)
	if err != nil || v < 0 {
		return 0, false
	}
	return v, true
}

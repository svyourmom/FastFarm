package core

import (
	"sort"
	"strconv"
	"strings"
)

// Auto-tag extraction (docs/DESIGN_SPEC.md §4 "Auto-Tag Extraction"): raw
// hardware attributes from a HardwareReport are mapped into normalized,
// lowercase, #-prefixed tags stored on the node (node_tags, source=auto).
//
// MVP rules:
//
//	PCI vendor 0x10de                    → #nvidia
//	PCI vendor 0x1002 (display 0x03xx or
//	processing accelerator 0x12xx class) → #amd
//	PCI class 0x0207 or vendor 0x15b3    → #infiniband (Mellanox/ConnectX HCA)
//	arch                                 → #x86_64 / #arm64 (any other arch is
//	                                      tagged generically, e.g. #riscv64)
//	memory ≥ 65536 MiB                   → #mem-64g+
//	memory ≥ 262144 MiB                  → #mem-256g+ (both may apply)
//	NVMe block device present            → #nvme
//
// DESIGN_SPEC also mentions optional model-family tags (#nvidia-h100 etc.);
// those are deliberately not produced in MVP because they would require
// parsing the free-form PCI Summary string, which is not a stable contract.
//
// ExtractTags is pure and deterministic: output is deduplicated and sorted,
// hex IDs are parsed case-insensitively (with or without the 0x prefix), and
// malformed/empty IDs are ignored rather than fatal.

// Canonical tag constants produced by ExtractTags.
const (
	TagNVIDIA     = "#nvidia"
	TagAMD        = "#amd"
	TagInfiniBand = "#infiniband"
	TagMem64G     = "#mem-64g+"
	TagMem256G    = "#mem-256g+"
	TagNVMe       = "#nvme"
)

// PCI IDs from the frozen contract (types.go PCIDevice comments) and
// docs/DESIGN_SPEC.md §4.
const (
	pciVendorNVIDIA    = 0x10de
	pciVendorAMD       = 0x1002
	pciVendorMellanox  = 0x15b3
	pciClassInfiniBand = 0x0207 // InfiniBand controller

	// Base class bytes that mark a device as GPU-like. Vendor 0x1002 also
	// covers non-GPU devices (audio controllers, SMBus, bridges), so #amd is
	// only tagged for these classes (docs/DESIGN_SPEC.md §4: "display/accel
	// class").
	pciClassDisplay   = 0x03 // display controllers (VGA, 3D, ...)
	pciClassProcAccel = 0x12 // processing accelerators
)

// Memory thresholds in MiB (docs/DESIGN_SPEC.md §4).
const (
	memThreshold64G  = 65536  // 64 GiB
	memThreshold256G = 262144 // 256 GiB
)

// ExtractTags derives the normalized auto tag set for a hardware report.
// The result is deduplicated and sorted lexicographically; it is never nil
// (an empty report yields an empty slice) so it serializes as [] in JSON.
func ExtractTags(report HardwareReport) []string {
	set := make(map[string]struct{})
	add := func(tag string) { set[tag] = struct{}{} }

	// PCI-derived tags.
	for _, dev := range report.PCIDevices {
		vendor, vendorOK := parseHexID(dev.VendorID)
		class, classOK := parseHexID(dev.Class)
		if vendorOK {
			switch vendor {
			case pciVendorNVIDIA:
				add(TagNVIDIA)
			case pciVendorAMD:
				// Vendor 0x1002 alone is not enough: it also covers audio
				// controllers, SMBus and bridge devices, so #amd is only
				// tagged when the class identifies a display controller or a
				// processing accelerator (docs/DESIGN_SPEC.md §4).
				if classOK && isGPUClass(class) {
					add(TagAMD)
				}
			case pciVendorMellanox:
				add(TagInfiniBand)
			}
		}
		if classOK && class == pciClassInfiniBand {
			add(TagInfiniBand)
		}
	}

	// Architecture tag: the two MVP arches produce exactly #x86_64/#arm64;
	// any other non-empty arch is tagged generically (#<arch>, lowercased).
	if arch := normalizeArch(report.Arch); arch != "" {
		add("#" + arch)
	}

	// Memory thresholds (both tags apply when the larger threshold is met).
	if report.MemoryMiB >= memThreshold64G {
		add(TagMem64G)
	}
	if report.MemoryMiB >= memThreshold256G {
		add(TagMem256G)
	}

	// NVMe presence: trusted transport field, or an nvme-prefixed device name
	// as a fallback for reports with transport "unknown".
	for _, blk := range report.BlockDevices {
		if strings.EqualFold(strings.TrimSpace(blk.Transport), "nvme") ||
			strings.HasPrefix(strings.ToLower(strings.TrimSpace(blk.Name)), "nvme") {
			add(TagNVMe)
			break
		}
	}

	tags := make([]string, 0, len(set))
	for tag := range set {
		tags = append(tags, tag)
	}
	sort.Strings(tags)
	return tags
}

// isGPUClass reports whether a PCI class code identifies a GPU-like device:
// a display controller (base class 0x03) or a processing accelerator (0x12).
func isGPUClass(class int64) bool {
	base := pciClassBase(class)
	return base == pciClassDisplay || base == pciClassProcAccel
}

// pciClassBase extracts the base class byte from a PCI class code, tolerating
// both the short "0x0302" form (the PCIDevice contract example in types.go)
// and the full 24-bit sysfs form ("0x030200", the raw value
// discovery/scan.sh reads from /sys/bus/pci/devices/*/class).
func pciClassBase(class int64) int64 {
	if class > 0xFFFF {
		return (class >> 16) & 0xFF
	}
	return (class >> 8) & 0xFF
}

// parseHexID parses a PCI vendor/class/device ID such as "0x10de", "0X10DE",
// or "10de". It is case-insensitive and tolerant of a missing 0x prefix;
// malformed or negative values report ok=false.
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

// normalizeArch lowercases and trims an architecture string, returning "" for
// empty input so no arch tag is emitted.
func normalizeArch(arch string) string {
	return strings.ToLower(strings.TrimSpace(arch))
}

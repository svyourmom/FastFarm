package unlocker

import (
	"reflect"
	"testing"

	"github.com/svyourmom/fastfarm/internal/core"
)

func TestAssetFamilyBoundaries(t *testing.T) {
	tests := []struct {
		name    string
		vendor  string
		device  string
		class   string
		wantFam string
		wantOK  bool
	}{
		// Turing TU10x (RTX 20)
		{"tu10x low", "0x10de", "0x1e02", "0x0300", FamilyTU10X, true},
		{"tu10x rtx 2070", "0x10de", "0x1f07", "0x030000", FamilyTU10X, true},
		{"tu10x high", "0x10de", "0x1f80", "0x0302", FamilyTU10X, true},
		// Turing TU11x (GTX 16 / CMP 30HX)
		{"tu11x low", "0x10de", "0x1f81", "0x0300", FamilyTU11X, true},
		{"tu11x high 1f", "0x10de", "0x1fff", "0x0300", FamilyTU11X, true},
		{"tu11x cmp30hx", "0x10de", "0x2189", "0x0302", FamilyTU11X, true},
		{"tu11x 21d1", "0x10de", "0x21d1", "0x0300", FamilyTU11X, true},
		// Ampere GA10x (RTX 30)
		{"ga102 3080", "0x10de", "0x2206", "0x0300", FamilyGA102, true},
		{"ga102 223f", "0x10de", "0x223f", "0x0300", FamilyGA102, true},
		{"ga104 3070", "0x10de", "0x2484", "0x0300", FamilyGA102, true},
		{"ga107 3050", "0x10de", "0x25ff", "0x0300", FamilyGA102, true},
		// Ada AD10x (RTX 40)
		{"ad102 4090", "0x10de", "0x2684", "0x0300", FamilyAD102, true},
		{"ad106 4060ti", "0x10de", "0x2803", "0x0300", FamilyAD102, true},
		{"ad10x high", "0x10de", "0x28ff", "0x0300", FamilyAD102, true},
		// Out-of-scope / excluded
		{"pascal 1080ti", "0x10de", "0x1b06", "0x0300", "", false},
		{"ga100 a100", "0x10de", "0x20b0", "0x0302", "", false},
		{"hopper h100", "0x10de", "0x2330", "0x0302", "", false},
		{"blackwell 5090", "0x10de", "0x2b85", "0x0300", "", false},
		{"nvidia audio function", "0x10de", "0x228b", "0x0403", "", false},
		{"nvidia 2240 tail excluded", "0x10de", "0x2240", "0x0300", "", false},
		{"non-display class", "0x10de", "0x2206", "0x040300", "", false},
		{"amd gpu", "0x1002", "0x744c", "0x0300", "", false},
		{"malformed", "0x10de", "zzzz", "0x0300", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fam, ok := AssetFamily(tt.vendor, tt.device, tt.class)
			if ok != tt.wantOK || fam != tt.wantFam {
				t.Fatalf("AssetFamily(%s,%s,%s) = (%q,%v), want (%q,%v)",
					tt.vendor, tt.device, tt.class, fam, ok, tt.wantFam, tt.wantOK)
			}
		})
	}
}

func TestDetectFamiliesAndBootFiles(t *testing.T) {
	report := core.HardwareReport{
		Arch: core.ArchX86_64,
		PCIDevices: []core.PCIDevice{
			{VendorID: "0x10de", DeviceID: "0x2684", Class: "0x0300"}, // ad102
			{VendorID: "0x10de", DeviceID: "0x2206", Class: "0x0300"}, // ga102
			{VendorID: "0x10de", DeviceID: "0x2206", Class: "0x0300"}, // duplicate ga102
			{VendorID: "0x10de", DeviceID: "0x2330", Class: "0x0302"}, // Hopper ignored
		},
	}
	got := DetectFamilies(report)
	want := []string{FamilyGA102, FamilyAD102}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("DetectFamilies = %v, want %v", got, want)
	}

	// scrubber_ad10x.bin must be deduplicated across ga102 + ad102.
	files := BootFilesForFamilies(got, false)
	scrubCount := 0
	for _, f := range files {
		if f == ScrubberFile {
			scrubCount++
		}
	}
	if scrubCount != 1 {
		t.Fatalf("scrubber_ad10x.bin count = %d, want 1 (files=%v)", scrubCount, files)
	}

	// CMP 40HX payload omitted unless cmpGen3 is true.
	tuNoCmp := BootFilesForFamilies([]string{FamilyTU10X}, false)
	for _, f := range tuNoCmp {
		if f == CMP40HXGen3Payload {
			t.Fatalf("unexpected %s when cmpGen3=false", CMP40HXGen3Payload)
		}
	}
	tuWithCmp := BootFilesForFamilies([]string{FamilyTU10X}, true)
	foundCmp := false
	for _, f := range tuWithCmp {
		if f == CMP40HXGen3Payload {
			foundCmp = true
		}
	}
	if !foundCmp {
		t.Fatalf("missing %s when cmpGen3=true", CMP40HXGen3Payload)
	}
}

func TestNormalizeFamilies(t *testing.T) {
	all, err := NormalizeFamilies(nil)
	if err != nil || !reflect.DeepEqual(all, AllFamilies) {
		t.Fatalf("NormalizeFamilies(nil) = %v, %v", all, err)
	}
	mixed, err := NormalizeFamilies([]string{"40", "rtx20", "30"})
	if err != nil || !reflect.DeepEqual(mixed, []string{FamilyTU10X, FamilyGA102, FamilyAD102}) {
		t.Fatalf("NormalizeFamilies mixed = %v, %v", mixed, err)
	}
	if _, err := NormalizeFamilies([]string{"rtx50"}); err == nil {
		t.Fatal("expected error for rtx50")
	}
}

package core

import (
	"reflect"
	"testing"
)

func TestExtractTags(t *testing.T) {
	tests := []struct {
		name   string
		report HardwareReport
		want   []string
	}{
		{
			name:   "empty report yields empty slice",
			report: HardwareReport{},
			want:   []string{},
		},
		{
			name: "nvidia gpu vendor tag",
			report: HardwareReport{
				PCIDevices: []PCIDevice{{VendorID: "0x10de", DeviceID: "0x2330", Class: "0x0302", Summary: "NVIDIA H100"}},
			},
			want: []string{TagNVIDIA},
		},
		{
			name: "nvidia vendor id case-insensitive upper",
			report: HardwareReport{
				PCIDevices: []PCIDevice{{VendorID: "0X10DE"}},
			},
			want: []string{TagNVIDIA},
		},
		{
			name: "nvidia vendor id mixed case with 0x prefix",
			report: HardwareReport{
				PCIDevices: []PCIDevice{{VendorID: "0x10De"}},
			},
			want: []string{TagNVIDIA},
		},
		{
			name: "amd gpu vendor tag (display class)",
			report: HardwareReport{
				PCIDevices: []PCIDevice{{VendorID: "0x1002", Class: "0x0380"}},
			},
			want: []string{TagAMD},
		},
		{
			name: "amd 3D controller class tagged",
			report: HardwareReport{
				PCIDevices: []PCIDevice{{VendorID: "0x1002", Class: "0x0302"}},
			},
			want: []string{TagAMD},
		},
		{
			name: "amd processing accelerator class tagged",
			report: HardwareReport{
				PCIDevices: []PCIDevice{{VendorID: "0x1002", Class: "0x1200"}},
			},
			want: []string{TagAMD},
		},
		{
			name: "amd full sysfs class form tolerated",
			report: HardwareReport{
				PCIDevices: []PCIDevice{{VendorID: "0x1002", Class: "0x030200"}},
			},
			want: []string{TagAMD},
		},
		{
			name: "amd audio class not tagged",
			report: HardwareReport{
				PCIDevices: []PCIDevice{{VendorID: "0x1002", Class: "0x0403"}},
			},
			want: []string{},
		},
		{
			name: "amd bridge class not tagged",
			report: HardwareReport{
				PCIDevices: []PCIDevice{{VendorID: "0x1002", Class: "0x0604"}},
			},
			want: []string{},
		},
		{
			name: "amd smbus class not tagged",
			report: HardwareReport{
				PCIDevices: []PCIDevice{{VendorID: "0x1002", Class: "0x0c05"}},
			},
			want: []string{},
		},
		{
			name:   "amd vendor without class not tagged",
			report: HardwareReport{PCIDevices: []PCIDevice{{VendorID: "0x1002"}}},
			want:   []string{},
		},
		{
			name: "amd vendor with malformed class not tagged",
			report: HardwareReport{
				PCIDevices: []PCIDevice{{VendorID: "0x1002", Class: "garbage"}},
			},
			want: []string{},
		},
		{
			name: "infiniband via class 0x0207",
			report: HardwareReport{
				PCIDevices: []PCIDevice{{VendorID: "0x8086", Class: "0x0207"}},
			},
			want: []string{TagInfiniBand},
		},
		{
			name: "infiniband via mellanox vendor 0x15b3",
			report: HardwareReport{
				PCIDevices: []PCIDevice{{VendorID: "0x15b3", Class: "0x0200"}},
			},
			want: []string{TagInfiniBand},
		},
		{
			name: "mellanox vendor id case-insensitive",
			report: HardwareReport{
				PCIDevices: []PCIDevice{{VendorID: "0X15B3"}},
			},
			want: []string{TagInfiniBand},
		},
		{
			name:   "arch x86_64",
			report: HardwareReport{Arch: "x86_64"},
			want:   []string{"#x86_64"},
		},
		{
			name:   "arch arm64",
			report: HardwareReport{Arch: "arm64"},
			want:   []string{"#arm64"},
		},
		{
			name:   "arch empty emits no arch tag",
			report: HardwareReport{Arch: "  "},
			want:   []string{},
		},
		{
			name:   "unknown arch tagged generically",
			report: HardwareReport{Arch: "RISCV64"},
			want:   []string{"#riscv64"},
		},
		{
			name:   "memory exactly 64GiB hits threshold",
			report: HardwareReport{MemoryMiB: 65536},
			want:   []string{TagMem64G},
		},
		{
			name:   "memory 1MiB below 64GiB misses",
			report: HardwareReport{MemoryMiB: 65535},
			want:   []string{},
		},
		{
			name:   "memory exactly 256GiB hits both thresholds",
			report: HardwareReport{MemoryMiB: 262144},
			want:   []string{TagMem256G, TagMem64G}, // sorted: "-256g+" precedes "-64g+"
		},
		{
			name:   "memory between thresholds only hits 64g",
			report: HardwareReport{MemoryMiB: 262143},
			want:   []string{TagMem64G},
		},
		{
			name:   "large memory hits both",
			report: HardwareReport{MemoryMiB: 1048576},
			want:   []string{TagMem256G, TagMem64G},
		},
		{
			name:   "zero and negative memory emit no mem tags",
			report: HardwareReport{MemoryMiB: 0},
			want:   []string{},
		},
		{
			name: "nvme via transport field",
			report: HardwareReport{
				BlockDevices: []BlockDevice{{Name: "nvme0n1", SizeBytes: 1_000_000, Transport: "nvme"}},
			},
			want: []string{TagNVMe},
		},
		{
			name: "nvme transport case-insensitive",
			report: HardwareReport{
				BlockDevices: []BlockDevice{{Name: "nvme1n1", Transport: "NVMe"}},
			},
			want: []string{TagNVMe},
		},
		{
			name: "nvme via device name fallback when transport unknown",
			report: HardwareReport{
				BlockDevices: []BlockDevice{{Name: "nvme2n1", Transport: "unknown"}},
			},
			want: []string{TagNVMe},
		},
		{
			name: "sata and usb disks do not trigger nvme",
			report: HardwareReport{
				BlockDevices: []BlockDevice{
					{Name: "sda", Transport: "sata"},
					{Name: "sdb", Transport: "sas"},
					{Name: "sdc", Transport: "usb"},
				},
			},
			want: []string{},
		},
		{
			name: "duplicate tags are deduplicated",
			report: HardwareReport{
				PCIDevices: []PCIDevice{
					{VendorID: "0x10de", Class: "0x0302"},
					{VendorID: "0x10DE", Class: "0x0300"},
					{VendorID: "0x1002", Class: "0x0380"},
				},
			},
			want: []string{TagAMD, TagNVIDIA},
		},
		{
			name: "output is sorted lexicographically",
			report: HardwareReport{
				Arch:      "x86_64",
				MemoryMiB: 300000,
				PCIDevices: []PCIDevice{
					{VendorID: "0x15b3"},
					{VendorID: "0x10de"},
					{VendorID: "0x1002", Class: "0x0300"},
				},
				BlockDevices: []BlockDevice{{Name: "nvme0n1", Transport: "nvme"}},
			},
			want: []string{
				"#amd", "#infiniband", "#mem-256g+", "#mem-64g+", "#nvidia", "#nvme", "#x86_64",
			},
		},
		{
			name: "malformed and empty pci ids are ignored",
			report: HardwareReport{
				PCIDevices: []PCIDevice{
					{VendorID: "", Class: ""},
					{VendorID: "garbage", Class: "n/a"},
					{VendorID: "0xZZZZ", Class: "0x0207"}, // bad vendor, good class
				},
			},
			want: []string{TagInfiniBand},
		},
		{
			name: "full gpu server report combines all rules",
			report: HardwareReport{
				MAC:       "aa:bb:cc:dd:ee:ff",
				Arch:      "x86_64",
				MemoryMiB: 524288,
				PCIDevices: []PCIDevice{
					{VendorID: "0x10de", DeviceID: "0x2330", Class: "0x0302", Summary: "NVIDIA H100"},
					{VendorID: "0x15b3", DeviceID: "0x1021", Class: "0x0207", Summary: "ConnectX-7"},
					{VendorID: "0x8086", DeviceID: "0x100d", Class: "0x0604"},
				},
				BlockDevices: []BlockDevice{
					{Name: "nvme0n1", SizeBytes: 3_840_000_000_000, Transport: "nvme"},
					{Name: "sda", Transport: "sata"},
				},
			},
			want: []string{
				"#infiniband", "#mem-256g+", "#mem-64g+", "#nvidia", "#nvme", "#x86_64",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ExtractTags(tt.report)
			if got == nil {
				t.Fatal("ExtractTags returned nil slice, want non-nil")
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("ExtractTags() = %v, want %v", got, tt.want)
			}
			// Determinism contract: sorted + deduplicated.
			for i := 1; i < len(got); i++ {
				if got[i-1] >= got[i] {
					t.Fatalf("output not sorted/deduplicated: %v", got)
				}
			}
		})
	}
}

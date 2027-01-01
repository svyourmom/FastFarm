package unlocker

// Pinned public upstream inputs and derived readback SHA-256 hashes matching
// physicsdolphin/nv-uefi-unlocker v2.3.0-rc7 (assets/src/manifest.rs and
// release/make-usbroot.sh).
//
// Constitution §6: NVIDIA firmware blobs are never committed to git or baked
// into the FastFarm container image; they are downloaded on-demand from these
// pinned public URLs, SHA-256 verified, and extracted into /data/unlocker/.

// DefaultUpstreamVersion is reported when /opt/fastfarm/unlocker/VERSION is absent.
const DefaultUpstreamVersion = "v2.3.0-rc7"

// SourceInput describes one SHA-256-pinned public download with transport mirrors.
type SourceInput struct {
	ID   string
	Kind string // "tar" | "pkg" | "run" | "blob"
	Name string
	SHA  string
	URLs []string
}

// PinnedKernelSource is NVIDIA-kernel-module-source-610.43.03.tar.xz.
var PinnedKernelSource = SourceInput{
	ID:   "src1",
	Kind: "tar",
	Name: "NVIDIA-kernel-module-source-610.43.03.tar.xz",
	SHA:  "7e118923c7a23edc36114d63273a46e3e04e9af98695a42203e7ac2dfe9fc1dc",
	URLs: []string{
		"https://download.nvidia.com/XFree86/NVIDIA-kernel-module-source/NVIDIA-kernel-module-source-610.43.03.tar.xz",
	},
}

// PinnedUtilsSources lists permanent-class nvidia-utils-610.43.03 containers
// verified to carry bit-identical gsp_ga10x.bin + gsp_tu10x.bin ELFs.
var PinnedUtilsSources = []SourceInput{
	{
		ID:   "arch",
		Kind: "pkg",
		Name: "nvidia-utils-610.43.03-1-x86_64.pkg.tar.zst",
		SHA:  "c3367ff68632ac7daf6ca50ef7cbdd1cb5d09f7fe0b26125b312c73e52a34cf4",
		URLs: []string{
			"https://archive.archlinux.org/packages/n/nvidia-utils/nvidia-utils-610.43.03-1-x86_64.pkg.tar.zst",
		},
	},
	{
		ID:   "run",
		Kind: "run",
		Name: "NVIDIA-Linux-x86_64-610.43.03.run",
		SHA:  "45e2d4c134a23c35e50f253a4aa63e7e5e8d17e3d185d4a07c8a58e9612ed392",
		URLs: []string{
			"https://download.nvidia.com/XFree86/Linux-x86_64/610.43.03/NVIDIA-Linux-x86_64-610.43.03.run",
		},
	},
}

// PinnedProvenBlob is the provenance-pinned Turing BOOT_DIRECT archive
// (128 KiB; first 0x6000 bytes are sliced into gsp_boot_{tu10x,tu11x}.bin).
var PinnedProvenBlob = SourceInput{
	ID:   "proven",
	Kind: "blob",
	Name: "gsp_rm_boot_dbg.bin",
	SHA:  "fa43239bcee7b97ca62f007cc68487560a39e19f74f3dde7486db3f98df8e471",
	URLs: []string{
		"https://raw.githubusercontent.com/xrip/cmp50hx-unlock/master/efi-unlock/blobs/gsp_rm_boot_dbg.bin",
		"https://fastly.jsdelivr.net/gh/xrip/cmp50hx-unlock@master/efi-unlock/blobs/gsp_rm_boot_dbg.bin",
		"https://cdn.jsdelivr.net/gh/xrip/cmp50hx-unlock@master/efi-unlock/blobs/gsp_rm_boot_dbg.bin",
	},
}

const (
	ProvenSliceLen = 24576 // 0x6000 bytes
	ProvenSliceSHA = "de676bae28a480011d3d012db14bef539324e62a841a9627863c689bea168af3"
)

// Readback SHA-256 pins for generated V67 payloads (mirroring make-usbroot.sh).
const (
	V67PinGA102          = "2a0aa1f86d0b6afff5214d641d87d46dc98ef06ed908ff05d0ddbad5ffb7e197"
	V67PinAD102          = "4964b4902b139bcf289a951a611a19227a05d8fe7140b7f9125495288fc9a994"
	V67PinTU10XAllGates  = "91065d9543d3f35b41a9dfef78ed6afcf7599d2c0aa19bfd2feb9aedb388b123"
	V67PinTU10XSS        = "b0ec90294d1de3c67e024631c0a11000f281470d76eed806fc24c66b7fd1ef41"
	V67PinTU10XCMP40Gen3 = "237cb5b014412080036bcdddde85d81ee09855bd801a9f1e5840f41e887640fa"
	V67PinTU11X          = "56e5addb843e5562db9fa7b6dade7b2badea08b4d03822bccabcd09c26ced9d8"
)

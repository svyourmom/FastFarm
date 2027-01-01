package pxe

import (
	"fmt"
	"strings"

	"github.com/svyourmom/fastfarm/internal/core"
)

// ipxe.go is the pure iPXE boot-script renderer producing the content of
// GET /boot/{mac}.ipxe (docs/DESIGN_SPEC.md §3–§4, docs/GETTING_STARTED.md).
//
// The renderer is a pure function of its inputs: Wave 2C (internal/api)
// resolves node state and image selection and wires the values in here;
// this package never touches the network, disk, or store.
//
// Script shapes:
//
//	discovery (unknown MAC):
//	  #!ipxe
//	  kernel <base><kernelPath> <args>
//	  initrd <base><initrdPath>
//	  boot
//
//	image (assigned/selected image):
//	  #!ipxe
//	  kernel <kernelURL> rootfs=<rootfsURL> <image kernel_args>
//	  initrd <initrdURL>
//	  boot
//
//	disabled (state override, DESIGN_SPEC §4): exactly "#!ipxe\nexit" —
//	iPXE exits and the firmware falls through to local disk.
//
//	arch_missing (unsupported/unstaged arch, mixed-arch PXE D4): echo
//	diagnostics naming the requested arch + staged arches, then "exit 1"
//	(RenderArchMissing).

// ipxeHeader is the mandatory first line of every iPXE script.
const ipxeHeader = "#!ipxe"

// ScriptKind selects which script shape RenderScript produces.
type ScriptKind string

const (
	// ScriptDiscovery boots the Discovery OS (unknown MAC → discovering).
	ScriptDiscovery ScriptKind = "discovery"
	// ScriptImage boots an assigned/selected image (booting/online/offline).
	ScriptImage ScriptKind = "image"
	// ScriptExit is the disabled-node override: exit iPXE, fall through to
	// local disk.
	ScriptExit ScriptKind = "exit"
	// ScriptArchMissing is the unsupported-architecture diagnostic: the
	// client reported an arch FastFarm cannot boot (true 32-bit x86,
	// arm32, unknown — anything core.NormalizeArch rejects) or a
	// supported arch with no matching Discovery bundle staged on this
	// host. Rendered by RenderArchMissing, not RenderScript.
	ScriptArchMissing ScriptKind = "arch_missing"
	// ScriptBuildWait retries the boot script while the desired image is
	// being built. Rendered by RenderBuildWait.
	ScriptBuildWait ScriptKind = "build_wait"
)

// DiscoveryParams describes the Discovery OS artifacts. BaseURL is the
// FastFarm HTTP server root (e.g. "http://192.168.1.50:8080"); the kernel
// and initrd paths are appended to it (typically "/assets/discovery/...").
type DiscoveryParams struct {
	BaseURL    string
	KernelPath string
	InitrdPath string
	// KernelArgs is appended verbatim to the kernel line (may be empty).
	KernelArgs string
}

// UnlockerParams describes the optional pre-boot nv-uefi-unlocker UEFI step
// injected before booting an assigned x86_64 image (docs/PLANS/nv-uefi-unlocker.md).
// When nil on ImageParams, RenderImage produces the exact pre-unlocker script.
type UnlockerParams struct {
	// BaseURL is the FastFarm HTTP root (e.g. "http://192.168.1.50:8080").
	BaseURL string
	// TxINIPath is the per-MAC tx.ini path (e.g. "/boot/aa:bb:cc:dd:ee:01/unlocker.ini").
	TxINIPath string
	// AssetPrefix is the HTTP path prefix for staged assets (default "/assets/unlocker").
	AssetPrefix string
	// Families lists the matched GPU families (for console echo diagnostics).
	Families []string
	// AssetFiles lists the .bin files to imgfetch into iPXE's virtual FS.
	AssetFiles []string
	// FailHalt, when true, exits iPXE with status 1 on unlocker failure instead
	// of falling through to OS boot (fail_policy = "halt").
	FailHalt bool
}

// ImageParams describes one assigned image's boot artifacts as absolute URLs
// (rooted at the FastFarm HTTP server). RootfsURL is handed to the image's
// boot hook (initramfs) via the "rootfs=" kernel parameter so it can fetch
// and mount rootfs.squashfs.
type ImageParams struct {
	KernelURL string
	InitrdURL string
	RootfsURL string
	// KernelArgs is the image's kernel_args (images.kernel_args), appended
	// after the rootfs parameter (may be empty).
	KernelArgs string
	// Unlocker optionally prepends a UEFI-only nv-uefi-unlocker chain step.
	Unlocker *UnlockerParams
}

// RenderDiscovery renders the Discovery OS boot script.
func RenderDiscovery(p DiscoveryParams) string {
	var b strings.Builder
	b.WriteString(ipxeHeader)
	b.WriteByte('\n')
	writeKernelLine(&b, JoinURL(p.BaseURL, p.KernelPath), p.KernelArgs)
	b.WriteByte('\n')
	writeLine(&b, "initrd "+JoinURL(p.BaseURL, p.InitrdPath))
	b.WriteByte('\n')
	b.WriteString("boot")
	return b.String()
}

// RenderImage renders the boot script for an assigned image. The rootfs URL
// is passed to the image's boot hook as a kernel parameter. When p.Unlocker is
// non-nil, an EFI-guarded nv-uefi-unlocker pre-boot chain step is prepended.
func RenderImage(p ImageParams) string {
	var b strings.Builder
	b.WriteString(ipxeHeader)
	b.WriteByte('\n')
	if u := p.Unlocker; u != nil {
		prefix := u.AssetPrefix
		if prefix == "" {
			prefix = "/assets/unlocker"
		}
		prefix = strings.TrimRight(prefix, "/")
		writeLine(&b, "iseq ${platform} efi || goto ff_boot")
		b.WriteByte('\n')
		fams := strings.Join(u.Families, ",")
		if fams == "" {
			fams = "auto"
		}
		writeLine(&b, "echo FastFarm: running nv-uefi-unlocker (families: "+sanitizeArchForEcho(fams)+")...")
		b.WriteByte('\n')
		writeLine(&b, "imgfetch --name tx.ini "+JoinURL(u.BaseURL, u.TxINIPath)+" || goto ff_unlock_fail")
		b.WriteByte('\n')
		writeLine(&b, "imgfetch --name tx-no-early-reconnect.txt "+JoinURL(u.BaseURL, prefix+"/tx-no-early-reconnect.txt")+" || goto ff_unlock_fail")
		b.WriteByte('\n')
		for _, f := range u.AssetFiles {
			writeLine(&b, "imgfetch --name "+f+" "+JoinURL(u.BaseURL, prefix+"/"+f)+" || goto ff_unlock_fail")
			b.WriteByte('\n')
		}
		writeLine(&b, "chain "+JoinURL(u.BaseURL, prefix+"/BOOTX64.EFI")+" || goto ff_unlock_fail")
		b.WriteByte('\n')
		writeLine(&b, "imgfree")
		b.WriteByte('\n')
		writeLine(&b, "goto ff_boot")
		b.WriteByte('\n')
		writeLine(&b, ":ff_unlock_fail")
		b.WriteByte('\n')
		if u.FailHalt {
			writeLine(&b, "echo FastFarm: ERROR nv-uefi-unlocker failed -- halting boot (fail_policy=halt)")
			b.WriteByte('\n')
			writeLine(&b, "imgfree")
			b.WriteByte('\n')
			writeLine(&b, "exit 1")
			b.WriteByte('\n')
		} else {
			writeLine(&b, "echo FastFarm: WARNING nv-uefi-unlocker failed -- continuing OS boot")
			b.WriteByte('\n')
			writeLine(&b, "imgfree")
			b.WriteByte('\n')
		}
		writeLine(&b, ":ff_boot")
		b.WriteByte('\n')
	}
	args := p.KernelArgs
	if p.RootfsURL != "" {
		if args != "" {
			args += " "
		}
		args += "rootfs=" + p.RootfsURL
	}
	writeKernelLine(&b, p.KernelURL, args)
	b.WriteByte('\n')
	writeLine(&b, "initrd "+p.InitrdURL)
	b.WriteByte('\n')
	b.WriteString("boot")
	return b.String()
}

// RenderExit renders the disabled-node script: exactly "#!ipxe\nexit"
// (DESIGN_SPEC §4 state override — fall through to local disk). No trailing
// newline.
func RenderExit() string {
	return ipxeHeader + "\nexit"
}

// maxDiagnosticArchLen caps the length of a client-supplied architecture
// string echoed in RenderArchMissing.
const maxDiagnosticArchLen = 64

// sanitizeArchForEcho strips/replaces any characters outside [A-Za-z0-9._-]
// and caps length so an untrusted ?arch= query parameter can never break out
// of the echo line or inject iPXE script commands/variables.
func sanitizeArchForEcho(s string) string {
	var b strings.Builder
	for _, r := range s {
		if b.Len() >= maxDiagnosticArchLen {
			break
		}
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('?')
		}
	}
	return b.String()
}

// RenderArchMissing renders the diagnostic script served when a client's
// requested architecture cannot be booted: either an unsupported arch
// string (anything core.NormalizeArch rejects, e.g. true 32-bit x86 or
// arm32) or a supported arch with no matching Discovery bundle staged on
// this host. It names the requested arch (sanitized so untrusted query
// values cannot inject iPXE commands), the arches FastFarm supports, and
// the Discovery arches currently staged, then exits with status 1 so iPXE
// falls through to local disk rather than hanging (D4). No trailing
// newline.
func RenderArchMissing(requestedArch string, availableArches []string) string {
	var b strings.Builder
	b.WriteString(ipxeHeader)
	b.WriteByte('\n')
	writeLine(&b, "echo FastFarm: no bootable image for architecture \""+sanitizeArchForEcho(requestedArch)+"\"")
	b.WriteByte('\n')
	writeLine(&b, "echo Supported architectures: "+strings.Join(core.SupportedArches, ", "))
	b.WriteByte('\n')
	if len(availableArches) == 0 {
		writeLine(&b, "echo No Discovery images are staged on this server")
	} else {
		writeLine(&b, "echo Discovery images staged: "+strings.Join(availableArches, ", "))
	}
	b.WriteByte('\n')
	b.WriteString("exit 1")
	return b.String()
}

// sanitizeBuildWaitRetryURL keeps the chain argument to one safe URL token.
// Truncate at the first character that could terminate or extend an iPXE
// command, including whitespace, command separators, and variable expansion.
// Normal build-wait retries only need a single normalized arch parameter.
func sanitizeBuildWaitRetryURL(retryURL string) string {
	const unsafe = "\r\n\t ;&|${}'\"\\"
	if i := strings.IndexAny(retryURL, unsafe); i >= 0 {
		return retryURL[:i]
	}
	return retryURL
}

// RenderBuildWait renders a clean iPXE wait-and-retry loop for a desired
// image whose artifacts are not ready yet. The image name is sanitized with
// the same safe charset rule as architecture diagnostics so it cannot inject
// additional iPXE commands. A non-positive retry interval defaults to 30s.
func RenderBuildWait(imageName, retryURL string, retrySec int) string {
	if retrySec <= 0 {
		retrySec = 30
	}
	return fmt.Sprintf("#!ipxe\necho FastFarm: building image \"%s\" -- retrying in %ds...\nsleep %d\nchain %s",
		sanitizeArchForEcho(imageName), retrySec, retrySec, sanitizeBuildWaitRetryURL(retryURL))
}

// RenderScript dispatches on kind. ScriptDiscovery (and any unrecognized
// kind — the safe fallback per WORK_PLAN §4 Wave 3B: unknown MAC gets the
// Discovery OS) renders the discovery script; ScriptImage renders the image
// script; ScriptExit renders the exit script.
func RenderScript(kind ScriptKind, disc DiscoveryParams, img ImageParams) string {
	switch kind {
	case ScriptImage:
		return RenderImage(img)
	case ScriptExit:
		return RenderExit()
	default:
		return RenderDiscovery(disc)
	}
}

// ResolveKind maps node lifecycle state to a script kind (DESIGN_SPEC §4
// state overrides). This is the unknown-MAC → discovery mapping helper:
//
//   - disabled → exit (fall through to local disk)
//   - otherwise with a selected image → image
//   - otherwise (unknown MAC, discovering) → discovery
func ResolveKind(status core.NodeStatus, hasImage bool) ScriptKind {
	if status == core.StatusDisabled {
		return ScriptExit
	}
	if hasImage {
		return ScriptImage
	}
	return ScriptDiscovery
}

// JoinURL joins a base URL and a path with exactly one slash. Paths that are
// already absolute URLs (http://, https://) pass through unchanged.
func JoinURL(base, p string) string {
	if p == "" {
		return base
	}
	if strings.HasPrefix(p, "http://") || strings.HasPrefix(p, "https://") {
		return p
	}
	base = strings.TrimRight(base, "/")
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return base + p
}

// writeKernelLine writes "kernel <url>[ <args>]" (no trailing newline).
func writeKernelLine(b *strings.Builder, url, args string) {
	b.WriteString("kernel ")
	b.WriteString(url)
	if args = strings.TrimSpace(args); args != "" {
		b.WriteByte(' ')
		b.WriteString(args)
	}
}

func writeLine(b *strings.Builder, line string) {
	b.WriteString(line)
}

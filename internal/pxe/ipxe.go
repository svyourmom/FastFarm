package pxe

import (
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
// is passed to the image's boot hook as a kernel parameter.
func RenderImage(p ImageParams) string {
	var b strings.Builder
	b.WriteString(ipxeHeader)
	b.WriteByte('\n')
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

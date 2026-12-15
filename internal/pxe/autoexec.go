package pxe

import "fmt"

// autoexec.go implements the autoexec.ipxe generator for the TFTP root
// (docs/DESIGN_SPEC.md §7, Wave 3.5 boot-chain).
//
// The iPXE binaries staged in the TFTP root (undionly.kpxe, ipxe.efi)
// are chainload stubs: against a DHCP server that always hands them out,
// a stub re-runs DHCP and fetches itself again — an infinite loop.
// iPXE breaks that loop by automatically downloading and executing an
// autoexec.ipxe script from the TFTP root
// (https://ipxe.org/howto/chainloading). RenderAutoexec produces that
// script: it renews DHCP, verifies next-server was handed out, and
// chains to the per-MAC FastFarm boot script served over HTTP by the
// API — the same /boot/{mac}.ipxe endpoint the stubs would otherwise
// loop on.

// AutoexecName is the filename iPXE looks for (and executes) in the TFTP
// root to break the chainload DHCP loop.
const AutoexecName = "autoexec.ipxe"

// RenderAutoexec renders the autoexec.ipxe script that hands booting off
// to the FastFarm HTTP boot handler on httpPort. The port is baked in as
// a script variable so the chain line stays readable; the server address
// is NOT baked in — ${next-server} comes from the DHCP offer at boot
// time, so the script survives the appliance changing its IP.
//
// The chain URL carries ?arch=${arch} so the server can pick the right
// Discovery bundle and kernel args for the client's architecture
// (docs/PLANS/mixed-arch-pxe.md D4): ${buildarch} by default, promoted
// from i386 to x86_64 via "cpuid --ext 29" when a Legacy BIOS node with
// a 64-bit CPU boots the 32-bit undionly.kpxe stub.
//
// Fallback behaviour: if the DHCP offer carries no next-server the chain
// URL cannot be built, so the script exits with status 1 and iPXE
// continues its normal boot path (the documented behaviour for a script
// that terminates without chaining).
func RenderAutoexec(httpPort string) string {
	return fmt.Sprintf(`#!ipxe
#
# FastFarm autoexec — generated at startup; do not edit.
#
# The iPXE binaries staged in this TFTP root are chainload stubs:
# against a DHCP server that always hands them out, a stub re-runs
# DHCP and fetches itself again — an infinite loop. iPXE breaks the
# loop by executing autoexec.ipxe from the TFTP root automatically:
# renew DHCP, then chain to the per-MAC FastFarm boot script served
# over HTTP by the API (docs/DESIGN_SPEC.md §7).
#
# The client architecture is reported to the server as ?arch=${arch}.
# ${buildarch} is the architecture the iPXE binary was compiled for
# (i386, x86_64, arm32 or arm64 — https://ipxe.org/cfg/buildarch).
# Legacy BIOS nodes boot the 32-bit undionly.kpxe stub (buildarch=i386)
# even on 64-bit x86 hardware, so an i386 build is promoted to x86_64
# with "cpuid --ext 29" (the documented long-mode check). The trailing
# "||" runs an empty command — "do nothing, successfully" — whenever
# the check fails or is skipped, so a failed iseq/cpuid can never
# abort this script and the chain line below always runs. The server
# turns an unsupported arch (true 32-bit x86, arm32, unknown) into a
# diagnostic script instead of a silent hang.
#
set fastfarm-port %[1]s
dhcp
isset ${next-server} || exit 1
set arch ${buildarch}
iseq ${buildarch} i386 && cpuid --ext 29 && set arch x86_64 ||
chain http://${next-server}:${fastfarm-port}/boot/${mac:hexraw}.ipxe?arch=${arch}`, httpPort)
}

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
set fastfarm-port %[1]s
dhcp
isset ${next-server} || exit 1
chain http://${next-server}:${fastfarm-port}/boot/${mac:hexraw}.ipxe`, httpPort)
}

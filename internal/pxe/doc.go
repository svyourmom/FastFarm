// Package pxe implements FastFarm's network layer (Wave 1, Track 1D):
// primary LAN interface detection, an embedded read-only TFTP server for the
// iPXE bootloaders, the pure /boot/{mac}.ipxe script renderer, and the
// core.PXEHealthProvider aggregator backing GET /api/v1/pxe/health.
//
// Normative references: docs/WORK_PLAN.md §4 (Track 1D), docs/DESIGN_SPEC.md
// §2/§4, docs/UI_LAYOUT.md §4.4, docs/GETTING_STARTED.md.
//
// The package depends only on the Go standard library and internal/core's
// frozen contracts; Wave 2C (internal/api) wires node state, listeners, and
// counters into these components.
package pxe

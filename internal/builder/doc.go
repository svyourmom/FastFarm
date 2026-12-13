// Package builder implements FastFarm's OCI-to-netboot image pipeline
// (Wave 2, Track 2A): it acquires an image rootfs from an OCI registry
// (skopeo) or a Containerfile (buildah), extracts /boot/vmlinuz* +
// initrd*, packs the rootfs into a zstd-compressed squashfs with
// mksquashfs, and publishes the artifacts atomically under the data
// directory (/data/images/<id>/ by default) so booting nodes never see a
// partial build. Build state, logs, digests, and artifact paths are
// recorded through core.Store.UpdateImageBuild, and lifecycle lines are
// streamed via the onLog callback and published as core.EventBuild events
// on the core.EventBus.
//
// Every external binary (skopeo, buildah, mksquashfs) is invoked through
// the injectable CommandRunner interface, so the whole pipeline — including
// the first-launch default starter image preparation (EnsureDefault) —
// unit-tests hermetically against fakes without network access or real
// container tooling (docs/WORK_PLAN.md §4 Track 2A).
//
// Normative references: docs/WORK_PLAN.md §2/§4 (Track 2A),
// docs/DESIGN_SPEC.md §4 ("OCI-to-SquashFS Build Pipeline", "Auto-Prepared
// Default Image"), docs/GETTING_STARTED.md.
package builder

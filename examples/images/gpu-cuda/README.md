# gpu-cuda — community example image (reference definition)

`image.yaml` in this directory is the canonical **manifest reference** for
`gitsync` (its values are asserted verbatim by
`internal/gitsync/manifest_test.go`): name, arch, priority, `#nvidia`/`#cuda`
tags, required `#nvidia` tag, and `kernel_args`.

## ⚠ Not netboot-compliant yet

The accompanying `Containerfile` builds a GPU/CUDA-capable Ubuntu rootfs,
but it **cannot netboot in FastFarm as-is**: the stock Ubuntu
`initramfs-tools` initramfs has no `rootfs=<url>` handler, there is no
`fastfarm-ready` boot callback/heartbeat agent, and stock Ubuntu init does
not bring up networking on a read-only squashfs rootfs. FastFarm extracts
`/boot/initrd*` verbatim — it never rewrites or injects a netboot initramfs
(docs/CUSTOM_IMAGES.md §1, §3).

The `Containerfile` header documents the exact contract gap and the steps to
close it (port the Alpine 3.20 netboot pattern from
`examples/images/alpine-compute/Containerfile` / `packaging/default-image/Containerfile`
onto this rootfs). Until that work lands, use **`examples/images/alpine-compute/`**
as the working, boot-tested reference for custom images.

## Registering this example

- **Web UI**: paste the `Containerfile` into **+ Add Image** (source mode
  `Containerfile`), or set an `oci_ref` pointing at a CUDA base image you
  control.
- **Git sync**: connect a repo containing this directory; `gitsync` imports
  the manifest and queues a build.

Keep `image.yaml` values stable unless you intend to break the manifest
contract test.

# Vendored iPXE Bootloaders

Upstream project: [iPXE](https://ipxe.org/) — https://boot.ipxe.org/
Vendored version: `2.0.0+ (g53685)` (upstream `version.txt` as of 2026-12-13)
Downloaded: 2026-12-13 from the URLs below.

| File | Source URL | Used for |
| :--- | :--- | :--- |
| `undionly.kpxe` | https://boot.ipxe.org/undionly.kpxe | BIOS (legacy) PXE clients |
| `x86_64-efi/ipxe.efi` | https://boot.ipxe.org/x86_64-efi/ipxe.efi | UEFI clients, amd64 |
| `arm64-efi/ipxe.efi` | https://boot.ipxe.org/arm64-efi/ipxe.efi | UEFI clients, arm64 |

## Why vendored

- Reproducible, network-independent image builds: the runtime Dockerfile COPYs
  these files instead of downloading them at build time.
- The binaries are pinned to the version above; upgrading is a deliberate,
  reviewed change (re-download, re-hash, update this file and `SHA256SUMS`).
- Both UEFI architectures ship in the image because a FastFarm deployment may
  mix amd64 and arm64 nodes; `packaging/entrypoint.sh` stages the one matching
  the FastFarm host architecture as the single `/data/bootloaders/ipxe.efi`
  name the TFTP server and health checks expect (internal/pxe/health.go).

## Verifying

From this directory:

```sh
sha256sum -c SHA256SUMS
```

The runtime Dockerfile also re-verifies these checksums at image build time
(`sha256sum -c SHA256SUMS` in the runtime stage), so a tampered or corrupt
vendor tree fails the build instead of shipping.

## Upgrading

1. Download the new files from boot.ipxe.org (same URLs).
2. Record the new upstream `version.txt` value here.
3. Regenerate `SHA256SUMS` (`sha256sum undionly.kpxe x86_64-efi/ipxe.efi
   arm64-efi/ipxe.efi > SHA256SUMS`).
4. Re-run the CI container build and a PXE smoke test if available.
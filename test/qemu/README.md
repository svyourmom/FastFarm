# FastFarm QEMU Real PXE E2E Harness

`run-pxe-e2e.sh` exercises the **actual shipped FastFarm container image** end-to-end against a real diskless QEMU VM inside an isolated Linux network namespace—with zero impact on the host's LAN or DHCP server.

## What It Tests

1. Creates an isolated 2-NIC network namespace (`wan0` upstream with default route + unconfigured `br-ff` cluster bridge + `tap-vm`).
2. Launches the built FastFarm container (`FF_IMAGE`, default `fastfarm:e2e`) in **Head-Node Mode** (`FF_DHCP_ENABLED=true`, `FF_DHCP_INTERFACE=br-ff`, `FF_DHCP_CIDR=10.77.0.1/24`, ephemeral `FF_SSH_PUBKEY`).
3. Boots a diskless QEMU VM over PXE in one of three firmware/architecture modes:
   - `x86_64-uefi` — `OVMF` → Option 93 → `ipxe-x86_64.efi` → Discovery OS → `default-x86_64` → **Online**
   - `x86_64-bios` — `SeaBIOS` → Option 93 → `undionly.kpxe` (`cpuid` 64-bit) → Discovery OS → `default-x86_64` → **Online**
   - `arm64-uefi` — `AAVMF` → Option 93 → `ipxe-arm64.efi` → Discovery OS → `default-arm64` → **Online**
4. Verifies derived architecture tags (`#x86_64` / `#arm64`), TFTP/iPXE/DHCP counters, and `ssh root@<ip> uname -m` using the injected SSH key.
5. Always writes diagnostics (`serial.log`, `fastfarm-docker.log`, `/api/v1/{pxe/health,nodes,images,logs}`, `net-state.txt`) into `ART_DIR` before cleaning up containers and the netns.

## Running Locally on Linux

```bash
# 1. Build a local container image (bundles/ optional; single-arch fallback works too)
docker build -t fastfarm:e2e .

# 2. Run one firmware mode (requires qemu-system-*, ovmf / qemu-efi-aarch64, iproute2, jq)
sudo bash test/qemu/run-pxe-e2e.sh x86_64-uefi
sudo bash test/qemu/run-pxe-e2e.sh x86_64-bios
sudo bash test/qemu/run-pxe-e2e.sh arm64-uefi   # on an arm64 Linux host
```

# NVIDIA UEFI Unlocker (`nv-uefi-unlocker`) in FastFarm

FastFarm integrates [physicsdolphin/nv-uefi-unlocker](https://github.com/physicsdolphin/nv-uefi-unlocker) directly into the diskless UEFI PXE boot chain. On opted-in `x86_64` nodes with supported NVIDIA GPUs, iPXE fetches `BOOTX64.EFI`, the node's generated `tx.ini`, and only the firmware blobs needed for that node's detected GPU family into UEFI RAM, executes the unlocker, frees the images, and immediately chains into the node's normal Linux kernel and rootfs — with zero writes to local disk or GPU EEPROM.

> [!IMPORTANT]
> **Volatile pre-boot replay only.** `nv-uefi-unlocker` patches GPU state in memory/BAR0 during UEFI boot and never flashes GPU VBIOS/EEPROM. Cold power-cycling a node clears all unlocked state. Secure Boot must be disabled and the node must boot UEFI `x86_64` (Legacy BIOS and `arm64` nodes automatically skip the unlocker preamble).

---

## 1. Supported Hardware Matrix

FastFarm inspects the PCI IDs reported during Discovery OS checkin (`0x10de:<device_id>`) and maps each supported GPU to its upstream asset family:

| Asset Family | Architecture / Series | Notes |
|---|---|---|
| `tu10x` | Turing RTX 20 / Quadro RTX (`TU102`, `TU104`, `TU106`) | Supports `tu10x_payload = all-gates` (default, required for TPC/GPC unlock) or `ss` (conservative 2-write). |
| `tu11x` | Turing GTX 16 (`TU116`, `TU117`) | Requires `tu11x` asset staging. |
| `ga102` | Ampere RTX 30 / A-series (`GA102`, `GA104`, `GA106`, `GA107`) | Does **not** include datacenter `GA100` (`0x20b*` / `0x20f*`, HBM2e). |
| `ad102` | Ada Lovelace RTX 40 / L-series (`AD102`, `AD103`, `AD104`, `AD106`, `AD107`) | Requires `ad102` asset staging. |

Unsupported NVIDIA GPUs (Kepler/Maxwell/Pascal, `GA100`, Hopper `H100`/`H200`, Blackwell, etc.) and non-NVIDIA nodes are never mapped to a family and never receive the unlocker iPXE preamble.

---

## 2. Quick Start

1. **Stage firmware assets** on the **PXE Boot (`/pxe`)** page under **NVIDIA UEFI Unlocker**:
   - FastFarm bundles the compiled open-source `BOOTX64.EFI` and `nvuu-assets` CLI (pinned `v2.3.0-rc7`), but **never** bundles proprietary NVIDIA firmware blobs.
   - Click **Stage Assets** for the family you need (or **All families**). FastFarm downloads and SHA-256 verifies the blobs into `/data/unlocker/assets/`.
   - **Air-gapped / offline setup**: pre-stage the files on a connected machine and drop them into `/data/unlocker/assets/` (matching the upstream filenames expected for your family). FastFarm detects staged files automatically on disk.
2. **Enable Global Boot Policy** on `/pxe`:
   - Start with **Mode = `tagged`** (`#nv-unlock` nodes only).
   - Keep **Countdown = `3`** seconds (allows interrupting from UEFI console if needed) and **Failure Policy = `continue`**.
   - Click **Save Policy**.
3. **Opt in a node** on **Inventory (`/inventory`)**:
   - Open the node in the **Node Inspector** → **NVIDIA UEFI Unlocker** section and click **Add `#nv-unlock`** (or add `#nv-unlock` manually in Tags).
   - If you use **Mode = `all`**, every `x86_64` node with a detected supported family gets unlocked unless tagged `#no-nv-unlock`.
4. **Reboot the node**:
   - On next UEFI PXE boot, FastFarm injects the unlocker preamble before the Linux kernel and appends `FF_NV_UNLOCK=1` to the kernel command line.
   - Watch the live boot logs on `/logs` and check the **Unlock Verdict** badge (`Unlocked`, `Partial unlock`, `Locked`, or `Unlock error`) in **Inventory**.

---

## 3. Boot Flow & Generated `tx.ini`

For an eligible UEFI `x86_64` node whose required family assets are staged:

1. `GET /boot/{mac}` emits an iPXE preamble gated by `iseq ${platform} efi || goto ff_boot`.
2. iPXE fetches `BOOTX64.EFI`, `GET /boot/{mac}/unlocker.ini` (stored in UEFI RAM as `tx.ini`), and the exact family blobs from `/assets/unlocker/<file>` (plus `tx-no-early-reconnect.txt` when `reconnect = off`).
3. iPXE runs `chain BOOTX64.EFI`, then immediately `imgfree`s all unlocker files before booting the target Linux kernel with `FF_NV_UNLOCK=1`.
4. Any previous boot's `nv_unlock_status` / `nv_unlock_detail` is cleared on PXE script fetch, Discovery checkin, or offline timeout so Inventory never shows a stale verdict from an older boot.

### Common `tx.ini` Recipes

Use **Advanced → Global Extra `tx.ini` Lines** on `/pxe` for fleet-wide options, or **Per-Node `tx.ini` Override** in the Inventory Node Inspector (merged after global lines, so per-node keys win). FastFarm validates every key/value against the known `nv-uefi-unlocker` schema on save.

```ini
# Resize PCIe BAR1 automatically (Resizable BAR)
rebar = auto

# Unlock disabled TPCs or GPCs (use cautiously — silicon lottery applies;
# on TU10x, ensure tu10x_payload = all-gates is selected and re-staged)
tpc_unlock = all-off
gpc_unlock = all-off

# Target a single GPU on a multi-GPU host by PCI Bus:Device.Function
select_bdf = 01:00.0
```

> [!TIP]
> If a server motherboard BIOS hangs or black-screens during UEFI video reinitialization, set **GOP Reconnect = `off`** in Global Boot Policy (this stages `tx-no-early-reconnect.txt` and emits `reconnect = off` in `tx.ini`).

---

## 4. Integration with `k8s-nvdriver` & Kubernetes Scheduling

When a node boots with `FF_NV_UNLOCK=1` on its kernel command line (for example, using [`svyourmom/fastfarm-images/x86_64/k8s-nvdriver`](https://github.com/svyourmom/fastfarm-images/tree/main/x86_64/k8s-nvdriver)):

- The image's boot-time verification unit (`nv-unlock-verify.service`) runs after the NVIDIA driver initializes, checks `nvidia-smi` / PCI BAR1 / active unlock state, logs a structured `[nv-unlock]` line to FastFarm's log stream, and writes:
  - `/run/fastfarm/nv-unlock-state` (`NV_UNLOCK_STATUS=unlocked|partial|locked|error` and `NV_UNLOCK_DETAIL=...`) — picked up automatically by `fastfarm-ready.sh` and reported in `/ready` heartbeats so the **Unlock Verdict** badge updates on `/inventory`.
  - `/run/fastfarm/k3s-node-labels` (`fastfarm.dev/nv-unlocked=true|false`) — picked up automatically by `k8s-agent.sh` and passed to `k3s` via `--node-label`.
- Workloads that require an unlocked GPU can schedule onto verified nodes with:
  ```yaml
  nodeSelector:
    fastfarm.dev/nv-unlocked: "true"
  ```

---

## 5. Troubleshooting

### Seeing `LOCKED` with `fail_policy = "continue"`

When **Failure Policy** is set to `continue` (the default), if an iPXE fetch or `chain BOOTX64.EFI` fails, iPXE jumps to `:ff_unlock_fail` and continues booting the Linux kernel **with `FF_NV_UNLOCK=1` still present**. This is intentional so `nv-unlock-verify.service` runs and reports a clean `LOCKED` verdict to `/logs` and **Inventory** instead of staying silent.

Because of this, seeing **`LOCKED`** in `/logs` or on the Inventory badge can mean **either**:

1. **Pre-boot UEFI failure or skip**: e.g., `BOOTX64.EFI` failed to fetch/execute, Secure Boot blocked execution, the node booted in Legacy BIOS mode, or an asset fetch timed out.
   - *How to confirm*: Check the node's UEFI/IPMI serial console during iPXE boot for `[fastfarm] nv-uefi-unlocker failed` or Secure Boot errors, and check `/logs` for HTTP errors on `/assets/unlocker/...` or `/boot/{mac}/unlocker.ini`.
2. **In-OS driver FLR / D3cold relock**: `BOOTX64.EFI` unlocked the GPU in UEFI, but the Linux NVIDIA driver (or PCIe runtime PM / Function Level Reset during module load) reset the GPU and re-locked BAR0/fuse state.
   - *How to confirm*: Check `dmesg | grep -iE 'nvidia|nvrm|flr|pci'` on the node and verify `NVreg_EnableGpuFirmware=0` / driver module parameters in your `k8s-nvdriver` image if applicable for your GPU generation.

### Cold Power-Cycle Recovery

If an experimental `tx.ini` setting (such as `tpc_unlock` or `gpc_unlock`) causes GPU instability, hangs, or display corruption:

1. Set **Mode = `off`** on `/pxe` (or remove `#nv-unlock` / add `#no-nv-unlock` on the affected node).
2. Perform a **cold power-cycle** (full power off / AC or BMC chassis power cycle — a warm OS reboot may preserve volatile GPU state across reset).
3. Boot normally; the GPU returns to factory locked state.

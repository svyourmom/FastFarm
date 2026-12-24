# FastFarm — Mixed-Architecture PXE (`x86_64` + `arm64`)

> **User Guide**: How a single FastFarm host serves `x86_64` and `arm64` nodes
> (UEFI and Legacy BIOS) at the same time, the router DHCP Option 93 setup for
> the common DHCP servers, and what happens when a client architecture is not
> supported. For built-in/custom image rules see [CUSTOM_IMAGES.md](./CUSTOM_IMAGES.md);
> for the normative API contract see [DESIGN_SPEC.md](./DESIGN_SPEC.md).

---

## 1. How It Works

Every FastFarm image ships **both** architectures inside it. The TFTP root is
staged at startup with:

| TFTP-root file | For | DHCP Option 93 (client arch) |
| --- | --- | --- |
| `undionly.kpxe` | Legacy BIOS (x86) | `0` |
| `ipxe-x86_64.efi` | UEFI `x86_64` | `7` or `9` |
| `ipxe-arm64.efi` | UEFI `arm64` | `11` |
| `ipxe.efi` | host-arch alias (single-arch routers, §4) | — |
| `autoexec.ipxe` | generated at startup; breaks the chainload DHCP loop | — |

The boot chain, start to finish:

1. **DHCP**: your router answers with **Option 66** = the FastFarm host IP and
   an **Option 67** bootfile chosen from the client's **Option 93**
   architecture report (§3 has per-server snippets).
2. **iPXE**: the firmware TFTP-downloads the matching iPXE binary. iPXE
   automatically executes `autoexec.ipxe` from the TFTP root, which reports
   the client architecture to the API:
   - `set arch ${buildarch}` — the architecture the iPXE binary was compiled
     for (`x86_64`, `arm64`, `i386`, …).
   - Legacy BIOS nodes boot the 32-bit `undionly.kpxe` stub even on 64-bit
     hardware, so an `i386` build is promoted with
     `iseq ${buildarch} i386 && cpuid --ext 29 && set arch x86_64` — the
     documented long-mode check. A 32-bit-only CPU fails the check and stays
     `i386` (unsupported, §5).
   - `chain http://<fastfarm>/boot/<mac>.ipxe?arch=${arch}`.
3. **Per-arch Discovery OS**: the API serves the boot script for the client's
   architecture, pulling kernel/initrd from the per-arch bundle
   (`/assets/discovery-x86_64/{vmlinuz,initrd.img}` or
   `/assets/discovery-arm64/{vmlinuz,initrd.img}`) with arch-appropriate
   console args:
   - `x86_64`: `console=tty0 console=ttyS0,115200 earlyprintk=efi FF_SERVER=<base>`
   - `arm64`: `console=tty0 console=ttyAMA0,115200 FF_SERVER=<base>` (PL011
     serial — the console every supported arm64 board exposes; `earlyprintk`
     is x86-only and is never sent to arm64).
4. **Checkin & image selection**: Discovery OS boots, reports hardware
   (including `arch`) via `POST /api/v1/checkin`, and the server selects the
   built-in **`default-x86_64`** / **`default-arm64`** starter image (or a
   matching custom image, §6). The node boots it, `fastfarm-ready` calls back,
   and the node goes **Online** on the dashboard.

## 2. Supported Client Architectures

| Option 93 | Firmware | Bootfile | Result |
| --- | --- | --- | --- |
| `0` | Legacy BIOS (x86) | `undionly.kpxe` | 64-bit CPU promoted via `cpuid --ext 29` → `x86_64`; a true 32-bit-only CPU → `arch_missing` (§5) |
| `6` | UEFI IA-32 (32-bit x86) | — | Unsupported → `arch_missing` |
| `7` / `9` | UEFI `x86_64` | `ipxe-x86_64.efi` | `x86_64` |
| `10` | UEFI ARM32 | — | Unsupported → `arch_missing` |
| `11` | UEFI `arm64` | `ipxe-arm64.efi` | `arm64` |
| *(missing)* | legacy firmware without Option 93 | default Option 67 | whatever the default bootfile is; usually the BIOS path |

> **Why match both `7` and `9`?** The original RFC 4578 table swapped these
> two values (corrected by erratum); real-world firmware sends either. Both
> mean 64-bit x86 UEFI, so matching both to `ipxe-x86_64.efi` is the safe
> choice — every snippet below does.

---

## 3. DHCP Server Configuration (Option 93)

All snippets assume the FastFarm host is `192.168.1.50` — replace it with
your host IP (the PXE page shows it live). The TFTP root FastFarm serves is
flat: bootfiles are referenced by bare filename.

### dnsmasq

```text
# /etc/dnsmasq.d/fastfarm-pxe.conf
# Break the Legacy BIOS undionly.kpxe chainload loop once iPXE is running
dhcp-match=set:ipxe,175

# Tag non-iPXE PXE firmware by its Option 93 client-arch report
dhcp-match=set:efi-x86-64,option:client-arch,7
dhcp-match=set:efi-x86-64,option:client-arch,9
dhcp-match=set:efi-arm64,option:client-arch,11

# Per-arch bootfiles + FastFarm host IP (sets BOOTP siaddr / Option 66)
dhcp-boot=tag:ipxe,autoexec.ipxe,,192.168.1.50
dhcp-boot=tag:!ipxe,tag:efi-x86-64,ipxe-x86_64.efi,,192.168.1.50
dhcp-boot=tag:!ipxe,tag:efi-arm64,ipxe-arm64.efi,,192.168.1.50
dhcp-boot=undionly.kpxe,,192.168.1.50
```

### ISC dhcpd

```text
# /etc/dhcp/dhcpd.conf
# REQUIRED: declare Option 93 before using it. Without this declaration the
# config parses but `option arch = ...` comparisons NEVER match.
option arch code 93 = unsigned integer 16;   # RFC 4578

subnet 192.168.1.0 netmask 255.255.255.0 {
  range 192.168.1.100 192.168.1.200;
  next-server 192.168.1.50;                  # Option 66

  if exists user-class and option user-class = "iPXE" {
    filename "autoexec.ipxe";
  } elsif option arch = 00:07 or option arch = 00:09 {
    filename "ipxe-x86_64.efi";
  } elsif option arch = 00:0b {
    filename "ipxe-arm64.efi";
  } else {
    filename "undionly.kpxe";
  }
}
```

> **ISC gotcha**: compare the **raw bytes** (`00:07`, `00:09`, `00:0b`), not
> a bare integer (`option arch = 7`). Option 93 is a 16-bit value; a bare
> integer comparison parses but never matches, and nodes silently fall back
> to the default BIOS bootfile.

### Kea DHCPv4

```json
{
  "Dhcp4": {
    "client-classes": [
      {
        "name": "pxe-ipxe",
        "test": "option[77].hex == 'iPXE' or option[175].exists",
        "next-server": "192.168.1.50",
        "boot-file-name": "autoexec.ipxe"
      },
      {
        "name": "pxe-uefi-x86_64",
        "test": "not member('pxe-ipxe') and (option[93].hex == 0x0007 or option[93].hex == 0x0009)",
        "next-server": "192.168.1.50",
        "boot-file-name": "ipxe-x86_64.efi"
      },
      {
        "name": "pxe-uefi-arm64",
        "test": "not member('pxe-ipxe') and option[93].hex == 0x000b",
        "next-server": "192.168.1.50",
        "boot-file-name": "ipxe-arm64.efi"
      },
      {
        "name": "pxe-bios",
        "test": "not member('pxe-ipxe') and option[93].hex == 0x0000",
        "next-server": "192.168.1.50",
        "boot-file-name": "undionly.kpxe"
      }
    ]
  }
}
```

Kea fills the BOOTP `file` field from `boot-file-name` (Option 67) and
`siaddr` from `next-server` (Option 66), so the class covers both.

### Router UIs without Option 93 matching

pfSense, OPNsense, UniFi and most consumer routers expose a single global
Option 67 filename. See §4 for how to run those setups against FastFarm.

> The **PXE page** in the Web UI renders the dnsmasq and ISC dhcpd snippets
> live (with your host IP baked in) under *Router DHCP Settings*.

---

## 4. Single-Arch Routers & the `ipxe.efi` Alias

- **Firmware-homogeneous fleet**: just set the router's single Option 67 to
  the matching binary — `ipxe-x86_64.efi` (x86_64 UEFI nodes),
  `ipxe-arm64.efi` (arm64 UEFI nodes), or `undionly.kpxe` (BIOS nodes). No
  Option 93 matching needed.
- **`ipxe.efi` alias**: the TFTP root also contains `ipxe.efi`, a copy of
  the iPXE UEFI binary for the **FastFarm host's** architecture. It exists
  for routers that hardcode that filename; use it only when the host arch
  equals your nodes' arch.
- **Mixed-arch fleet behind a router with no Option 93 support**: run
  dnsmasq in ProxyDHCP mode on a box on the node VLAN — add
  `dhcp-range=<subnet>,proxy` (e.g. `dhcp-range=192.168.1.0,proxy`) plus the
  `dhcp-match` / `dhcp-boot` rules from §3 so your existing router keeps
  assigning IP addresses while dnsmasq supplies Option 66/67 per arch — or
  move DHCP to that box.

## 5. Unsupported Architectures

A client is refused when it reports an architecture FastFarm cannot boot —
true 32-bit x86 (`i386` without long mode), 32-bit ARM, RISC-V, IA-64, or
anything unknown — or when it requests a supported arch whose Discovery
bundle is not staged on this host.

What happens:

- **The node** receives a diagnostic iPXE script (`arch_missing`): it echoes
  the requested arch and the arches actually staged, then exits — the node
  drops to the iPXE shell instead of hanging or booting the wrong kernel.
- **The operator** sees a `core.EventError` on the SSE stream — surfaced in
  the **Live PXE Activity Feed** on the Dashboard — e.g.
  `no bootable image for architecture "i386"; staged discovery arches:
  [x86_64, arm64]`, plus a matching server log line (visible on the **Logs**
  page).

Typical fixes: verify the Option 67 ↔ Option 93 mapping in your DHCP config
(a BIOS bootfile handed to a UEFI client, or vice versa, is the usual
cause), and check the *Bootloaders & Built-In Images* readiness pills on
the PXE page for missing Discovery/default bundles.

## 6. Custom Images & Architecture

- The built-in starter images are per-arch: **`default-x86_64`** and
  **`default-arm64`**, seeded from the per-arch bundles (or built natively
  when no bundle is present). On upgrade from a pre-mixed-arch release the
  legacy `default` row is migrated onto `default-<arch>` automatically.
- **Grace Blackwell / DGX Spark (`arm64`)**: Discovery OS and
  `default-arm64` use Alpine 3.23 / Linux 6.18 LTS with `r8169` and staged
  `rtl_nic` firmware for RTL8127, plus `mlx5_core` for ConnectX-7/8 and
  BlueField-3. `atlantic` is `x86_64`-only in stock Alpine `linux-lts`, so it
  is staged best effort and skipped on `arm64`.
- **Custom images built from a `Containerfile` are host-native only**: the
  builder runs inside the FastFarm container, so an `x86_64` host produces
  `x86_64` images and an `arm64` host produces `arm64` images. It cannot
  cross-compile.
- **Cross-arch custom images**: point `image.yaml` at an `oci_ref` whose
  registry manifest covers the node's architecture (a multi-arch manifest
  list), or maintain per-arch tags. Full rules live in
  [CUSTOM_IMAGES.md](./CUSTOM_IMAGES.md).
- Automatic image selection strictly filters `image.arch == node.arch`: an
  `arm64` node will never automatically select an `x86_64` custom image (it
  skips mismatched images and falls back to `default-arm64`). Only an
  explicit operator **pin** in Node Inventory bypasses architecture
  filtering.

## 7. Notes & Limitations

- **Empty `?arch=` fallback**: a client that chains to FastFarm without
  reporting an architecture (hand-rolled scripts, very old firmware) is
  served the legacy flat `/assets/discovery/` alias — the host-arch
  kernel/initrd, but with the x86_64 kernel-args literal
  (`console=ttyS0,115200 earlyprintk=efi …`). Harmless on x86_64 hosts; on
  an arm64 host the serial-console args would be wrong. Proper Option 93 →
  bootfile mapping (§3) makes autoexec always report an arch, so this path
  is rarely hit.
- **Upgrading an arm64 host** from a pre-mixed-arch release: the migrated
  `default-arm64` row copies the old row's `kernel_args` (which defaulted to
  `ttyS0` before mixed-arch support). If serial console output is missing
  after upgrade, edit `default-arm64`'s `kernel_args` on the **Images** page
  to `console=tty0 console=ttyAMA0,115200` (builtin rows cannot be deleted).
- **True 32-bit x86, arm32 and other arches are not bootable** by design —
  see §5.
- **Local `docker build .`** (without CI bundles) builds the Discovery OS
  inline for the build host's architecture only: such an image serves the
  host arch. Mixed-arch serving uses the CI-published image plus the
  per-arch `bundles/` directory.

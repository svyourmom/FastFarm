# Discovery OS & node-ready agent (`discovery/`)

Track 1E deliverables (docs/WORK_PLAN.md §4): the minimal BusyBox initramfs
that hardware-inventories bare-metal nodes, plus the ready/heartbeat agent
baked into FastFarm target images.

| File | Role |
| :--- | :--- |
| `init` | PID 1: mounts pseudo-fs, DHCP (udhcpc), runs `scan.sh`, POSTs to `/api/v1/checkin` with exponential backoff; if the reply assigns no image yet (e.g. `default` still building), polls with a capped backoff (`FF_NO_IMAGE_WAIT`) instead of reboot-looping, then reboots |
| `scan.sh` | Collects CPU / RAM / NICs / PCI / block devices / DMI → one JSON object that unmarshals into `core.CheckinRequest` |
| `fastfarm-ready.sh` | Target-OS agent: waits for IPv4, injects the SSH pubkey, POSTs `/api/v1/nodes/{mac}/ready`, heartbeats every 30 s |
| `Dockerfile.discovery` | Builds the initramfs (`initrd.img`, gate < 40 MB). **Not built in Wave 1** — no Docker in the dev sandbox; lands with CI / Wave 3 (WORK_PLAN §5 Stage 3) |
| `doc.go`, `scan_test.go`, `agents_test.go` | Go contract tests: run the scripts against mock `/proc`+`/sys` fixtures and an `httptest` server, asserting the wire JSON matches the frozen `internal/core` DTOs |

All scripts are strict POSIX sh (BusyBox ash compatible — no bashisms) and
shellcheck-clean (`shellcheck -s sh`).

## Test hooks

The scripts are tested without touching real hardware or the network:

- `FIXTURE_ROOT=<dir>` — `scan.sh` reads `<dir>/proc` and `<dir>/sys` instead
  of the live ones (Go tests build these trees in `t.TempDir()`).
- `FF_SKIP_NET=1`, `FF_NO_REBOOT=1`, `FF_DELAY_BASE=0`, `FF_MAX_ATTEMPTS=n`,
  `FF_NO_IMAGE_WAIT=n`, `FF_NO_IMAGE_RETRY_DELAY=n`
  — make `init` deterministic and fast under test.
- `FF_SERVER`, `FF_IP`, `FF_MAC`, `FF_IMAGE`, `FF_HEARTBEAT_SEC`, `FF_RUNS`,
  `FF_SSH_DIR` — point `fastfarm-ready.sh` at a test server and bound its loop.

## Running the gates

```sh
shellcheck -s sh discovery/init discovery/scan.sh discovery/fastfarm-ready.sh
go test -race -count=1 ./discovery/...
```

`TestScanShRealSystem` additionally smoke-runs `scan.sh` against the host's
real `/proc` and `/sys` and requires a contract-valid report.

## Contract notes

- Primary MAC precedence: `FF_BOOT_MAC` → iPXE `BOOTIF=` kernel arg (dash
  format normalized) → first link-up NIC. All MACs are lowercased,
  colon-separated (matches `nodes.mac` normalization in the store).
- `arch` maps `aarch64` → `arm64` (contract vocabulary is `x86_64 | arm64`).
- PCI `summary` uses a small well-known-vendor table plus the raw device ID
  (e.g. `NVIDIA 0x2330`). A full PCI ID database is out of MVP scope — the
  auto-tagger (`internal/core/tagger.go`) consumes only `vendor_id`/`class`.
- Block `transport` is derived from the resolved sysfs device-symlink path
  (`nvme`/`ata`→`sata`/`usb`); synthetic devices (`loop*`, `ram*`, `dm-*`,
  `zram*`) are filtered out.
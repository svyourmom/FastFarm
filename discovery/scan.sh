#!/bin/sh
# scan.sh — FastFarm Discovery OS hardware scanner.
#
# Collects CPU, RAM, PCI/GPU, NIC, block-device, DMI/SMBIOS and clock
# telemetry (docs/DESIGN_SPEC.md §9.8) from standard Linux interfaces and
# prints ONE JSON object on stdout that unmarshals into core.CheckinRequest
# (internal/core/dto.go + types.go — the embedded HardwareReport fields are
# emitted at the top level).
#
# Constraints:
#   - POSIX sh only (runs under BusyBox ash in the initramfs; no bashisms).
#   - Never fails on missing/unreadable sysfs nodes: every field degrades to
#     its zero value, so discovery works on minimal/VM hardware.
#
# Test hook:
#   FIXTURE_ROOT=/path  redirects every /proc, /sys and /etc read to
#                       $FIXTURE_ROOT/{proc,sys,etc} (used by the Go contract
#                       tests in this directory with mock trees).
#
# Env overrides:
#   FF_BOOT_MAC   force the primary boot MAC (skips BOOTIF/NIC auto-detect)

set -u

ROOT="${FIXTURE_ROOT:-}"
PROC_ROOT="$ROOT/proc"
SYS_ROOT="$ROOT/sys"
ETC_ROOT="$ROOT/etc"

# ---------------------------------------------------------------- utilities

# read_first_line <path> — first line of <path> on stdout ("" if unreadable).
read_first_line() {
    line=""
    if [ -r "$1" ]; then
        IFS= read -r line <"$1" 2>/dev/null || line=""
    fi
    printf "%s" "$line"
}

# sanitize <string> — strip control characters (JSON strings may not contain
# raw 0x00–0x1f; sysfs/proc values are otherwise plain ASCII).
sanitize() {
    printf "%s" "$1" | tr -d "\000-\037"
}

# json_escape <string> — escape backslash and double-quote for JSON.
# Input must be pre-sanitized (no raw control characters).
json_escape() {
    printf "%s" "$1" | sed -e "s/\\\\/\\\\\\\\/g" -e "s/\"/\\\\\"/g"
}

# is_num <string> — true when <string> is a non-negative decimal integer.
is_num() {
    case "$1" in
        "" | *[!0-9]*) return 1 ;;
        *) return 0 ;;
    esac
}

# normalize_mac <mac> — lowercase, colon-separated. Accepts aa:bb:...,
# AA-BB-..., and bare aabbccddeeff. Unparseable input is returned lowercased.
normalize_mac() {
    m=$(printf "%s" "$1" | tr "A-F" "a-f" | tr -d " ")
    case "$m" in
        *-*) m=$(printf "%s" "$m" | tr "-" ":") ;;
    esac
    case "$m" in
        *:*) printf "%s" "$m" ;;
        ????????????) printf "%s" "$m" | sed "s/../&:/g; s/:$//" ;;
        *) printf "%s" "$m" ;;
    esac
}

# cmdline_arg <key> — value of key=value in the kernel command line (last
# occurrence wins). Used for BOOTIF=/FF_*= boot parameters.
cmdline_arg() {
    tr " " "\n" <"$PROC_ROOT/cmdline" 2>/dev/null |
        grep "^$1=" | tail -n 1 | cut -d= -f2-
}

# ----------------------------------------------------------------- clock

# now_ms — epoch milliseconds on stdout; "0" when the clock is unusable
# (docs/DESIGN_SPEC.md §9.8). BusyBox date has no %N support (it prints
# nothing for %3N), so try the millisecond format first and verify a 13-digit
# result, then fall back to the midpoint of the whole-second bucket ("500").
# The server treats 0 as "not reported" and never computes a skew from it.
now_ms() {
    t=$(date +%s%3N 2>/dev/null)
    case "$t" in
        [0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9])
            printf "%s" "$t"
            return
            ;;
    esac
    s=$(date +%s 2>/dev/null)
    case "$s" in
        [0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9])
            printf "%s500" "$s"
            return
            ;;
    esac
    printf "0"
}

# detect_tz — the node IANA timezone on stdout ("" = unknown): the
# Debian-style /etc/timezone first, else the zoneinfo suffix of the
# /etc/localtime symlink. Read through FIXTURE_ROOT like /proc and /sys.
detect_tz() {
    tz=""
    if [ -r "$ETC_ROOT/timezone" ]; then
        tz=$(read_first_line "$ETC_ROOT/timezone")
    fi
    if [ -z "$tz" ] && [ -L "$ETC_ROOT/localtime" ]; then
        link=$(readlink "$ETC_ROOT/localtime" 2>/dev/null)
        case "$link" in
            */zoneinfo/*) tz=${link##*/zoneinfo/} ;;
        esac
    fi
    printf "%s" "$tz"
}

# rtc_utc_json — "true"/"false" when /etc/adjtime declares the hardware RTC
# mode (its last line is UTC or LOCAL), "" (unknown → the rtc_utc field is
# omitted) when the file is missing or declares neither.
rtc_utc_json() {
    [ -r "$ETC_ROOT/adjtime" ] || {
        printf ""
        return
    }
    mode=$(tail -n 1 "$ETC_ROOT/adjtime" 2>/dev/null | tr -d " \t\r")
    case "$mode" in
        UTC) printf "true" ;;
        LOCAL) printf "false" ;;
        *) printf "" ;;
    esac
}

# ------------------------------------------------------------- NIC inventory

nics_json=""
first_up_mac=""

for path in "$SYS_ROOT"/class/net/*; do
    [ -d "$path" ] || continue
    name=${path##*/}
    [ "$name" = "lo" ] && continue

    mac=$(sanitize "$(read_first_line "$path/address")")
    [ -n "$mac" ] || continue
    mac=$(normalize_mac "$mac")

    speed=$(read_first_line "$path/speed")
    is_num "$speed" || speed=0

    # Link state: prefer the carrier flag, fall back to operstate.
    link=0
    if [ -r "$path/carrier" ]; then
        [ "$(read_first_line "$path/carrier")" = "1" ] && link=1
    elif [ -r "$path/operstate" ]; then
        st=$(read_first_line "$path/operstate")
        if [ -n "$st" ] && [ "$st" != "down" ]; then
            link=1
        fi
    fi
    if [ "$link" = "1" ]; then
        linkbool=true
    else
        linkbool=false
    fi

    if [ -z "$first_up_mac" ] && [ "$link" = "1" ]; then
        first_up_mac="$mac"
    fi

    nic="{\"name\":\"$(json_escape "$name")\",\"mac\":\"$(json_escape "$mac")\",\"speed_mbps\":$speed,\"link_up\":$linkbool}"
    nics_json="${nics_json:+$nics_json,}$nic"
done

# ------------------------------------------------------------ primary MAC

boot_mac="${FF_BOOT_MAC:-}"
[ -n "$boot_mac" ] && boot_mac=$(normalize_mac "$boot_mac")
if [ -z "$boot_mac" ]; then
    bootif=$(cmdline_arg BOOTIF)
    case "$bootif" in
        01-*) bootif=${bootif#01-} ;; # iPXE BOOTIF hex-dash format
    esac
    boot_mac=$(normalize_mac "$bootif")
fi
[ -n "$boot_mac" ] || boot_mac="$first_up_mac"

# --------------------------------------------------------------- DMI / system

system_uuid=$(sanitize "$(read_first_line "$SYS_ROOT/class/dmi/id/product_uuid")")
manufacturer=$(sanitize "$(read_first_line "$SYS_ROOT/class/dmi/id/sys_vendor")")
product_name=$(sanitize "$(read_first_line "$SYS_ROOT/class/dmi/id/product_name")")
hostname=$(sanitize "$(read_first_line "$PROC_ROOT/sys/kernel/hostname")")

machine=$(uname -m 2>/dev/null || printf "unknown")
case "$machine" in
    aarch64 | arm64) arch="arm64" ;;
    *) arch="$machine" ;;
esac

# --------------------------------------------------------------------- CPU

cpuinfo="$PROC_ROOT/cpuinfo"
cpu_model=$(grep -m 1 -i "^model name" "$cpuinfo" 2>/dev/null |
    cut -d: -f2- | sed "s/^ //")
if [ -z "$cpu_model" ]; then
    # ARM layouts label the SoC line "Processor" (capital P — distinct from
    # the lowercase logical-CPU "processor" lines); never fail on absence.
    cpu_model=$(grep -m 1 "^Processor" "$cpuinfo" 2>/dev/null |
        cut -d: -f2- | sed "s/^ //")
fi
cpu_model=$(sanitize "$cpu_model")

cpu_threads=$(grep -c "^processor" "$cpuinfo" 2>/dev/null)
is_num "$cpu_threads" || cpu_threads=0
cpu_cores=$(grep -m 1 -i "^cpu cores" "$cpuinfo" 2>/dev/null |
    cut -d: -f2 | tr -d " ")
is_num "$cpu_cores" || cpu_cores="$cpu_threads" # no SMT info → 1:1 with threads
[ "$cpu_cores" -ge 1 ] 2>/dev/null || cpu_cores="$cpu_threads"

# ----------------------------------------------------------------- memory

# MemTotal is reported in kB; the contract wants MiB (integer division).
mem_kb=$(grep -m 1 "^MemTotal" "$PROC_ROOT/meminfo" 2>/dev/null |
    awk "{print \$2}")
is_num "$mem_kb" || mem_kb=0
memory_mib=$((mem_kb / 1024))

# ------------------------------------------------------------ PCI inventory

pci_json=""
for path in "$SYS_ROOT"/bus/pci/devices/*; do
    [ -d "$path" ] || continue
    vendor=$(sanitize "$(read_first_line "$path/vendor")")
    device=$(sanitize "$(read_first_line "$path/device")")
    class=$(sanitize "$(read_first_line "$path/class")")
    [ -n "$vendor" ] || continue

    # Human-readable summary: a small well-known vendor table plus the raw
    # device ID. A full PCI ID database is out of scope for the MVP — the
    # auto-tagger (internal/core/tagger.go) only consumes vendor_id/class.
    case "$vendor" in
        0x10de) vname="NVIDIA" ;;
        0x1002) vname="AMD" ;;
        0x15b3) vname="Mellanox" ;;
        0x8086) vname="Intel" ;;
        0x144d) vname="Samsung" ;;
        0x1025) vname="Acer" ;;
        0x17aa) vname="Lenovo" ;;
        *) vname="$vendor" ;;
    esac
    summary="$vname $device"

    sub_vendor=$(sanitize "$(read_first_line "$path/subsystem_vendor")")
    sub_device=$(sanitize "$(read_first_line "$path/subsystem_device")")
    subsystem=""
    if [ -n "$sub_vendor" ] && [ -n "$sub_device" ]; then
        subsystem="$sub_vendor $sub_device"
    fi

    pci="{\"vendor_id\":\"$(json_escape "$vendor")\",\"device_id\":\"$(json_escape "$device")\",\"class\":\"$(json_escape "$class")\",\"summary\":\"$(json_escape "$summary")\""
    if [ -n "$subsystem" ]; then
        pci="$pci,\"subsystem\":\"$(json_escape "$subsystem")\""
    fi
    pci="$pci}"
    pci_json="${pci_json:+$pci_json,}$pci"
done

# --------------------------------------------------------- block inventory

block_json=""
for path in "$SYS_ROOT"/block/*; do
    [ -d "$path" ] || continue
    name=${path##*/}
    # Skip synthetic/virtual block devices — they are not install targets.
    case "$name" in
        loop* | ram* | dm-* | zram*) continue ;;
    esac

    sectors=$(read_first_line "$path/size")
    is_num "$sectors" || sectors=0
    size_bytes=$((sectors * 512))

    # Transport is derived from the resolved device symlink path
    # (…/nvme0/nvme0n1, …/ata1/host…, …/usb1/…); model lives behind it.
    transport="unknown"
    devlink=$(readlink "$path/device" 2>/dev/null || true)
    case "$devlink" in
        *nvme*) transport="nvme" ;;
        *usb*) transport="usb" ;;
        *ata* | *scsi*) transport="sata" ;;
    esac
    model=$(sanitize "$(read_first_line "$path/device/model")")
    # NVMe model files are multi-line; keep the first line only.
    model=$(printf "%s" "$model" | head -n 1)

    blk="{\"name\":\"$(json_escape "$name")\",\"size_bytes\":$size_bytes,\"transport\":\"$transport\""
    if [ -n "$model" ]; then
        blk="$blk,\"model\":\"$(json_escape "$model")\""
    fi
    blk="$blk}"
    block_json="${block_json:+$block_json,}$blk"
done

# ------------------------------------------------------------------- output

out="{"
out="$out\"mac\":\"$(json_escape "$boot_mac")\""
[ -n "$hostname" ] && out="$out,\"hostname\":\"$(json_escape "$hostname")\""
[ -n "$system_uuid" ] && out="$out,\"system_uuid\":\"$(json_escape "$system_uuid")\""
[ -n "$manufacturer" ] && out="$out,\"manufacturer\":\"$(json_escape "$manufacturer")\""
[ -n "$product_name" ] && out="$out,\"product_name\":\"$(json_escape "$product_name")\""
out="$out,\"arch\":\"$arch\""
out="$out,\"cpu_model\":\"$(json_escape "$cpu_model")\""
out="$out,\"cpu_cores\":$cpu_cores,\"cpu_threads\":$cpu_threads,\"memory_mib\":$memory_mib"
out="$out,\"nics\":[$nics_json]"
out="$out,\"pci_devices\":[$pci_json]"
out="$out,\"block_devices\":[$block_json]"

# Clock telemetry (docs/DESIGN_SPEC.md §9.8): epoch-ms timestamp (0 =
# unknown), IANA timezone and the hardware-RTC mode — all additive, all
# omitted-or-zero when the initramfs cannot determine them.
out="$out,\"node_time_ms\":$(now_ms)"
node_tz=$(sanitize "$(detect_tz)")
[ -n "$node_tz" ] && out="$out,\"clock_tz\":\"$(json_escape "$node_tz")\""
rtc_json=$(rtc_utc_json)
[ -n "$rtc_json" ] && out="$out,\"rtc_utc\":$rtc_json"

out="$out}"

printf "%s\n" "$out"
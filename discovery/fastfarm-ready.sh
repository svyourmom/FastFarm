#!/bin/sh
# fastfarm-ready.sh — boot-ready callback + heartbeat agent for FastFarm
# target OS images (the default starter image bakes this in; custom images
# can copy it into their init hook).
#
# Behaviour (docs/DESIGN_SPEC.md §3 "Boot Confirmation & Heartbeat"):
#   1. wait for a usable IPv4 address (bounded)
#   2. inject the operator SSH public key (kernel arg, initramfs file, or
#      fetched from the FastFarm /boot/ssh_pubkey endpoint)
#   3. POST /api/v1/nodes/{mac}/ready with {ip, image, uptime_sec,
#      node_time_ms, clock_tz, rtc_utc} — FastFarm flips the node to
#      `online` and records the clock telemetry (server-computed skew,
#      docs/DESIGN_SPEC.md §9.8)
#   4. repeat the same POST every 30 s as a heartbeat (missed > 90 s ⇒ the
#      server-side sweeper marks the node `offline`)
#   5. honor a one-shot reboot_requested response by rebooting the OS
#
# Time management (docs/DESIGN_SPEC.md §9.8): once per boot the agent fetches
# the node-facing time config (GET /api/v1/nodes/{mac}/time-config) and
# applies it ephemerally in RAM — upstream NTP sources step the clock once
# (best effort), the default timezone goes into TZ, and the hardware RTC is
# written back ONLY when the opt-in switch (global setting or #rtc-sync tag)
# is on. Everything degrades gracefully: an unreachable server or a pre-time-
# management server (404) simply applies nothing.
#
# POSIX sh / BusyBox ash only.
#
# Env overrides (also settable as kernel args):
#   FF_SERVER          FastFarm host[:port] (scheme optional)
#   FF_MAC             node MAC (default: BOOTIF kernel arg, else first NIC)
#   FF_IMAGE           booted image name (default: "default")
#   FF_IP              skip IPv4 auto-detection
#   FF_SSH_PUBKEY      public key to inject into /root/.ssh/authorized_keys
#   FF_SSH_DIR         authorized_keys directory (default /root/.ssh; tests)
#   FF_WAIT_NET_SEC    max seconds to wait for an IP (default 60)
#   FF_HEARTBEAT_SEC   heartbeat interval (default 30)
#   FF_RUNS            stop after N successful posts (test hook; 0 = forever)
#   FF_NTPD_BIN        NTP client used for the one-shot step (default ntpd;
#                      tests point it at a fake)
#   FF_DATE_BIN        UTC clock writer for relay fallback (default date;
#                      tests point it at a fake)
#   FF_HWCLOCK_BIN     RTC writer used by the opt-in sync (default hwclock;
#                      tests point it at a fake)
#   FF_REBOOT_CMD      test hook command run instead of a real reboot
#   FF_K8S_STATE_FILE  key=value k8s identity handoff (default /run/fastfarm/k8s-state)
#   FF_K8S_READY_CMD   optional live readiness probe command (test hook)
#   FF_CONSOLE_TTY     physical console TTY for the one-time Online/reboot
#                      banner (default /dev/tty0; empty disables)

set -u

cmdline_arg() {
    tr " " "\n" < /proc/cmdline 2>/dev/null |
        grep "^$1=" | tail -n 1 | cut -d= -f2-
}

read_first_line() {
    line=""
    if [ -r "$1" ]; then
        IFS= read -r line <"$1" 2>/dev/null || line=""
    fi
    printf "%s" "$line"
}

normalize_mac() {
    m=$(printf "%s" "$1" | tr A-F a-f | tr -d " ")
    case "$m" in
        *-*) m=$(printf "%s" "$m" | tr "-" ":") ;;
    esac
    case "$m" in
        *:*) printf "%s" "$m" ;;
        ????????????) printf "%s" "$m" | sed "s/../&:/g; s/:$//" ;;
        *) printf "%s" "$m" ;;
    esac
}

json_escape() {
    printf "%s" "$1" | tr -d "\000-\037" | sed -e "s/\\\\/\\\\\\\\/g" -e "s/\"/\\\\\"/g"
}

# ------------------------------------------------------------- parameters

server="${FF_SERVER:-$(cmdline_arg FF_SERVER)}"
case "$server" in
    http://* | https://*) base="$server" ;;
    "") base="" ;;
    *) base="http://$server" ;;
esac

mac="${FF_MAC:-$(cmdline_arg FF_MAC)}"
[ -n "$mac" ] && mac=$(normalize_mac "$mac")
if [ -z "$mac" ]; then
    bootif=$(cmdline_arg BOOTIF)
    case "$bootif" in
        01-*) bootif=${bootif#01-} ;;
    esac
    mac=$(normalize_mac "$bootif")
fi
if [ -z "$mac" ]; then
    for path in /sys/class/net/*; do
        [ -d "$path" ] || continue
        name=${path##*/}
        [ "$name" = "lo" ] && continue
        candidate=$(normalize_mac "$(read_first_line "$path/address")")
        [ -n "$candidate" ] && { mac="$candidate"; break; }
    done
fi

image="${FF_IMAGE:-$(cmdline_arg FF_IMAGE)}"
[ -n "$image" ] || image="default"

heartbeat_sec="${FF_HEARTBEAT_SEC:-30}"
case "$heartbeat_sec" in "" | *[!0-9]*) heartbeat_sec=30 ;; esac
runs="${FF_RUNS:-0}"
case "$runs" in "" | *[!0-9]*) runs=0 ;; esac
ntp_bin="${FF_NTPD_BIN:-ntpd}"
date_bin="${FF_DATE_BIN:-date}"
hwclock_bin="${FF_HWCLOCK_BIN:-hwclock}"
console_tty="${FF_CONSOLE_TTY-/dev/tty0}"
k8s_state_file="${FF_K8S_STATE_FILE:-/run/fastfarm/k8s-state}"
k8s_ready_cmd="${FF_K8S_READY_CMD:-}"
nv_unlock_state_file="${FF_NV_UNLOCK_STATE_FILE:-/run/fastfarm/nv-unlock-state}"

# ------------------------------------------------------- wait for IPv4

detect_ip() {
    ip -4 -o addr show scope global 2>/dev/null |
        awk "{print \$4}" | cut -d/ -f1 | head -n 1
}

ip_addr="${FF_IP:-}"
if [ -z "$ip_addr" ]; then
    waited=0
    max_wait="${FF_WAIT_NET_SEC:-60}"
    while [ "$waited" -lt "$max_wait" ]; do
        ip_addr=$(detect_ip)
        [ -n "$ip_addr" ] && break
        waited=$((waited + 1))
        sleep 1
    done
fi

# ------------------------------------------------- SSH pubkey injection

inject_ssh_key() {
    key="${FF_SSH_PUBKEY:-}"
    if [ -z "$key" ] && [ -r /run/fastfarm/ssh_pubkey ]; then
        key=$(read_first_line /run/fastfarm/ssh_pubkey)
    fi
    if [ -z "$key" ] && [ -n "$base" ]; then
        # Wave 3.5: no key via kernel args or initramfs — pull the
        # operator key from the server. A 404 (no key configured) or any
        # fetch failure leaves $key empty: nothing to inject, boot goes on.
        key=$(wget -q -T 5 -O - "$base/boot/ssh_pubkey" 2>/dev/null | head -n 1)
    fi
    [ -n "$key" ] || return 0
    ssh_dir="${FF_SSH_DIR:-/root/.ssh}"
    mkdir -p "$ssh_dir" 2>/dev/null || return 0
    chmod 700 "$ssh_dir" 2>/dev/null || true
    auth="$ssh_dir/authorized_keys"
    touch "$auth" 2>/dev/null || return 0
    chmod 600 "$auth" 2>/dev/null || true
    grep -qxF "$key" "$auth" 2>/dev/null || printf "%s\n" "$key" >>"$auth"
}
inject_ssh_key

# ------------------------------------------------------- time management

# now_ms / detect_tz / rtc_utc_json — the same clock telemetry scan.sh
# reports on checkin (docs/DESIGN_SPEC.md §9.8); every ready heartbeat
# carries them so the server skew table stays fresh.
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

detect_tz() {
    tz=""
    if [ -r /etc/timezone ]; then
        IFS= read -r tz </etc/timezone 2>/dev/null || tz=""
    fi
    if [ -z "$tz" ] && [ -L /etc/localtime ]; then
        link=$(readlink /etc/localtime 2>/dev/null)
        case "$link" in
            */zoneinfo/*) tz=${link##*/zoneinfo/} ;;
        esac
    fi
    printf "%s" "$tz"
}

rtc_utc_json() {
    [ -r /etc/adjtime ] || {
        printf ""
        return
    }
    mode=$(tail -n 1 /etc/adjtime 2>/dev/null | tr -d " \t\r")
    case "$mode" in
        UTC) printf "true" ;;
        LOCAL) printf "false" ;;
        *) printf "" ;;
    esac
}

# fetch_time_config — one-shot GET of the node-facing time config
# (GET /api/v1/nodes/{mac}/time-config). Best effort: any failure (no server,
# network, or a pre-time-management server answering 404) leaves the defaults
# and the boot proceeds without applying anything.
ff_ntp_servers=""
ff_default_tz=""
ff_rtc_sync=0
ff_server_time_ms=""
fetch_time_config() {
    [ -n "$base" ] || return 1
    cfg=$(wget -q -T 5 -O - "$base/api/v1/nodes/$mac/time-config" 2>/dev/null) || return 1
    [ -n "$cfg" ] || return 1
    # "ntp_servers":["a","b"] → comma-separated (empty array → empty string).
    ff_ntp_servers=$(printf "%s" "$cfg" |
        sed -n "s/.*\"ntp_servers\":[[:space:]]*\[\([^]]*\)\].*/\1/p" |
        tr -d "\"" | tr -d "[:space:]")
    ff_default_tz=$(printf "%s" "$cfg" |
        sed -n "s/.*\"default_tz\":[[:space:]]*\"\([^\"]*\)\".*/\1/p")
    ff_server_time_ms=$(printf "%s" "$cfg" |
        sed -n "s/.*\"server_time_ms\":[[:space:]]*\([0-9][0-9]*\).*/\1/p")
    case "$cfg" in
        *"\"rtc_sync\":true"*) ff_rtc_sync=1 ;;
    esac
    return 0
}

# apply_time_config — apply the fetched config ephemerally in RAM
# (§9.8 "Non-Destructive by Default"): configured NTP peers step the clock
# once, in order, until one succeeds. Empty relay mode or failed NTP peers
# fall back to the FastFarm host clock over HTTP. The default timezone goes
# into TZ for this boot session, and the hardware RTC is written back ONLY
# when the opt-in switch (global setting or #rtc-sync tag) is on. Nothing
# persistent is ever touched by default.
apply_time_config() {
    synced=0
    if [ -n "$ff_ntp_servers" ]; then
        if command -v "$ntp_bin" >/dev/null 2>&1; then
            set -- "$ntp_bin"
        elif [ "$ntp_bin" = "ntpd" ] && command -v busybox >/dev/null 2>&1; then
            set -- busybox ntpd
        else
            set --
        fi
        if [ "$#" -gt 0 ]; then
            old_ifs=$IFS
            IFS=,
            for srv in $ff_ntp_servers; do
                [ -n "$srv" ] || continue
                if command -v timeout >/dev/null 2>&1; then
                    if timeout 10 "$@" -n -q -p "$srv" 2>/dev/null; then
                        synced=1
                        break
                    fi
                elif "$@" -n -q -p "$srv" 2>/dev/null; then
                    synced=1
                    break
                fi
            done
            IFS=$old_ifs
        fi
        if [ "$synced" != "1" ]; then
            echo "fastfarm-ready: WARNING — NTP sync failed; trying FastFarm relay clock" >&2
        fi
    fi
    if [ "$synced" != "1" ]; then
        case "$ff_server_time_ms" in
            "" | *[!0-9]*) ;;
            *)
                if [ "$ff_server_time_ms" -ge 1000000000000 ] 2>/dev/null; then
                    srv_sec=$(( (ff_server_time_ms + 500) / 1000 ))
                    if "$date_bin" -u -s "@$srv_sec" >/dev/null 2>&1; then
                        synced=1
                    else
                        echo "fastfarm-ready: WARNING — FastFarm relay clock step failed — continuing" >&2
                    fi
                fi
                ;;
        esac
    fi
    if [ -n "$ff_default_tz" ]; then
        export TZ="$ff_default_tz"
    fi
    if [ "$ff_rtc_sync" = "1" ]; then
        echo "fastfarm-ready: WARNING — hardware RTC sync enabled (global setting or #rtc-sync tag): writing system time to the BIOS/UEFI RTC" >&2
        if command -v "$hwclock_bin" >/dev/null 2>&1; then
            "$hwclock_bin" --systohc --utc 2>/dev/null ||
                echo "fastfarm-ready: hwclock --systohc --utc failed — continuing" >&2
        else
            echo "fastfarm-ready: hwclock not available — skipping RTC sync" >&2
        fi
    fi
}

fetch_time_config
apply_time_config

# ------------------------------------------------------------ ready loop

uptime_sec() {
    up=$(awk "{print int(\$1)}" /proc/uptime 2>/dev/null)
    case "$up" in "" | *[!0-9]*) up=0 ;; esac
    printf "%s" "$up"
}

can_write_console_tty() {
    [ -n "$console_tty" ] || return 1
    [ -w "$console_tty" ] || return 1
    [ -n "${FF_CONSOLE_TTY:-}" ] || [ -c "$console_tty" ]
}

print_ready_banner() {
    can_write_console_tty || return 0
    {
        printf "\n============================================================\n"
        printf "  FastFarm Online\n"
        printf "  Image: %s\n" "$image"
        printf "  IP:    %s\n" "$ip_addr"
        printf "  SSH:   ssh root@%s\n" "$ip_addr"
        printf "============================================================\n"
    } >"$console_tty" 2>/dev/null || true
}

trigger_reboot() {
    echo "fastfarm-ready: reboot requested by FastFarm — rebooting" >&2
    if can_write_console_tty; then
        printf "\nFastFarm: in-band reboot requested — rebooting...\n" >"$console_tty" 2>/dev/null || true
    fi
    sync 2>/dev/null || true
    if [ -n "${FF_REBOOT_CMD:-}" ]; then
        sh -c "$FF_REBOOT_CMD"
        exit 0
    fi
    if [ -d /run/systemd/system ] && command -v systemctl >/dev/null 2>&1; then
        systemctl reboot 2>/dev/null || reboot -f 2>/dev/null || echo b >/proc/sysrq-trigger 2>/dev/null || true
    else
        # The default image uses a shell script as PID 1, so plain reboot can
        # silently do nothing there. Use the direct forced reboot syscall.
        reboot -f 2>/dev/null || echo b >/proc/sysrq-trigger 2>/dev/null || true
    fi
}

# k8s-agent publishes a small key=value file before it launches k3s. Parse it
# without sourcing it: the file is data, not shell code, and a malformed line
# must never execute anything.
read_k8s_state() {
    k8s_node=""
    k8s_role=""
    k8s_bin=""
    k8s_kubeconfig=""
    [ -r "$k8s_state_file" ] || return 1
    while IFS="=" read -r k v; do
        case "$k" in
            K8S_NODE) k8s_node=$v ;;
            K8S_ROLE) k8s_role=$v ;;
            K8S_BIN) k8s_bin=$v ;;
            K8S_KUBECONFIG) k8s_kubeconfig=$v ;;
        esac
    done <"$k8s_state_file"
    [ -n "$k8s_node" ]
}

# check_k8s_ready prints true or false for the current heartbeat. The test hook
# is deliberately a command string so tests can exercise both probe outcomes.
check_k8s_ready() {
    if [ -n "$k8s_ready_cmd" ]; then
        if sh -c "$k8s_ready_cmd" >/dev/null 2>&1; then
            printf "true"
        else
            printf "false"
        fi
        return 0
    fi
    if [ "$k8s_role" = "control-plane" ]; then
        [ -s "$k8s_kubeconfig" ] || {
            printf "false"
            return 0
        }
        # k3s normally provides the kubectl subcommand. Also accept a
        # standalone kubectl for custom images and lightweight test harnesses.
        if command -v "$k8s_bin" >/dev/null 2>&1 || [ -x "$k8s_bin" ]; then
            set -- "$k8s_bin" kubectl --kubeconfig "$k8s_kubeconfig"
        elif command -v kubectl >/dev/null 2>&1; then
            set -- kubectl --kubeconfig "$k8s_kubeconfig"
        else
            printf "false"
            return 0
        fi
        ready=""
        if command -v timeout >/dev/null 2>&1; then
            ready=$(timeout 5 "$@" get node "$k8s_node" \
                -o "jsonpath={.status.conditions[?(@.type==\"Ready\")].status}" 2>/dev/null) || ready=""
        else
            ready=$("$@" get node "$k8s_node" \
                -o "jsonpath={.status.conditions[?(@.type==\"Ready\")].status}" 2>/dev/null) || ready=""
        fi
        if [ "$ready" = "True" ]; then
            printf "true"
        else
            printf "false"
        fi
        return 0
    fi
    health=$(wget -q -T 3 -O - "http://127.0.0.1:10248/healthz" 2>/dev/null) || health=""
    if [ "$health" = "ok" ]; then
        printf "true"
    else
        printf "false"
    fi
}

read_nv_unlock_state() {
    nv_unlock_status=""
    nv_unlock_detail=""
    [ -r "$nv_unlock_state_file" ] || return 1
    while IFS="=" read -r k v; do
        case "$k" in
            NV_UNLOCK_STATUS) nv_unlock_status=$v ;;
            NV_UNLOCK_DETAIL) nv_unlock_detail=$v ;;
        esac
    done <"$nv_unlock_state_file"
    [ -n "$nv_unlock_status" ]
}

post_ready() {
    [ -n "$base" ] || return 1
    body="{\"ip\":\"$(json_escape "$ip_addr")\",\"image\":\"$(json_escape "$image")\",\"uptime_sec\":$(uptime_sec),\"node_time_ms\":$(now_ms)"
    tz=$(json_escape "$(detect_tz)")
    [ -n "$tz" ] && body="$body,\"clock_tz\":\"$tz\""
    rtc=$(rtc_utc_json)
    [ -n "$rtc" ] && body="$body,\"rtc_utc\":$rtc"
    if read_k8s_state; then
        k8s_ready_json=$(check_k8s_ready)
        body="$body,\"k8s_node\":\"$(json_escape "$k8s_node")\",\"k8s_ready\":$k8s_ready_json"
    fi
    if read_nv_unlock_state; then
        body="$body,\"nv_unlock_status\":\"$(json_escape "$nv_unlock_status")\""
        [ -n "$nv_unlock_detail" ] && body="$body,\"nv_unlock_detail\":\"$(json_escape "$nv_unlock_detail")\""
    fi
    body="$body}"
    resp=$(wget -q -T 10 -O - \
        --header "Content-Type: application/json" \
        --post-data "$body" \
        "$base/api/v1/nodes/$mac/ready" 2>/dev/null) || return 1
    if printf "%s" "$resp" | grep -Eq "\"reboot_requested\"[[:space:]]*:[[:space:]]*true"; then
        trigger_reboot
    fi
    return 0
}

if [ -z "$base" ] || [ -z "$mac" ]; then
    echo "fastfarm-ready: FF_SERVER/MAC unresolved — agent idle" >&2
    exit 1
fi

posted=0
while :; do
    if post_ready; then
        posted=$((posted + 1))
        if [ "$posted" -eq 1 ]; then
            print_ready_banner
        fi
        if [ "$runs" -gt 0 ] && [ "$posted" -ge "$runs" ]; then
            exit 0
        fi
    fi
    sleep "$heartbeat_sec"
done

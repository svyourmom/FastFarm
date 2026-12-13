#!/bin/sh
# fastfarm-ready.sh — boot-ready callback + heartbeat agent for FastFarm
# target OS images (the default starter image bakes this in at
# /usr/local/bin/fastfarm-ready; custom images can copy it into their init
# hook).
#
# This file is the CANONICAL source for the default-image ready agent.
# packaging/default-image/Containerfile embeds a byte-for-byte copy of this
# file because the runtime image stages only the Containerfile into the
# buildah context, so a COPY of this file is not possible there. Keep the
# two copies in sync when editing.
#
# The boot contract (env vars, kernel args, POST shape) is IDENTICAL to
# discovery/fastfarm-ready.sh, which the Discovery OS runs; that file is a
# read-only reference and must not be imported or copied from here.
#
# Embedding constraint: the Containerfile writes embedded scripts with
# RUN printf lines whose arguments are single-quoted, and buildah hands the
# RUN body to the build container shell verbatim (RUN bodies get no variable
# expansion). Single quotes therefore protect every $ and backslash, but a
# single quote inside the script text would terminate its argument. This
# file is therefore written without any single quote characters.
#
# Behaviour (docs/DESIGN_SPEC.md §3 "Boot Confirmation & Heartbeat"):
#   1. wait for a usable IPv4 address (bounded)
#   2. inject the operator SSH public key (kernel arg, initramfs file, or
#      fetched from the /boot/ssh_pubkey endpoint on the server)
#   3. POST /api/v1/nodes/{mac}/ready with {ip, image, uptime_sec} — FastFarm
#      flips the node to `online`
#   4. repeat the same POST every 30 s as a heartbeat (missed > 90 s ⇒ the
#      server-side sweeper marks the node `offline`)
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

mac="${FF_MAC:-}"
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

# ------------------------------------------------------------ ready loop

uptime_sec() {
    up=$(awk "{print int(\$1)}" /proc/uptime 2>/dev/null)
    case "$up" in "" | *[!0-9]*) up=0 ;; esac
    printf "%s" "$up"
}

post_ready() {
    [ -n "$base" ] || return 1
    body="{\"ip\":\"$(json_escape "$ip_addr")\",\"image\":\"$(json_escape "$image")\",\"uptime_sec\":$(uptime_sec)}"
    wget -q -T 10 -O /dev/null \
        --header "Content-Type: application/json" \
        --post-data "$body" \
        "$base/api/v1/nodes/$mac/ready" 2>/dev/null
}

if [ -z "$base" ] || [ -z "$mac" ]; then
    echo "fastfarm-ready: FF_SERVER/MAC unresolved — agent idle" >&2
    exit 1
fi

posted=0
while :; do
    if post_ready; then
        posted=$((posted + 1))
        if [ "$runs" -gt 0 ] && [ "$posted" -ge "$runs" ]; then
            exit 0
        fi
    fi
    sleep "$heartbeat_sec"
done
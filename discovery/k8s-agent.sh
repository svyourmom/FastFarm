#!/bin/sh
# k8s-agent.sh — cluster join agent for FastFarm #k8s images (Slice A of the
# Kubernetes clustering plan, docs/PLANS/kubernetes-clustering.md).
#
# The k8s image bakes this in at /usr/local/bin/k8s-agent; its /sbin/init
# runs it instead of the plain fastfarm-ready agent. The standard heartbeat
# loop still runs underneath (this script launches fastfarm-ready in the
# background), so the node flips Online exactly like any other image.
#
# Behaviour:
#   1. resolve FF_SERVER / FF_MAC / FF_IMAGE (env or kernel args) and wait
#      for a usable IPv4 address — same knobs and helpers as
#      fastfarm-ready.sh
#   2. launch fastfarm-ready underneath (heartbeat: the node shows Online
#      even before a cluster assignment lands)
#   3. poll GET /api/v1/nodes/{mac}/cluster-config (D2) until the server
#      answers 200 — 404 means the node is not assigned yet, so retry with
#      a capped exponential backoff
#   4. dispatch on the assigned role:
#        control-plane: launch k3s server, wait for the kubeconfig k3s
#                       writes, POST it to
#                       /api/v1/clusters/{id}/kubeconfig?mac={mac} (D7)
#        worker:        wait (bounded, re-polling) until cp_endpoint is
#                       published — the CP node may still be booting — then
#                       launch k3s agent --server ... --token ... (k3s
#                       retries natively from there on)
#
# POSIX sh / BusyBox ash only. This file is embedded into a k8s image
# Containerfile via single-quoted printf chunks, so it must contain ZERO
# single-quote characters.
#
# Env overrides (also settable as kernel args):
#   FF_SERVER              FastFarm host[:port] (scheme optional)
#   FF_MAC                 node MAC (default: BOOTIF kernel arg, else first NIC)
#   FF_IMAGE               booted image name (default: "default")
#   FF_IP                  skip IPv4 auto-detection
#   FF_SSH_PUBKEY          passed through to the heartbeat agent underneath
#   FF_SSH_DIR             passed through to the heartbeat agent underneath
#   FF_WAIT_NET_SEC        max seconds to wait for an IP (default 60)
#   FF_HEARTBEAT_SEC       heartbeat interval for the agent underneath (default 30)
#   FF_RUNS                stop the heartbeat agent after N posts (test hook)
#   FF_CLUSTER_CONFIG_URL  full cluster-config URL override (tests)
#   FF_K8S_DRY_RUN         1 = skip launching k3s and the kubeconfig wait/upload
#                          (the kubeconfig file never appears without a real
#                          k3s server, so the whole CP tail is skipped too)
#   FF_K8S_POLL_BASE_SEC   initial cluster-config poll backoff (default 2)
#   FF_K8S_POLL_MAX_SEC    poll backoff cap (default 30)
#   FF_K8S_CP_WAIT_SEC     worker: max seconds to wait for cp_endpoint (default 600)
#   FF_KUBECONFIG_FILE     kubeconfig path k3s server writes (default /etc/rancher/k3s/k3s.yaml)
#   FF_K3S_BIN             k3s binary (default: k3s on PATH; the image installs /usr/local/bin/k3s)
#   FF_NODE_NAME           k3s node name + hostname (default: ff-<last 6 MAC hex chars>)
#   FF_K3S_LOG_DIR         directory for the k3s server/agent log files (default /var/log)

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

# json_field extracts a flat string field from a one-line JSON object
# (no jq in the target image; the cluster-config reply is flat with no
# escaped quotes inside the values we read).
json_field() {
    printf "%s" "$1" |
        sed -n "s/.*\"$2\":\"\\([^\"]*\\)\".*/\\1/p" |
        head -n 1
}

num_or() {
    case "$2" in
        "" | *[!0-9]*) printf "%s" "$1" ;;
        *) printf "%s" "$2" ;;
    esac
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

dry_run="${FF_K8S_DRY_RUN:-$(cmdline_arg FF_K8S_DRY_RUN)}"
[ "$dry_run" = "1" ] || dry_run=0

poll_base=$(num_or 2 "${FF_K8S_POLL_BASE_SEC:-$(cmdline_arg FF_K8S_POLL_BASE_SEC)}")
poll_max=$(num_or 30 "${FF_K8S_POLL_MAX_SEC:-$(cmdline_arg FF_K8S_POLL_MAX_SEC)}")
cp_wait=$(num_or 600 "${FF_K8S_CP_WAIT_SEC:-$(cmdline_arg FF_K8S_CP_WAIT_SEC)}")
kubeconfig_file="${FF_KUBECONFIG_FILE:-$(cmdline_arg FF_KUBECONFIG_FILE)}"
[ -n "$kubeconfig_file" ] || kubeconfig_file=/etc/rancher/k3s/k3s.yaml
k3s_bin="${FF_K3S_BIN:-$(cmdline_arg FF_K3S_BIN)}"
[ -n "$k3s_bin" ] || k3s_bin=k3s

if [ -z "$base" ] || [ -z "$mac" ]; then
    echo "k8s-agent: FF_SERVER/MAC unresolved — cannot fetch cluster config" >&2
    exit 1
fi

config_url="${FF_CLUSTER_CONFIG_URL:-}"
[ -n "$config_url" ] || config_url="$base/api/v1/nodes/$mac/cluster-config"

# ------------------------------------------------------- wait for IPv4

detect_ip() {
    ip -4 -o addr show scope global 2>/dev/null |
        awk "{print \$4}" | cut -d/ -f1 | head -n 1
}

ip_addr="${FF_IP:-}"
if [ -z "$ip_addr" ]; then
    waited=0
    max_wait=$(num_or 60 "${FF_WAIT_NET_SEC:-$(cmdline_arg FF_WAIT_NET_SEC)}")
    while [ "$waited" -lt "$max_wait" ]; do
        ip_addr=$(detect_ip)
        [ -n "$ip_addr" ] && break
        waited=$((waited + 1))
        sleep 1
    done
fi

# Export the resolved knobs so the heartbeat agent underneath (and k3s
# itself) inherit them even when they came from kernel args rather than the
# environment.
export FF_SERVER="$server"
export FF_MAC="$mac"
export FF_IP="$ip_addr"
export FF_IMAGE="$image"

# ------------------------------------------- heartbeat agent underneath

# Locate fastfarm-ready next to this script (discovery dir: fastfarm-ready.sh;
# target image: /usr/local/bin/fastfarm-ready) or at its installed path.
self_dir=$(dirname "$0" 2>/dev/null)
ready_agent=""
for candidate in "$self_dir/fastfarm-ready" "$self_dir/fastfarm-ready.sh" \
        /usr/local/bin/fastfarm-ready; do
    if [ -n "$candidate" ] && [ -x "$candidate" ]; then
        ready_agent="$candidate"
        break
    fi
done
if [ -n "$ready_agent" ]; then
    echo "k8s-agent: starting heartbeat agent underneath ($ready_agent)"
    "$ready_agent" &
else
    echo "k8s-agent: WARNING: fastfarm-ready not found — node will not flip Online" >&2
fi

# ------------------------------------------------- cluster-config poll

# Fetch cluster-config; on success print the body and return 0, on 404 /
# transport error return 1 (the node is unassigned, or the server is not
# reachable yet — both are retried).
fetch_config() {
    resp=$(wget -q -T 10 -O - "$config_url" 2>/dev/null) || return 1
    [ -n "$resp" ] || return 1
    printf "%s" "$resp"
}

echo "k8s-agent: polling $config_url for cluster assignment"
backoff=$poll_base
config=""
while :; do
    if config=$(fetch_config); then
        break
    fi
    echo "k8s-agent: no cluster assignment yet (server answered 404 or is unreachable); retrying in ${backoff}s"
    sleep "$backoff"
    backoff=$((backoff * 2))
    [ "$backoff" -le "$poll_max" ] || backoff=$poll_max
done

cluster_id=$(json_field "$config" id)
cluster_name=$(json_field "$config" name)
role=$(json_field "$config" role)
token=$(json_field "$config" token)
cp_endpoint=$(json_field "$config" cp_endpoint)

if [ -z "$cluster_id" ] || [ -z "$role" ]; then
    echo "k8s-agent: ERROR: cluster-config reply is missing id/role: $config" >&2
    exit 1
fi

echo "k8s-agent: assigned to cluster $cluster_id ($cluster_name) as $role"

mac_suffix=$(printf "%s" "$mac" | tr -d ":" | tail -c 6)
node_name="${FF_NODE_NAME:-$(cmdline_arg FF_NODE_NAME)}"
[ -n "$node_name" ] || node_name="ff-$mac_suffix"
log_dir="${FF_K3S_LOG_DIR:-/var/log}"
if [ "$dry_run" != "1" ]; then
    hostname "$node_name" 2>/dev/null || true
fi

# -------------------------------------------------------- role dispatch

upload_kubeconfig() {
    url="$base/api/v1/clusters/$cluster_id/kubeconfig?mac=$mac"
    kc_tmp="/tmp/fastfarm-kubeconfig.$$"
    if [ -n "$ip_addr" ]; then
        sed "s|https://127.0.0.1:6443|https://$ip_addr:6443|g" "$kubeconfig_file" >"$kc_tmp" 2>/dev/null ||
            cp "$kubeconfig_file" "$kc_tmp"
    else
        cp "$kubeconfig_file" "$kc_tmp"
    fi
    attempt=0
    backoff=$poll_base
    while :; do
        attempt=$((attempt + 1))
        if command -v curl >/dev/null 2>&1; then
            if curl -fsS -m 30 -X POST \
                    -H "Content-Type: application/yaml" \
                    --data-binary "@$kc_tmp" \
                    "$url" >/dev/null 2>&1; then
                rm -f "$kc_tmp"
                echo "k8s-agent: kubeconfig uploaded for cluster $cluster_id"
                return 0
            fi
        else
            if wget -q -T 30 -O /dev/null \
                    --header "Content-Type: application/yaml" \
                    --post-data "$(cat "$kc_tmp")" \
                    "$url" 2>/dev/null; then
                rm -f "$kc_tmp"
                echo "k8s-agent: kubeconfig uploaded for cluster $cluster_id"
                return 0
            fi
        fi
        echo "k8s-agent: kubeconfig upload attempt $attempt failed; retrying in ${backoff}s"
        sleep "$backoff"
        backoff=$((backoff * 2))
        [ "$backoff" -le "$poll_max" ] || backoff=$poll_max
    done
}

case "$role" in
control-plane)
    if [ "$dry_run" = "1" ]; then
        echo "k8s-agent: dry-run: would launch k3s server and upload the kubeconfig"
        exit 0
    fi
    echo "k8s-agent: launching k3s server as $node_name (log: $log_dir/k3s-server.log)"
    mkdir -p "$log_dir"
    set -- server --token "$token" --node-name "$node_name" --write-kubeconfig-mode 644
    if [ -n "$ip_addr" ]; then
        set -- "$@" --tls-san "$ip_addr" --node-ip "$ip_addr"
    fi
    "$k3s_bin" "$@" >>"$log_dir/k3s-server.log" 2>&1 &
    waited=0
    while [ ! -s "$kubeconfig_file" ]; do
        if [ "$waited" -ge 300 ]; then
            echo "k8s-agent: ERROR: $kubeconfig_file did not appear within 300s — is k3s server running? (log: $log_dir/k3s-server.log)" >&2
            exit 1
        fi
        waited=$((waited + 2))
        sleep 2
    done
    upload_kubeconfig
    exit 0
    ;;
worker)
    waited=0
    while [ -z "$cp_endpoint" ]; do
        if [ "$waited" -ge "$cp_wait" ]; then
            echo "k8s-agent: ERROR: control-plane endpoint never appeared after ${cp_wait}s — the CP node may not be online yet; the heartbeat agent keeps this node Online, re-poll later or reboot" >&2
            exit 1
        fi
        echo "k8s-agent: waiting for the control-plane endpoint (cluster $cluster_id); re-polling in ${poll_max}s"
        sleep "$poll_max"
        waited=$((waited + poll_max))
        config=$(fetch_config) || config=""
        cp_endpoint=$(json_field "$config" cp_endpoint)
        token=$(json_field "$config" token)
    done
    if [ "$dry_run" = "1" ]; then
        echo "k8s-agent: dry-run: would launch k3s agent --server $cp_endpoint"
        exit 0
    fi
    echo "k8s-agent: launching k3s agent as $node_name --server $cp_endpoint (log: $log_dir/k3s-agent.log)"
    mkdir -p "$log_dir"
    set -- agent --server "$cp_endpoint" --token "$token" --node-name "$node_name"
    if [ -n "$ip_addr" ]; then
        set -- "$@" --node-ip "$ip_addr"
    fi
    "$k3s_bin" "$@" >>"$log_dir/k3s-agent.log" 2>&1 &
    exit 0
    ;;
*)
    echo "k8s-agent: ERROR: unknown cluster role $role" >&2
    exit 1
    ;;
esac
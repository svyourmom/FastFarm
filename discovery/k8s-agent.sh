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
#                       /api/v1/clusters/{id}/kubeconfig?mac={mac} (D7), then
#                       run the add-on reconciler loop (GPU operators,
#                       Slice B): fetch the rendered HelmChart bundle with
#                       If-None-Match, apply or remove fastfarm-addons.yaml
#                       in the k3s server manifest dir, and report the
#                       observed HelmChart states + allocatable GPU counts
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
#   FF_K8S_JOIN_WAIT_SEC   worker: max seconds to wait for healthz (default 300; 0 skips)
#   FF_NODE_LOG_STREAM     1 = foreground and ship the live k3s-agent.log tail
#   FF_READY_PID_FILE      heartbeat PID guard (default /run/fastfarm/ready.pid)
#   FF_K8S_HEALTH_URL      worker health endpoint override (tests)
#   FF_KUBECONFIG_FILE     kubeconfig path k3s server writes (default /etc/rancher/k3s/k3s.yaml)
#   FF_K3S_BIN             k3s binary (default: k3s on PATH; the image installs /usr/local/bin/k3s)
#   FF_K8S_STATE_FILE      key=value handoff for fastfarm-ready (default /run/fastfarm/k8s-state)
#   FF_K3S_DEFAULT_RUNTIME optional containerd default runtime (for example nvidia)
#   FF_NODE_NAME           k3s node name + hostname (default: ff-<last 6 MAC hex chars>)
#   FF_K3S_LOG_DIR         directory for the k3s server/agent log files (default /var/log)
#   FF_K3S_MANIFEST_DIR    k3s server manifest dir the add-on bundle is
#                          written to (default /var/lib/rancher/k3s/server/manifests)
#   FF_K8S_ADDON_SYNC_SEC  add-on reconciler interval in seconds (default 30)
#   FF_K8S_ADDON_RUNS      stop the add-on reconciler after N ticks (test
#                          hook; default 0 = run forever)

set -u

# Keep caller-prepended PATH entries ahead of the image defaults. The k3s
# recipes install the binary under /usr/local, which is not present in every
# init PATH.
append_path() {
    case ":${PATH:-}:" in
        *":$1:"*) return 0 ;;
    esac
    if [ -n "${PATH:-}" ]; then
        PATH="$PATH:$1"
    else
        PATH="$1"
    fi
}
append_path /usr/local/sbin
append_path /usr/local/bin
export PATH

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

monotonic_sec() {
    if [ -r /proc/uptime ]; then
        uptime_raw=$(read_first_line /proc/uptime)
        uptime_sec=${uptime_raw%%.*}
        uptime_sec=${uptime_sec%% *}
        case "$uptime_sec" in
            "" | *[!0-9]*) ;;
            *)
                printf "%s\n" "$uptime_sec"
                return 0
                ;;
        esac
    fi
    date +%s 2>/dev/null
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

dry_run="${FF_K8S_DRY_RUN:-$(cmdline_arg FF_K8S_DRY_RUN)}"
[ "$dry_run" = "1" ] || dry_run=0

poll_base=$(num_or 2 "${FF_K8S_POLL_BASE_SEC:-$(cmdline_arg FF_K8S_POLL_BASE_SEC)}")
poll_max=$(num_or 30 "${FF_K8S_POLL_MAX_SEC:-$(cmdline_arg FF_K8S_POLL_MAX_SEC)}")
cp_wait=$(num_or 600 "${FF_K8S_CP_WAIT_SEC:-$(cmdline_arg FF_K8S_CP_WAIT_SEC)}")
join_wait=$(num_or 300 "${FF_K8S_JOIN_WAIT_SEC:-$(cmdline_arg FF_K8S_JOIN_WAIT_SEC)}")
node_log_stream="${FF_NODE_LOG_STREAM:-$(cmdline_arg FF_NODE_LOG_STREAM)}"
[ "$node_log_stream" = "1" ] || node_log_stream=0
health_url="${FF_K8S_HEALTH_URL:-$(cmdline_arg FF_K8S_HEALTH_URL)}"
[ -n "$health_url" ] || health_url=http://127.0.0.1:10248/healthz
ready_pid_file="${FF_READY_PID_FILE:-$(cmdline_arg FF_READY_PID_FILE)}"
[ -n "$ready_pid_file" ] || ready_pid_file=/run/fastfarm/ready.pid
kubeconfig_file="${FF_KUBECONFIG_FILE:-$(cmdline_arg FF_KUBECONFIG_FILE)}"
[ -n "$kubeconfig_file" ] || kubeconfig_file=/etc/rancher/k3s/k3s.yaml
k8s_state_file="${FF_K8S_STATE_FILE:-$(cmdline_arg FF_K8S_STATE_FILE)}"
k8s_state_file_explicit=0
if [ -n "$k8s_state_file" ]; then
    k8s_state_file_explicit=1
else
    k8s_state_file=/run/fastfarm/k8s-state
fi
# A dry run without an explicit handoff path must not consume state left by a
# previous real agent. Give its heartbeat a private, nonexistent path instead.
if [ "$dry_run" = "1" ] && [ "$k8s_state_file_explicit" != "1" ]; then
    k8s_state_file="/run/fastfarm/k8s-state.dry-run.$$"
fi
export FF_K8S_STATE_FILE="$k8s_state_file"
k3s_bin="${FF_K3S_BIN:-$(cmdline_arg FF_K3S_BIN)}"
if [ -z "$k3s_bin" ]; then
    if command -v k3s >/dev/null 2>&1; then
        k3s_bin=$(command -v k3s)
    elif [ -x /usr/local/bin/k3s ]; then
        k3s_bin=/usr/local/bin/k3s
    else
        k3s_bin=k3s
    fi
fi
default_runtime="${FF_K3S_DEFAULT_RUNTIME:-$(cmdline_arg FF_K3S_DEFAULT_RUNTIME)}"
node_labels_file="${FF_K3S_NODE_LABELS_FILE:-$(cmdline_arg FF_K3S_NODE_LABELS_FILE)}"
[ -n "$node_labels_file" ] || node_labels_file=/run/fastfarm/k3s-node-labels
addon_sync_sec=$(num_or 30 "${FF_K8S_ADDON_SYNC_SEC:-$(cmdline_arg FF_K8S_ADDON_SYNC_SEC)}")
addon_runs=$(num_or 0 "${FF_K8S_ADDON_RUNS:-$(cmdline_arg FF_K8S_ADDON_RUNS)}")
manifest_dir="${FF_K3S_MANIFEST_DIR:-$(cmdline_arg FF_K3S_MANIFEST_DIR)}"
[ -n "$manifest_dir" ] || manifest_dir=/var/lib/rancher/k3s/server/manifests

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
    ready_running=0
    if [ -r "$ready_pid_file" ]; then
        old_ready_pid=$(read_first_line "$ready_pid_file")
        case "$old_ready_pid" in
            "" | *[!0-9]*) old_ready_pid="" ;;
        esac
        if [ -n "$old_ready_pid" ] && kill -0 "$old_ready_pid" 2>/dev/null; then
            ready_running=1
        fi
    fi
    if [ "$ready_running" = "1" ]; then
        echo "k8s-agent: heartbeat agent already running (pid $old_ready_pid)"
    else
        echo "k8s-agent: starting heartbeat agent underneath ($ready_agent)"
        "$ready_agent" &
        ready_pid=$!
        ready_pid_dir=$(dirname "$ready_pid_file" 2>/dev/null)
        [ -n "$ready_pid_dir" ] && mkdir -p "$ready_pid_dir" 2>/dev/null || true
        if ! printf "%s\n" "$ready_pid" >"$ready_pid_file" 2>/dev/null; then
            echo "k8s-agent: WARNING: could not write heartbeat PID file $ready_pid_file" >&2
        fi
    fi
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

# The heartbeat agent starts before the assignment is known. Publish the
# resolved Kubernetes identity as soon as it is available, using a same-directory
# temporary file so readers never observe a partial state file. State handoff is
# best effort: a read-only or non-root test environment must not stop the agent.
write_k8s_state() {
    state_dir=$(dirname "$k8s_state_file" 2>/dev/null)
    [ -n "$state_dir" ] || return 0
    mkdir -p "$state_dir" 2>/dev/null || return 0
    state_tmp="$k8s_state_file.tmp.$$"
    if ! printf "K8S_NODE=%s\nK8S_ROLE=%s\nK8S_BIN=%s\nK8S_KUBECONFIG=%s\n" \
            "$node_name" "$role" "$k3s_bin" "$kubeconfig_file" >"$state_tmp" 2>/dev/null; then
        rm -f "$state_tmp" 2>/dev/null || true
        return 0
    fi
    if ! mv -f "$state_tmp" "$k8s_state_file" 2>/dev/null; then
        rm -f "$state_tmp" 2>/dev/null || true
    fi
}

# ensure_tmp_dir ensures a writable scratch directory exists for kubeconfig
# staging, add-on downloads, and bounded log-shipping payloads.
ensure_tmp_dir() {
    tmp_dir="${TMPDIR:-/tmp}"
    if [ ! -d "$tmp_dir" ]; then
        mkdir -p "$tmp_dir" 2>/dev/null || true
        [ "$tmp_dir" = "/tmp" ] && chmod 1777 "$tmp_dir" 2>/dev/null || true
    fi
    if [ ! -d "$tmp_dir" ] || [ ! -w "$tmp_dir" ]; then
        tmp_dir="/run/fastfarm"
        mkdir -p "$tmp_dir" 2>/dev/null || true
    fi
}

# ship_log_payload sends one bounded text file to the node log endpoint. curl
# is preferred; BusyBox wget is the fallback when curl is absent. All errors,
# including 404 from an older FastFarm server, are deliberately best effort.
ship_log_payload() {
    ship_url="$base/api/v1/nodes/$mac/logs?source=$1"
    ship_file="$2"
    ensure_tmp_dir
    # Bound every caller, including long milestone lines and kubectl output,
    # below the server 16 KiB request limit. The wget fallback is tighter.
    ship_bounded="$tmp_dir/fastfarm-log-send.$$"
    rm -f "$ship_bounded" 2>/dev/null || true
    if ! tail -c 12288 "$ship_file" 2>/dev/null >"$ship_bounded"; then
        rm -f "$ship_bounded" 2>/dev/null || true
        return 0
    fi
    if command -v curl >/dev/null 2>&1; then
        curl -fsS -m 5 -X POST -H "Content-Type: text/plain" \
            --data-binary "@$ship_bounded" "$ship_url" >/dev/null 2>&1 || true
    else
        ship_data=$(tail -c 4096 "$ship_bounded" 2>/dev/null)
        wget -q -T 5 -O /dev/null --header "Content-Type: text/plain" \
            --post-data "$ship_data" "$ship_url" >/dev/null 2>&1 || true
    fi
    rm -f "$ship_bounded" 2>/dev/null || true
}

ship_log_line() {
    ensure_tmp_dir
    ship_seq=$((ship_seq + 1))
    ship_tmp="$tmp_dir/fastfarm-log.$$.$ship_seq"
    if ! printf "%s\n" "$2" >"$ship_tmp" 2>/dev/null; then
        return 0
    fi
    ship_log_payload "$1" "$ship_tmp"
    rm -f "$ship_tmp" 2>/dev/null || true
}

ship_log_file_tail() {
    [ -r "$2" ] || return 0
    ensure_tmp_dir
    ship_seq=$((ship_seq + 1))
    ship_tmp="$tmp_dir/fastfarm-log.$$.$ship_seq"
    # Keep curl payloads below the server 16 KiB limit as well as bounding the
    # wget fallback to 4096 bytes in ship_log_payload.
    if ! tail -n "$3" "$2" 2>/dev/null | tail -c 12288 >"$ship_tmp"; then
        rm -f "$ship_tmp" 2>/dev/null || true
        return 0
    fi
    ship_log_payload "$1" "$ship_tmp"
    rm -f "$ship_tmp" 2>/dev/null || true
}

ship_addon_job_log() {
    ensure_tmp_dir
    ship_seq=$((ship_seq + 1))
    # Keep this source path distinct from ship_tmp, which the nested tail
    # helper reuses while creating its bounded payload.
    addon_ship_tmp="$tmp_dir/fastfarm-addon-log.$$.$ship_seq"
    "$k3s_bin" kubectl -n kube-system logs "job/$1" --tail=40 >"$addon_ship_tmp" 2>&1 || true
    if [ -s "$addon_ship_tmp" ]; then
        ship_log_file_tail k8s-addon "$addon_ship_tmp" 40
    fi
    rm -f "$addon_ship_tmp" 2>/dev/null || true
}

ship_seq=0
addon_degraded_logged=""

if [ "$dry_run" != "1" ]; then
    ship_log_line k8s-agent "assigned to cluster $cluster_id ($cluster_name) as $role"
fi

ensure_k3s_bin() {
    if command -v "$k3s_bin" >/dev/null 2>&1 || [ -x "$k3s_bin" ]; then
        return 0
    fi
    message="k8s-agent: ERROR: k3s binary $k3s_bin is not on PATH or executable"
    echo "$message" >&2
    mkdir -p "$log_dir" 2>/dev/null || true
    echo "$message" >>"$log_dir/k3s-$role.log" 2>/dev/null || true
    ship_log_line k8s-agent "$message"
    exit 1
}

if [ "$dry_run" != "1" ]; then
    write_k8s_state
    ensure_k3s_bin
    hostname "$node_name" 2>/dev/null || true
elif [ "$k8s_state_file_explicit" = "1" ]; then
    # Explicit dry-run handoffs are useful for testing the ready-agent contract.
    write_k8s_state
fi

# -------------------------------------------------------- role dispatch

upload_kubeconfig() {
    url="$base/api/v1/clusters/$cluster_id/kubeconfig?mac=$mac"
    attempt=0
    backoff=$poll_base
    while :; do
        attempt=$((attempt + 1))
        ensure_tmp_dir
        kc_tmp="$tmp_dir/fastfarm-kubeconfig.$$"
        rm -f "$kc_tmp" 2>/dev/null || true
        if [ -n "$ip_addr" ]; then
            sed "s|https://127.0.0.1:6443|https://$ip_addr:6443|g" "$kubeconfig_file" >"$kc_tmp" 2>/dev/null ||
                cp "$kubeconfig_file" "$kc_tmp" 2>/dev/null || true
        else
            cp "$kubeconfig_file" "$kc_tmp" 2>/dev/null || true
        fi
        if [ ! -s "$kc_tmp" ]; then
            rm -f "$kc_tmp" 2>/dev/null || true
            echo "k8s-agent: kubeconfig staging file $kc_tmp is empty (source: $kubeconfig_file); retrying in ${backoff}s" >&2
        elif command -v curl >/dev/null 2>&1; then
            if err=$(curl -fsS -m 30 -X POST \
                    -H "Content-Type: application/yaml" \
                    --data-binary "@$kc_tmp" \
                    "$url" 2>&1 >/dev/null); then
                rm -f "$kc_tmp"
                echo "k8s-agent: kubeconfig uploaded for cluster $cluster_id"
                return 0
            fi
            rm -f "$kc_tmp"
            echo "k8s-agent: kubeconfig upload attempt $attempt failed ($err); retrying in ${backoff}s" >&2
        else
            if wget -q -T 30 -O /dev/null \
                    --header "Content-Type: application/yaml" \
                    --post-data "$(cat "$kc_tmp")" \
                    "$url" 2>/dev/null; then
                rm -f "$kc_tmp"
                echo "k8s-agent: kubeconfig uploaded for cluster $cluster_id"
                return 0
            fi
            rm -f "$kc_tmp"
            echo "k8s-agent: kubeconfig upload attempt $attempt failed; retrying in ${backoff}s" >&2
        fi
        sleep "$backoff"
        backoff=$((backoff * 2))
        [ "$backoff" -le "$poll_max" ] || backoff=$poll_max
    done
}

# ------------------------------------------------- add-on reconciler (CP)

# addon_release maps a cluster add-on ID to its HelmChart release name (must
# stay in sync with the release constants in internal/k8saddons/render.go).
addon_release() {
    case "$1" in
        nvidia-gpu-operator) printf "fastfarm-nvidia-gpu-operator" ;;
        amd-gpu-operator) printf "fastfarm-amd-gpu-operator" ;;
        *) printf "" ;;
    esac
}

# sanitize_msg makes a kubectl message safe to embed in the JSON status body:
# strip CR/LF, neutralize quotes and backslashes, cap the length.
sanitize_msg() {
    printf "%s" "$1" | tr -d "\r\n" | sed "s/[\"\\\\]/ /g" | cut -c1-200
}

# hc_state echoes "<state> <message>" for a k3s HelmChart release.
# k3s helm-controller sets .status.jobName on the HelmChart CR (it does not
# populate .status.conditions on HelmChart itself); the actual install result
# lives on that kube-system Job:
#   ready      — the install Job has .status.succeeded >= 1
#   degraded   — the install Job Failed condition is True (or failed >= 1)
#   installing — the HelmChart CR exists, job still running or not created yet
# Returns 1 with no output when the HelmChart CR is absent — the release is
# not installed, so there is nothing to report for it.
hc_state() {
    release=$1
    if ! "$k3s_bin" kubectl -n kube-system get helmchart "$release" >/dev/null 2>&1; then
        return 1
    fi
    job=$("$k3s_bin" kubectl -n kube-system get helmchart "$release" -o jsonpath="{.status.jobName}" 2>/dev/null)
    if [ -z "$job" ]; then
        printf "installing waiting for helm-controller job"
        return 0
    fi
    succeeded=$("$k3s_bin" kubectl -n kube-system get job "$job" -o jsonpath="{.status.succeeded}" 2>/dev/null)
    case "$succeeded" in
        [1-9]*)
            printf "ready helm job %s succeeded" "$(sanitize_msg "$job")"
            return 0
            ;;
    esac
    failed_cond=$("$k3s_bin" kubectl -n kube-system get job "$job" -o jsonpath="{.status.conditions[?(@.type==\"Failed\")].status}" 2>/dev/null)
    failed_cnt=$("$k3s_bin" kubectl -n kube-system get job "$job" -o jsonpath="{.status.failed}" 2>/dev/null)
    if [ "$failed_cond" = "True" ] || [ "${failed_cnt:-0}" -gt 0 ] 2>/dev/null; then
        msg=$("$k3s_bin" kubectl -n kube-system get job "$job" -o jsonpath="{.status.conditions[?(@.type==\"Failed\")].message}" 2>/dev/null)
        [ -n "$msg" ] || msg="helm job $job failed"
        printf "degraded %s" "$(sanitize_msg "$msg")"
        return 0
    fi
    printf "installing helm job %s running" "$(sanitize_msg "$job")"
}

# gpu_totals echoes "<nvidia> <amd>": the allocatable GPU counts summed across
# Ready nodes. The jsonpath escapes the dots inside the resource keys; fields
# are pipe-delimited so a node without one resource key stays an empty field
# instead of shifting the columns.
gpu_totals() {
    "$k3s_bin" kubectl get nodes -o jsonpath="{range .items[*]}{.status.allocatable.nvidia\\.com/gpu}|{.status.allocatable.amd\\.com/gpu}|{.status.conditions[?(@.type==\"Ready\")].status}{\"\\n\"}{end}" 2>/dev/null |
        awk -F"|" "{ if (\$3 == \"True\") { nv += \$1; amd += \$2 } } END { printf \"%d %d\", nv+0, amd+0 }"
}

# report_addon_status posts the JSON body to the status endpoint. Best
# effort: a failure logs and retries on the next tick.
report_addon_status() {
    if curl -s -m 30 -X POST -H "Content-Type: application/json" \
            --data "$1" "$addons_status_url" >/dev/null 2>&1; then
        return 0
    fi
    echo "k8s-agent: add-on status POST failed; retrying next tick" >&2
    return 1
}

# probe_and_report inspects the cluster via kubectl and posts the observed
# add-on states (nv_total/amd_total hold this tick GPU sums). Releases whose
# HelmChart CR is absent are skipped — not installed yet; with nothing
# installed there is no POST at all.
probe_and_report() {
    body="{\"addons\":["
    found=0
    for addon in nvidia-gpu-operator amd-gpu-operator; do
        release=$(addon_release "$addon")
        [ -n "$release" ] || continue
        if ! pair=$(hc_state "$release"); then
            continue
        fi
        state=${pair%% *}
        msg=${pair#* }
        if [ "$state" = "degraded" ]; then
            degraded_job=$("$k3s_bin" kubectl -n kube-system get helmchart "$release" -o jsonpath="{.status.jobName}" 2>/dev/null)
            if [ -n "$degraded_job" ]; then
                degraded_key="$release|$degraded_job"
                case " $addon_degraded_logged " in
                    *" $degraded_key "*) ;;
                    *)
                        ship_addon_job_log "$degraded_job"
                        addon_degraded_logged="${addon_degraded_logged}${addon_degraded_logged:+ }$degraded_key"
                        ;;
                esac
            fi
        fi
        case "$addon" in
            nvidia-gpu-operator) cap=$nv_total ;;
            amd-gpu-operator) cap=$amd_total ;;
        esac
        [ -n "$cap" ] || cap=0
        [ "$found" = "1" ] && body="$body,"
        body="$body{\"addon_id\":\"$addon\",\"status\":\"$state\",\"gpu_capacity\":$cap,\"status_message\":\"$msg\"}"
        found=1
    done
    body="$body]}"
    [ "$found" = "1" ] || return 0
    report_addon_status "$body"
}

# reconcile_addons is the CP add-on loop (GPU operators Slice B, D1): every
# FF_K8S_ADDON_SYNC_SEC seconds fetch the rendered bundle with If-None-Match,
# apply or remove fastfarm-addons.yaml in the k3s server manifest dir, and
# report the observed HelmChart states + allocatable GPU counts. A 200 writes
# the bundle atomically (tmp + mv inside the manifest dir), a 204 removes it
# so the k3s helm-controller uninstalls the releases, and a 304 or a
# transport error keeps the current file and retries next tick.
# FF_K8S_ADDON_RUNS bounds the loop in tests (0 = forever).
reconcile_addons() {
    if ! command -v curl >/dev/null 2>&1; then
        echo "k8s-agent: WARNING: curl not found — add-on reconciliation disabled (heartbeat and k3s keep running)" >&2
        return 0
    fi
    manifests_url="$base/api/v1/clusters/$cluster_id/addons/manifests?mac=$mac"
    addons_status_url="$base/api/v1/clusters/$cluster_id/addons/status?mac=$mac"
    addon_file="$manifest_dir/fastfarm-addons.yaml"
    etag=""
    nv_total=0
    amd_total=0
    tick=0
    echo "k8s-agent: add-on reconciler running (manifest: $addon_file, sync every ${addon_sync_sec}s)"
    ship_log_line k8s-agent "add-on reconciler running for cluster $cluster_id"
    while :; do
        ensure_tmp_dir
        hdr="$tmp_dir/fastfarm-addons-headers.$$"
        body="$tmp_dir/fastfarm-addons-body.$$"
        set -- -s -m 30 -o "$body" -D "$hdr" -w "%{http_code}"
        [ -n "$etag" ] && set -- "$@" -H "If-None-Match: $etag"
        set -- "$@" "$manifests_url"
        code=$(curl "$@" 2>/dev/null)
        rc=$?
        case "$code" in
            200)
                etag=$(sed -n "s/^[Ee][Tt][Aa][Gg]:[[:space:]]*//p" "$hdr" | tr -d "\r" | head -n 1)
                rm -f "$hdr"
                if [ -z "$etag" ]; then
                    # No ETag header (a proxy stripped it?): the server digest
                    # is the sha256 of the body, so compute it locally.
                    etag=$(sha256sum "$body" 2>/dev/null | cut -d" " -f1)
                    echo "k8s-agent: WARNING: manifests response carried no ETag; using the local sha256 fallback" >&2
                fi
                if mkdir -p "$manifest_dir" &&
                    cp "$body" "$manifest_dir/.fastfarm-addons.yaml.tmp.$$" &&
                    mv -f "$manifest_dir/.fastfarm-addons.yaml.tmp.$$" "$addon_file"; then
                    echo "k8s-agent: add-on manifests applied ($etag)"
                else
                    echo "k8s-agent: ERROR: could not write $addon_file; retrying next tick" >&2
                fi
                rm -f "$body"
                totals=$(gpu_totals)
                nv_total=${totals%% *}
                amd_total=${totals##* }
                probe_and_report
                ;;
            304)
                rm -f "$hdr" "$body"
                totals=$(gpu_totals)
                nv_total=${totals%% *}
                amd_total=${totals##* }
                probe_and_report
                ;;
            204)
                rm -f "$hdr" "$body"
                etag=""
                if [ -f "$addon_file" ]; then
                    rm -f "$addon_file"
                    echo "k8s-agent: no add-ons enabled — removed $addon_file (k3s helm-controller uninstalls the releases)"
                fi
                ;;
            *)
                rm -f "$hdr" "$body"
                echo "k8s-agent: manifest fetch failed (curl rc=$rc, HTTP $code); keeping the current file and retrying next tick" >&2
                ;;
        esac
        if [ "$addon_runs" -gt 0 ]; then
            tick=$((tick + 1))
            [ "$tick" -ge "$addon_runs" ] && break
        fi
        sleep "$addon_sync_sec"
    done
}

case "$role" in
control-plane)
    if [ "$dry_run" = "1" ]; then
        echo "k8s-agent: dry-run: would launch k3s server and upload the kubeconfig"
        exit 0
    fi
    echo "k8s-agent: launching k3s server as $node_name (log: $log_dir/k3s-server.log)"
    ship_log_line k8s-agent "launching k3s server as $node_name"
    mkdir -p "$log_dir"
    set -- server --token "$token" --node-name "$node_name" --write-kubeconfig-mode 644
    if [ -n "$default_runtime" ]; then
        set -- "$@" --default-runtime "$default_runtime"
    fi
    if [ -n "$ip_addr" ]; then
        set -- "$@" --tls-san "$ip_addr" --node-ip "$ip_addr"
    fi
    if [ -r "$node_labels_file" ]; then
        while IFS= read -r lbl || [ -n "$lbl" ]; do
            case "$lbl" in
                "" | \#* | *[!A-Za-z0-9._/=-]*) continue ;;
                *=*)
                    lbl_k=${lbl%%=*}
                    lbl_v=${lbl#*=}
                    [ -n "$lbl_k" ] && [ -n "$lbl_v" ] && set -- "$@" --node-label "$lbl"
                    ;;
            esac
        done <"$node_labels_file"
    fi
    "$k3s_bin" "$@" >>"$log_dir/k3s-server.log" 2>&1 &
    k3s_pid=$!
    waited=0
    progress_shipped=0
    while [ ! -s "$kubeconfig_file" ]; do
        if ! kill -0 "$k3s_pid" 2>/dev/null; then
            echo "k8s-agent: ERROR: k3s server exited before creating $kubeconfig_file (log: $log_dir/k3s-server.log)" >&2
            ship_log_file_tail k3s-server "$log_dir/k3s-server.log" 80
            exit 1
        fi
        if [ "$waited" -ge 300 ]; then
            echo "k8s-agent: ERROR: $kubeconfig_file did not appear within 300s — is k3s server running? (log: $log_dir/k3s-server.log)" >&2
            ship_log_file_tail k3s-server "$log_dir/k3s-server.log" 80
            exit 1
        fi
        if [ "$waited" -ge 60 ] && [ "$progress_shipped" -eq 0 ]; then
            ship_log_file_tail k3s-server "$log_dir/k3s-server.log" 80
            progress_shipped=1
            echo "k8s-agent: kubeconfig still pending after ${waited}s; shipped a k3s-server log tail" >&2
        fi
        waited=$((waited + 2))
        sleep 2
    done
    upload_kubeconfig
    ship_log_line k8s-agent "kubeconfig uploaded for cluster $cluster_id"
    reconcile_addons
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
    if [ -n "$default_runtime" ]; then
        set -- "$@" --default-runtime "$default_runtime"
    fi
    if [ -n "$ip_addr" ]; then
        set -- "$@" --node-ip "$ip_addr"
    fi
    if [ -r "$node_labels_file" ]; then
        while IFS= read -r lbl || [ -n "$lbl" ]; do
            case "$lbl" in
                "" | \#* | *[!A-Za-z0-9._/=-]*) continue ;;
                *=*)
                    lbl_k=${lbl%%=*}
                    lbl_v=${lbl#*=}
                    [ -n "$lbl_k" ] && [ -n "$lbl_v" ] && set -- "$@" --node-label "$lbl"
                    ;;
            esac
        done <"$node_labels_file"
    fi
    "$k3s_bin" "$@" >>"$log_dir/k3s-agent.log" 2>&1 &
    k3s_pid=$!
    ship_log_line k8s-agent "launching k3s agent as $node_name"
    if [ "$join_wait" -gt 0 ]; then
        waited=0
        progress_shipped=0
        join_started=$(monotonic_sec)
        case "$join_started" in
            "" | *[!0-9]*) join_started="" ;;
        esac
        while :; do
            # Count actual elapsed monotonic seconds rather than loop
            # iterations or wall-clock time: a slow health request must not
            # multiply join_wait, and a background clock step must not trip it.
            join_now=$(monotonic_sec)
            case "$join_now" in
                "" | *[!0-9]*) join_now="" ;;
            esac
            if [ -n "$join_started" ] && [ -n "$join_now" ] && [ "$join_now" -ge "$join_started" ]; then
                waited=$((join_now - join_started))
            else
                waited=$((waited + 1))
            fi
            if ! kill -0 "$k3s_pid" 2>/dev/null; then
                echo "k8s-agent: ERROR: k3s agent exited before joining (log: $log_dir/k3s-agent.log)" >&2
                ship_log_file_tail k3s-agent "$log_dir/k3s-agent.log" 80
                exit 1
            fi
            if [ "$waited" -ge "$join_wait" ]; then
                echo "k8s-agent: WARNING: k3s agent did not join within ${join_wait}s; leaving k3s agent running" >&2
                ship_log_file_tail k3s-agent "$log_dir/k3s-agent.log" 80
                exit 0
            fi
            if wget -q -T 2 -O /dev/null "$health_url" >/dev/null 2>&1; then
                ship_log_line k8s-agent "k3s agent joined"
                break
            fi
            if [ "$waited" -ge 60 ] && [ "$progress_shipped" -eq 0 ]; then
                ship_log_file_tail k3s-agent "$log_dir/k3s-agent.log" 80
                progress_shipped=1
                echo "k8s-agent: k3s agent has not joined after ${waited}s; shipped a k3s-agent log tail" >&2
            fi
            sleep 1
        done
    fi
    if [ "$node_log_stream" = "1" ]; then
        echo "k8s-agent: streaming k3s-agent.log to FastFarm"
        tail -n 80 -f "$log_dir/k3s-agent.log" 2>/dev/null |
            while IFS= read -r stream_line; do
                ship_log_line k3s-agent "$stream_line"
                # The ingest API refills one request per second after its
                # burst. Pace the optional tailer so verbose k3s output does
                # not turn into silently ignored 429 responses.
                sleep 1
            done
    fi
    exit 0
    ;;
*)
    echo "k8s-agent: ERROR: unknown cluster role $role" >&2
    exit 1
    ;;
esac
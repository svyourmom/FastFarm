#!/usr/bin/env bash
# test/qemu/run-pxe-e2e.sh — Real QEMU PXE netboot E2E harness (Track B,
# docs/PLANS/ci-heavy-e2e.md).
#
# Runs the ACTUAL built FastFarm container (`FF_IMAGE`, default fastfarm:e2e)
# in 2-NIC Head-Node Mode inside an isolated Linux network namespace, boots a
# diskless QEMU VM over PXE, waits for Discovery OS -> checkin -> default-<arch>
# -> Online, and verifies SSH login + architecture match.
#
# Usage:
#   sudo bash test/qemu/run-pxe-e2e.sh <x86_64-uefi|x86_64-bios|arm64-uefi>
#
# Optional env vars:
#   FF_IMAGE      Container image to test (default: fastfarm:e2e)
#   ART_DIR       Directory for diagnostics artifacts (default: ./artifacts-<mode>)
#   BOOT_TIMEOUT  Max seconds to wait for node Online (default: 240 KVM / 420 TCG)
#   TEST_MAC      VM MAC address (default: 52:54:00:ff:00:01)

set -euo pipefail

MODE="${1:-}"
case "$MODE" in
    x86_64-uefi)
        EXPECT_ARCH="x86_64"
        EXPECT_UNAME="x86_64"
        EXPECT_TAG="#x86_64"
        ;;
    x86_64-bios)
        EXPECT_ARCH="x86_64"
        EXPECT_UNAME="x86_64"
        EXPECT_TAG="#x86_64"
        ;;
    arm64-uefi)
        EXPECT_ARCH="arm64"
        EXPECT_UNAME="aarch64"
        EXPECT_TAG="#arm64"
        ;;
    *)
        echo "usage: $0 <x86_64-uefi|x86_64-bios|arm64-uefi>" >&2
        exit 2
        ;;
esac

if [ "$(id -u)" -ne 0 ]; then
    echo "ERROR: run-pxe-e2e.sh must be run as root (for netns/tap/bridge setup)" >&2
    exit 1
fi

for cmd in docker ip curl jq ssh ssh-keygen; do
    if ! command -v "$cmd" >/dev/null 2>&1; then
        echo "ERROR: required command '$cmd' not found in PATH" >&2
        exit 1
    fi
done

FF_IMAGE="${FF_IMAGE:-fastfarm:e2e}"
ART_DIR="${ART_DIR:-$(pwd)/artifacts-${MODE}}"
TEST_MAC="${TEST_MAC:-52:54:00:ff:00:01}"
FF_NET="ff-net-${MODE}"
FF_SRV="ff-srv-${MODE}"
NETNS="ffns-${MODE}"
HOST_VETH="ffwanh"
TMPDIR_WORK="$(mktemp -d "/tmp/fastfarm-qemu-${MODE}.XXXXXX")"
QEMU_PID=""

mkdir -p "$ART_DIR" /var/run/netns

log() {
    printf '[qemu-e2e %s %s] %s\n' "$MODE" "$(date -u +%H:%M:%S)" "$*"
}

ns_exec() {
    ip netns exec "$NETNS" "$@"
}

dump_diagnostics() {
    log "capturing diagnostics into $ART_DIR"
    docker logs "$FF_SRV" >"$ART_DIR/fastfarm-docker.log" 2>&1 || true
    if [ -e "/var/run/netns/$NETNS" ]; then
        ns_exec curl -sS --max-time 5 http://10.77.0.1:8080/api/v1/pxe/health \
            >"$ART_DIR/api-pxe-health.json" 2>&1 || true
        ns_exec curl -sS --max-time 5 http://10.77.0.1:8080/api/v1/nodes \
            >"$ART_DIR/api-nodes.json" 2>&1 || true
        ns_exec curl -sS --max-time 5 http://10.77.0.1:8080/api/v1/images \
            >"$ART_DIR/api-images.json" 2>&1 || true
        ns_exec curl -sS --max-time 5 http://10.77.0.1:8080/api/v1/logs \
            >"$ART_DIR/api-logs.json" 2>&1 || true
        {
            echo "=== ip addr ==="
            ns_exec ip addr
            echo "=== ip route ==="
            ns_exec ip route
            echo "=== iptables-save ==="
            ns_exec iptables-save 2>&1 || true
        } >"$ART_DIR/net-state.txt" 2>&1 || true
    fi
}

cleanup() {
    local rc=$?
    set +e
    dump_diagnostics
    if [ -n "$QEMU_PID" ] && kill -0 "$QEMU_PID" 2>/dev/null; then
        kill "$QEMU_PID" 2>/dev/null || true
        wait "$QEMU_PID" 2>/dev/null || true
    fi
    docker rm -f "$FF_SRV" "$FF_NET" >/dev/null 2>&1 || true
    rm -f "/var/run/netns/$NETNS"
    ip link del "$HOST_VETH" >/dev/null 2>&1 || true
    rm -rf "$TMPDIR_WORK"
    if [ "$rc" -ne 0 ]; then
        log "FAILED (exit $rc) — tail of serial.log:"
        tail -n 60 "$ART_DIR/serial.log" 2>/dev/null || true
        log "tail of fastfarm-docker.log:"
        tail -n 60 "$ART_DIR/fastfarm-docker.log" 2>/dev/null || true
    fi
    exit "$rc"
}
trap cleanup EXIT

# ---------------------------------------------------------------------------
# 1. Pre-cleanup + ephemeral SSH key
# ---------------------------------------------------------------------------
docker rm -f "$FF_SRV" "$FF_NET" >/dev/null 2>&1 || true
rm -f "/var/run/netns/$NETNS"
ip link del "$HOST_VETH" >/dev/null 2>&1 || true

ssh-keygen -t ed25519 -N "" -C "fastfarm-e2e@ci" -f "$TMPDIR_WORK/id_ed25519" >/dev/null
SSH_PUBKEY="$(cat "$TMPDIR_WORK/id_ed25519.pub")"

# ---------------------------------------------------------------------------
# 2. Create isolated 2-NIC Head-Node network namespace via pause container
# ---------------------------------------------------------------------------
log "creating isolated netns holder container ($FF_NET) from $FF_IMAGE"
docker run -d --name "$FF_NET" \
    --network=none \
    --entrypoint sh \
    "$FF_IMAGE" -c 'while true; do sleep 3600; done' >/dev/null

NET_PID="$(docker inspect -f '{{.State.Pid}}' "$FF_NET")"
if [ -z "$NET_PID" ] || [ "$NET_PID" = "0" ]; then
    echo "ERROR: failed to inspect netns holder PID" >&2
    exit 1
fi
ln -sf "/proc/$NET_PID/ns/net" "/var/run/netns/$NETNS"

log "plumbing wan0 (10.99.0.2/24 default route) + unconfigured br-ff + tap-vm"
ns_exec ip link set lo up

# Upstream/management NIC pair: host ffwanh (10.99.0.1/24) <-> netns wan0 (10.99.0.2/24)
ip link add "$HOST_VETH" type veth peer name wan0
ip link set wan0 netns "$NETNS"
ip addr replace 10.99.0.1/24 dev "$HOST_VETH"
ip link set "$HOST_VETH" up
ns_exec ip addr replace 10.99.0.2/24 dev wan0
ns_exec ip link set wan0 up
ns_exec ip route replace default via 10.99.0.1 dev wan0

# Isolated cluster bridge (stp_state 0 avoids 15-30s STP forwarding delay on PXE boot)
ns_exec ip link add br-ff type bridge stp_state 0
ns_exec ip link set br-ff up

# Dummy UP carrier link enslaved to br-ff so the bridge has LOWER_UP before QEMU
# opens tap-vm (some kernels treat carrier-down bridges specially on broadcast).
ns_exec ip link add veth-c0 type veth peer name veth-c1
ns_exec ip link set veth-c0 master br-ff
ns_exec ip link set veth-c0 up
ns_exec ip link set veth-c1 up

# TAP device for the diskless QEMU VM.
ns_exec ip tuntap add dev tap-vm mode tap
ns_exec ip link set tap-vm master br-ff
ns_exec ip link set tap-vm up

# ---------------------------------------------------------------------------
# 3. Start the real FastFarm container in Head-Node Mode
# ---------------------------------------------------------------------------
log "starting FastFarm container ($FF_SRV) in Head-Node Mode on br-ff (10.77.0.1/24)"
docker run -d --name "$FF_SRV" \
    --privileged \
    --network="container:$FF_NET" \
    -e FF_DHCP_ENABLED=true \
    -e FF_DHCP_INTERFACE=br-ff \
    -e FF_DHCP_CIDR=10.77.0.1/24 \
    -e FF_HTTP_PORT=8080 \
    -e FF_SSH_PUBKEY="$SSH_PUBKEY" \
    "$FF_IMAGE" >/dev/null

log "waiting for FastFarm health (TFTP listening, DHCP active, $EXPECT_ARCH discovery+default ready)"
READY=0
for _ in $(seq 1 90); do
    if ! docker inspect -f '{{.State.Running}}' "$FF_SRV" 2>/dev/null | grep -q '^true$'; then
        echo "ERROR: FastFarm container exited prematurely" >&2
        exit 1
    fi
    HEALTH="$(ns_exec curl -sf --max-time 2 http://10.77.0.1:8080/api/v1/pxe/health 2>/dev/null || true)"
    if [ -n "$HEALTH" ]; then
        TFTP_STATE="$(printf '%s' "$HEALTH" | jq -r '.tftp.state // ""')"
        DHCP_STATE="$(printf '%s' "$HEALTH" | jq -r '.dhcp.status // ""')"
        DISC_STATE="$(printf '%s' "$HEALTH" | jq -r ".discovery_os_by_arch[\"$EXPECT_ARCH\"] // \"\"")"
        DEF_STATE="$(printf '%s' "$HEALTH" | jq -r ".default_image_by_arch[\"$EXPECT_ARCH\"] // \"\"")"
        if [ "$TFTP_STATE" = "listening" ] && [ "$DHCP_STATE" = "active" ] && \
           [ "$DISC_STATE" = "ready" ] && [ "$DEF_STATE" = "ready" ]; then
            READY=1
            break
        fi
    fi
    sleep 1
done

if [ "$READY" -ne 1 ]; then
    echo "ERROR: FastFarm did not reach ready state within 90s" >&2
    exit 1
fi
log "FastFarm ready! (tftp=listening dhcp=active discovery/$EXPECT_ARCH=ready default/$EXPECT_ARCH=ready)"

# ---------------------------------------------------------------------------
# 4. Build QEMU command line (KVM auto-detect with TCG fallback)
# ---------------------------------------------------------------------------
USE_KVM=0
if [ -r /dev/kvm ] && [ -w /dev/kvm ]; then
    USE_KVM=1
fi

if [ "$USE_KVM" -eq 1 ]; then
    BOOT_TIMEOUT="${BOOT_TIMEOUT:-240}"
    log "KVM acceleration enabled (/dev/kvm); timeout=${BOOT_TIMEOUT}s"
else
    BOOT_TIMEOUT="${BOOT_TIMEOUT:-420}"
    log "KVM unavailable; using TCG software emulation; timeout=${BOOT_TIMEOUT}s"
fi

find_first() {
    for p in "$@"; do
        if [ -f "$p" ]; then
            printf '%s\n' "$p"
            return 0
        fi
    done
    return 1
}

QEMU_CMD=()
case "$MODE" in
    x86_64-uefi)
        OVMF_CODE="$(find_first \
            /usr/share/OVMF/OVMF_CODE_4M.fd \
            /usr/share/OVMF/OVMF_CODE.fd \
            /usr/share/ovmf/OVMF.fd)" || {
            echo "ERROR: OVMF firmware not found (install package 'ovmf')" >&2
            exit 1
        }
        OVMF_VARS_SRC="$(find_first \
            /usr/share/OVMF/OVMF_VARS_4M.fd \
            /usr/share/OVMF/OVMF_VARS.fd || true)"
        QEMU_CMD=(qemu-system-x86_64 -machine q35 -m 1536 -smp 2)
        if [ "$USE_KVM" -eq 1 ]; then
            QEMU_CMD+=(-enable-kvm -cpu host)
        else
            QEMU_CMD+=(-accel tcg -cpu max)
        fi
        if [ -n "$OVMF_VARS_SRC" ]; then
            cp "$OVMF_VARS_SRC" "$TMPDIR_WORK/OVMF_VARS.fd"
            QEMU_CMD+=(
                -drive "if=pflash,format=raw,readonly=on,file=$OVMF_CODE"
                -drive "if=pflash,format=raw,file=$TMPDIR_WORK/OVMF_VARS.fd"
            )
        else
            QEMU_CMD+=(-bios "$OVMF_CODE")
        fi
        QEMU_CMD+=(
            -netdev "tap,id=net0,ifname=tap-vm,script=no,downscript=no"
            -device "virtio-net-pci,netdev=net0,mac=$TEST_MAC,bootindex=1"
            -display none
            -monitor none
            -serial "file:$ART_DIR/serial.log"
        )
        ;;

    x86_64-bios)
        QEMU_CMD=(qemu-system-x86_64 -machine pc -m 1536 -smp 2 -boot "order=n,menu=off")
        if [ "$USE_KVM" -eq 1 ]; then
            QEMU_CMD+=(-enable-kvm -cpu host)
        else
            QEMU_CMD+=(-accel tcg -cpu max)
        fi
        QEMU_CMD+=(
            -netdev "tap,id=net0,ifname=tap-vm,script=no,downscript=no"
            -device "virtio-net-pci,netdev=net0,mac=$TEST_MAC,bootindex=1"
            -display none
            -monitor none
            -serial "file:$ART_DIR/serial.log"
        )
        ;;

    arm64-uefi)
        AAVMF_CODE="$(find_first \
            /usr/share/AAVMF/AAVMF_CODE.fd \
            /usr/share/qemu-efi-aarch64/QEMU_EFI.fd)" || {
            echo "ERROR: AAVMF / QEMU_EFI.fd not found (install package 'qemu-efi-aarch64')" >&2
            exit 1
        }
        if [ "$USE_KVM" -eq 1 ]; then
            QEMU_CMD=(qemu-system-aarch64 -machine "virt,gic-version=host" -enable-kvm -cpu host -m 1536 -smp 2)
        else
            QEMU_CMD=(qemu-system-aarch64 -machine virt -accel tcg -cpu cortex-a57 -m 1536 -smp 2)
        fi
        QEMU_CMD+=(
            -bios "$AAVMF_CODE"
            -netdev "tap,id=net0,ifname=tap-vm,script=no,downscript=no"
            -device "virtio-net-pci,netdev=net0,mac=$TEST_MAC,bootindex=1"
            -display none
            -monitor none
            -serial "file:$ART_DIR/serial.log"
        )
        ;;
esac

# ---------------------------------------------------------------------------
# 5. Boot QEMU inside ff-net and wait for Discovery -> default -> Online
# ---------------------------------------------------------------------------
: >"$ART_DIR/serial.log"
log "launching QEMU: ${QEMU_CMD[*]}"
ip netns exec "$NETNS" "${QEMU_CMD[@]}" >"$ART_DIR/qemu-stdout.log" 2>&1 &
QEMU_PID=$!

DEADLINE=$(( $(date +%s) + BOOT_TIMEOUT ))
LAST_STATUS=""
NODE_IP=""
NODE_JSON=""

while [ "$(date +%s)" -lt "$DEADLINE" ]; do
    if ! kill -0 "$QEMU_PID" 2>/dev/null; then
        echo "ERROR: QEMU process exited unexpectedly (check qemu-stdout.log / serial.log)" >&2
        cat "$ART_DIR/qemu-stdout.log" >&2 || true
        exit 1
    fi

    NODES_RAW="$(ns_exec curl -sf --max-time 3 http://10.77.0.1:8080/api/v1/nodes 2>/dev/null || true)"
    if [ -n "$NODES_RAW" ]; then
        NODE_JSON="$(printf '%s' "$NODES_RAW" | jq -c --arg mac "$TEST_MAC" \
            '.nodes[]? | select((.mac | ascii_downcase) == ($mac | ascii_downcase))' | head -n 1)"
        if [ -n "$NODE_JSON" ]; then
            CUR_STATUS="$(printf '%s' "$NODE_JSON" | jq -r '.status // ""')"
            CUR_IP="$(printf '%s' "$NODE_JSON" | jq -r '.ip_address // ""')"
            CUR_IMG="$(printf '%s' "$NODE_JSON" | jq -r '.last_booted_image_name // ""')"
            if [ "$CUR_STATUS" != "$LAST_STATUS" ]; then
                log "node $TEST_MAC status=$CUR_STATUS ip=${CUR_IP:-<none>} image=${CUR_IMG:-<none>}"
                LAST_STATUS="$CUR_STATUS"
            fi
            if [ "$CUR_STATUS" = "online" ] && [ -n "$CUR_IP" ]; then
                NODE_IP="$CUR_IP"
                break
            fi
        fi
    fi
    sleep 2
done

if [ -z "$NODE_IP" ]; then
    echo "ERROR: node $TEST_MAC did not reach Online within ${BOOT_TIMEOUT}s (last status: ${LAST_STATUS:-never seen})" >&2
    exit 1
fi

# ---------------------------------------------------------------------------
# 6. Verify hardware tags, PXE/DHCP telemetry, and SSH access into the VM
# ---------------------------------------------------------------------------
NODE_ARCH="$(printf '%s' "$NODE_JSON" | jq -r '.arch // ""')"
if [ "$NODE_ARCH" != "$EXPECT_ARCH" ]; then
    echo "ERROR: expected node arch '$EXPECT_ARCH', got '$NODE_ARCH'" >&2
    exit 1
fi
if ! printf '%s' "$NODE_JSON" | jq -e --arg tag "$EXPECT_TAG" '.tags | index($tag) != null' >/dev/null; then
    echo "ERROR: expected derived tag '$EXPECT_TAG' on node, got: $(printf '%s' "$NODE_JSON" | jq -c '.tags')" >&2
    exit 1
fi

log "verifying SSH access to root@$NODE_IP using injected FF_SSH_PUBKEY"
SSH_UNAME=""
for _ in $(seq 1 15); do
    SSH_UNAME="$(ns_exec ssh \
        -i "$TMPDIR_WORK/id_ed25519" \
        -o StrictHostKeyChecking=no \
        -o UserKnownHostsFile=/dev/null \
        -o BatchMode=yes \
        -o ConnectTimeout=5 \
        "root@$NODE_IP" uname -m 2>/dev/null | tr -d '\r\n' || true)"
    if [ -n "$SSH_UNAME" ]; then
        break
    fi
    sleep 2
done

if [ "$SSH_UNAME" != "$EXPECT_UNAME" ]; then
    echo "ERROR: SSH uname -m mismatch: got '$SSH_UNAME', want '$EXPECT_UNAME'" >&2
    exit 1
fi

SSH_TMP_CHECK="$(ns_exec ssh \
    -i "$TMPDIR_WORK/id_ed25519" \
    -o StrictHostKeyChecking=no \
    -o UserKnownHostsFile=/dev/null \
    -o BatchMode=yes \
    -o ConnectTimeout=5 \
    "root@$NODE_IP" 'test -d /tmp && test -w /tmp && touch /tmp/.ff-e2e && rm -f /tmp/.ff-e2e && stat -c %a /tmp' 2>/dev/null | tr -d '\r\n' || true)"
if [ "$SSH_TMP_CHECK" != "1777" ]; then
    echo "ERROR: /tmp check inside booted VM failed: got mode '$SSH_TMP_CHECK', want '1777'" >&2
    exit 1
fi

HEALTH_FINAL="$(ns_exec curl -sf http://10.77.0.1:8080/api/v1/pxe/health)"
TFTP_REQS="$(printf '%s' "$HEALTH_FINAL" | jq -r '.counters.tftp_requests // 0')"
IPXE_REQS="$(printf '%s' "$HEALTH_FINAL" | jq -r '.counters.ipxe_scripts_served // 0')"
DHCP_LEASES="$(printf '%s' "$HEALTH_FINAL" | jq -r '.dhcp.lease_count // 0')"

log "final telemetry: tftp_requests=$TFTP_REQS ipxe_served=$IPXE_REQS dhcp_leases=$DHCP_LEASES"
if [ "$TFTP_REQS" -lt 1 ] || [ "$IPXE_REQS" -lt 2 ] || [ "$DHCP_LEASES" -lt 1 ]; then
    echo "ERROR: unexpected low telemetry counters (tftp=$TFTP_REQS ipxe=$IPXE_REQS leases=$DHCP_LEASES)" >&2
    exit 1
fi

log "PASS: $MODE booted Discovery -> default-$EXPECT_ARCH -> Online (ip=$NODE_IP, ssh uname -m=$SSH_UNAME)"

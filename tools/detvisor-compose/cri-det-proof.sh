#!/usr/bin/env bash
# cri-det-proof.sh — CRI/containerd proof for DetVisor multi-container pod gaps
#
# Proves or refutes the hypothesis that containerd+CRI wiring resolves three
# docker-driver gaps for deterministic-runsc pods:
#   GAP1: per-container stdio/logs (docker logs empty for joined containers)
#   GAP2: joined↔joined 127.0.0.1 TCP (only joined→root worked under docker)
#   GAP3: crictl exec into joined containers (docker exec → exit 127)
#
# Usage:
#   sudo bash cri-det-proof.sh <subcommand> [--yes]
#
# Subcommands:
#   setup     Install crictl + CNI plugins, write containerd config, restart containerd.
#             Requires --yes flag OR interactive confirm for the containerd restart.
#   proof     Run the 2-container pod proof test and print PASS/FAIL per gap.
#   all       setup then proof
#   teardown  Remove test pod; restore containerd config; restart containerd.
#   status    Dump crictl version, info, pods, images.
#
# Deterministic-runtime invariants honoured in this script:
#   - sleep evaporates under det: all blocking waits use socket accept (nc -l).
#   - --network=none gives a loopback-only netstack; 127.0.0.1 TCP works intra-sandbox.
#   - Deadlock detector: listener container keeps the sentry alive via blocking accept.
#   - Fast exit may not flush files; we judge by exit codes and log content.

set -euo pipefail

# ── colours / pretty print ────────────────────────────────────────────────────
RED='\033[0;31m'; GREEN='\033[0;32m'; YELLOW='\033[1;33m'; CYAN='\033[0;36m'; NC='\033[0m'
banner()  { echo -e "\n${CYAN}══════════════════════════════════════════════════════${NC}"; echo -e "${CYAN}  $*${NC}"; echo -e "${CYAN}══════════════════════════════════════════════════════${NC}"; }
pass()    { echo -e "  ${GREEN}PASS${NC}: $*"; }
fail()    { echo -e "  ${RED}FAIL${NC}: $*"; }
warn()    { echo -e "  ${YELLOW}WARN${NC}: $*"; }
info()    { echo -e "  $*"; }

# ── trap for failure context ──────────────────────────────────────────────────
trap 'echo -e "\n${RED}SCRIPT FAILED at line ${LINENO} (command: ${BASH_COMMAND})${NC}" >&2' ERR

# ── constants ─────────────────────────────────────────────────────────────────
RUNSC_BIN="/home/owner/Work/gvisor/bazel-bin/runsc/runsc_/runsc"
DET_WRAPPER="/tmp/det-runsc.sh"
CONTAINERD_SOCK="/run/containerd/containerd.sock"
CONFIG_FILE="/etc/containerd/config.toml"
CONFIG_BAK="/etc/containerd/config.toml.bak"
RUNSC_SHIM_TOML="/etc/containerd/runsc-det.toml"
CRICTL_BIN="/usr/local/bin/crictl"
CRICTL_YAML="/etc/crictl.yaml"
CNI_BIN_DIR="/opt/cni/bin"
CNI_CONF_DIR="/etc/cni/net.d"
CNI_VERSION="v1.5.1"   # containernetworking/plugins
CRICTL_VERSION="v1.31.1"
RUNTIME_HANDLER="runsc-det"
# grouping=true consolidates all pod containers into ONE shim process. It is the
# suspect for the StartContainer hang (grouped-shim routing under containerd 2.x).
# grouping=false gives one shim per container; pod members STILL share one runsc
# sentry (the sentry control socket is keyed by sandbox-id, and CreateSubcontainer
# joins via that). Override with GROUPING=true env var.
GROUPING="${GROUPING:-false}"
SANDBOX_IMAGE="registry.k8s.io/pause:3.10.2"
PROOF_TMP=""            # set in proof()

# ── root check ────────────────────────────────────────────────────────────────
require_root() {
    if [ "${EUID}" != "0" ]; then
        echo -e "${RED}ERROR: This script must be run as root.${NC}"
        echo "  Run: sudo bash $0 $*"
        exit 1
    fi
}

# ── confirm helper ────────────────────────────────────────────────────────────
# Usage: confirm_restart [--yes]
confirm_restart() {
    local yes_flag="${1:-}"
    echo ""
    echo -e "${YELLOW}WARNING: This step will run 'systemctl restart containerd'.${NC}"
    echo "  This bounces all containerd shims (including Docker's). Running Docker"
    echo "  containers will be paused briefly; leaked sandboxes are harmless."
    echo ""
    if [ "${yes_flag}" = "--yes" ]; then
        return 0
    fi
    read -r -p "Proceed with containerd restart? [y/N] " ans
    case "${ans}" in
        [yY][eE][sS]|[yY]) return 0 ;;
        *) echo "Aborted."; exit 1 ;;
    esac
}

# ── create det wrapper if absent ──────────────────────────────────────────────
ensure_det_wrapper() {
    if [ ! -f "${DET_WRAPPER}" ]; then
        info "Creating det-runsc wrapper at ${DET_WRAPPER}"
        cat > "${DET_WRAPPER}" <<EOF
#!/bin/sh
exec ${RUNSC_BIN} --deterministic --seed=1 --network=none --ignore-cgroups "\$@"
EOF
        chmod +x "${DET_WRAPPER}"
    fi
    if [ ! -x "${RUNSC_BIN}" ]; then
        warn "runsc binary not found or not executable at: ${RUNSC_BIN}"
        warn "Build it first: cd /home/owner/Work/gvisor && make runsc"
    fi
}

# ═════════════════════════════════════════════════════════════════════════════
# SUBCOMMAND: setup
# ═════════════════════════════════════════════════════════════════════════════
cmd_setup() {
    local yes_flag="${1:-}"
    banner "SETUP: crictl + CNI + containerd config"

    require_root

    # ── 1. Install crictl ─────────────────────────────────────────────────────
    if [ -x "${CRICTL_BIN}" ]; then
        local cv; cv=$("${CRICTL_BIN}" --version 2>/dev/null | awk '{print $3}' || echo "unknown")
        info "crictl already installed (${cv}); skipping download."
    else
        info "Downloading crictl ${CRICTL_VERSION} …"
        local arch; arch=$(uname -m)
        case "${arch}" in
            x86_64) arch="amd64" ;;
            aarch64|arm64) arch="arm64" ;;
            *) echo "Unsupported arch: ${arch}"; exit 1 ;;
        esac
        local tgz="/tmp/crictl-${CRICTL_VERSION}-linux-${arch}.tar.gz"
        curl -fsSL -o "${tgz}" \
            "https://github.com/kubernetes-sigs/cri-tools/releases/download/${CRICTL_VERSION}/crictl-${CRICTL_VERSION}-linux-${arch}.tar.gz"
        tar -C /usr/local/bin -xzf "${tgz}" crictl
        rm -f "${tgz}"
        info "crictl installed at ${CRICTL_BIN}"
    fi

    # ── 2. Write /etc/crictl.yaml ─────────────────────────────────────────────
    info "Writing ${CRICTL_YAML}"
    cat > "${CRICTL_YAML}" <<EOF
runtime-endpoint: unix://${CONTAINERD_SOCK}
image-endpoint: unix://${CONTAINERD_SOCK}
timeout: 20
debug: false
EOF

    # ── 3. Install CNI plugins ────────────────────────────────────────────────
    if [ -x "${CNI_BIN_DIR}/loopback" ] && [ -x "${CNI_BIN_DIR}/bridge" ]; then
        info "CNI plugins already present in ${CNI_BIN_DIR}; skipping download."
    else
        info "Downloading CNI plugins ${CNI_VERSION} …"
        local arch; arch=$(uname -m)
        case "${arch}" in
            x86_64) arch="amd64" ;;
            aarch64|arm64) arch="arm64" ;;
        esac
        local tgz="/tmp/cni-plugins-linux-${arch}-${CNI_VERSION}.tgz"
        curl -fsSL -o "${tgz}" \
            "https://github.com/containernetworking/plugins/releases/download/${CNI_VERSION}/cni-plugins-linux-${arch}-${CNI_VERSION}.tgz"
        mkdir -p "${CNI_BIN_DIR}"
        tar -C "${CNI_BIN_DIR}" -xzf "${tgz}"
        rm -f "${tgz}"
        info "CNI plugins installed in ${CNI_BIN_DIR}"
    fi

    # ── 4. Write CNI conflist ─────────────────────────────────────────────────
    mkdir -p "${CNI_CONF_DIR}"
    if [ ! -f "${CNI_CONF_DIR}/10-det-proof.conflist" ]; then
        info "Writing CNI conflist (loopback + bridge) to ${CNI_CONF_DIR}/10-det-proof.conflist"
        cat > "${CNI_CONF_DIR}/10-det-proof.conflist" <<'EOF'
{
  "cniVersion": "1.0.0",
  "name": "det-proof-bridge",
  "plugins": [
    {
      "type": "bridge",
      "bridge": "detbr0",
      "isGateway": true,
      "ipMasq": true,
      "ipam": {
        "type": "host-local",
        "subnet": "10.88.0.0/16",
        "routes": [{"dst": "0.0.0.0/0"}]
      }
    },
    {
      "type": "portmap",
      "capabilities": {"portMappings": true}
    },
    {
      "type": "loopback"
    }
  ]
}
EOF
    else
        info "CNI conflist already present; skipping."
    fi

    # ── 5. Ensure det wrapper ─────────────────────────────────────────────────
    ensure_det_wrapper

    # ── 6. Write runsc shim config toml ──────────────────────────────────────
    # This is the ConfigPath file consumed by containerd-shim-runsc-v1.
    # It sets binary_name so the shim calls /tmp/det-runsc.sh (the det wrapper)
    # and sets grouping=true so all containers in a pod share ONE shim → ONE sentry.
    # Source: shim/shimutils/shimutils.go (binary_name key) and
    #         test/root/crictl_test.go (grouping key in runsc.toml).
    mkdir -p /etc/containerd
    info "Writing runsc shim config to ${RUNSC_SHIM_TOML}"
    cat > "${RUNSC_SHIM_TOML}" <<EOF
# gVisor containerd shim config for deterministic runsc.
# binary_name: the runsc binary the shim invokes (the REAL runsc, not the wrapper —
#   det flags are supplied via [runsc_config] below, so using the wrapper too would
#   double the flags).
# grouping=true: shim groups all pod containers under a SINGLE shim process
#   → single sentry → shared loopback netstack → intra-pod 127.0.0.1 works.
# [runsc_config] map entries become runsc GLOBAL flags: key=val → --key=val.
# Sources: pkg/shim/v1/runsc/options.go (Options struct toml keys), test/root/crictl_test.go
binary_name = "${RUNSC_BIN}"
grouping = ${GROUPING}

[runsc_config]
  deterministic = "true"
  seed = "1"
  network = "none"
  ignore-cgroups = "true"
  debug = "true"
  debug-log = "/tmp/runsc-det-logs/%ID%/"
EOF
    mkdir -p /tmp/runsc-det-logs

    # ── 7. Write containerd config.toml ──────────────────────────────────────
    # containerd 2.3.1 uses version=4 config with plugin keys:
    #   io.containerd.cri.v1.runtime  (runtime/CRI config)
    #   io.containerd.cri.v1.images   (image service)
    # Source: `containerd config default` on this system.
    # The runsc-det runtime uses runtime_type = "io.containerd.runsc.v1"
    # which invokes containerd-shim-runsc-v1 (gVisor's dedicated shim).
    # That shim honours the CRI annotations (io.kubernetes.cri.container-type,
    # io.kubernetes.cri.sandbox-id) set by crictl — see runsc/specutils/cri.go.
    # With grouping=true it groups all pod containers under one shim → one sentry.
    #
    # ALTERNATIVE (no-build path via runc-v2+BinaryName): set
    #   runtime_type = "io.containerd.runc.v2"
    #   options.BinaryName = "/tmp/det-runsc.sh"
    # This avoids building containerd-shim-runsc-v1 but loses shim-level grouping
    # and the CRI annotation plumbing that lives inside that shim. The runc-v2 shim
    # does pass OCI annotations through, so runsc WOULD see them, but without the
    # gVisor shim's grouping logic a separate shim process is spawned per container,
    # which means separate sentries → separate netstack → GAP2 remains.
    # CONCLUSION: we MUST use the gVisor shim (io.containerd.runsc.v1) to get
    # single-sentry grouping and thereby prove GAP2. The no-build shortcut is a
    # non-starter for this specific proof.

    # SAFETY: docker uses THIS system containerd (moby namespace, shared core:
    # snapshotter/content store). We must NOT drop containerd's defaults, so we
    # generate the FULL default config and APPEND only the runsc-det runtime.
    # The default already sets the pause sandbox image (registry.k8s.io/pause:3.10.2)
    # and CNI dirs (/opt/cni/bin, /etc/cni/net.d) — the same dirs we populate above.
    # Only back up the TRUE original (never overwrite an existing .bak on re-run).
    if [ -f "${CONFIG_FILE}" ] && grep -q "DetVisor" "${CONFIG_FILE}" 2>/dev/null; then
        info "Existing ${CONFIG_FILE} was generated by this script; not backing up (teardown removes it)."
    elif [ -f "${CONFIG_FILE}" ] && [ ! -f "${CONFIG_BAK}" ]; then
        info "Backing up original ${CONFIG_FILE} → ${CONFIG_BAK}"
        cp -f "${CONFIG_FILE}" "${CONFIG_BAK}"
    elif [ -f "${CONFIG_BAK}" ]; then
        info "Original backup already exists at ${CONFIG_BAK}; preserving it."
    else
        info "No existing ${CONFIG_FILE}; teardown will remove the generated one."
    fi

    info "Generating default containerd config (${CONFIG_FILE}) + appending runsc-det"
    containerd config default > "${CONFIG_FILE}"

    if grep -q "runtimes.runsc-det\]" "${CONFIG_FILE}"; then
        info "runsc-det runtime already present; not appending again."
    else
        info "Appending runsc-det runtime stanza (defaults preserved)"
        cat >> "${CONFIG_FILE}" <<EOF

# ── DetVisor: deterministic gVisor runtime via the dedicated runsc shim ──────
# Appended to the generated default so nothing docker/core relies on is dropped.
# runtime_type io.containerd.runsc.v1 → containerd-shim-runsc-v1 (grouping);
# ConfigPath → runsc-det.toml (binary_name=det wrapper, grouping=true, det flags).
# sandboxer='podsandbox' (legacy Task-API pod) is REQUIRED: the gVisor shim does
# NOT implement the containerd-2.x Sandbox controller API — sandboxer='shim' routes
# pod creation through that API and returns Unimplemented (that's exactly what the
# NEGATIVE test test/root/crictl_sandbox_test.go::TestSandboxControllerUnimplemented
# asserts). The PASSING tests (TestCrictlOneShim/TestExecWithGrouping) use no
# sandboxer field → the default podsandbox path, which the shim's Task API supports.
# Sources: test/root/crictl_test.go (containerdConfig), test/root/crictl_sandbox_test.go
[plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.runsc-det]
  runtime_type = 'io.containerd.runsc.v1'
  sandboxer = 'podsandbox'
  [plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.runsc-det.options]
    TypeUrl = 'io.containerd.runsc.v1.options'
    ConfigPath = '${RUNSC_SHIM_TOML}'
EOF
    fi

    # ── 8. Ensure shim binary is discoverable ─────────────────────────────────
    # containerd-shim-runsc-v1 must be on PATH. Check common locations.
    local shim_path
    shim_path=$(command -v containerd-shim-runsc-v1 2>/dev/null || true)
    if [ -z "${shim_path}" ]; then
        # Try to find it from gVisor build output
        local built_shim="/home/owner/Work/gvisor/bazel-bin/shim/containerd-shim-runsc-v1_/containerd-shim-runsc-v1"
        if [ -x "${built_shim}" ]; then
            info "Linking built shim → /usr/local/bin/containerd-shim-runsc-v1"
            ln -sf "${built_shim}" /usr/local/bin/containerd-shim-runsc-v1
        else
            warn "containerd-shim-runsc-v1 NOT FOUND on PATH or in bazel-bin."
            warn "Either:"
            warn "  (a) Build it: cd /home/owner/Work/gvisor && make runsc-shim  (or similar)"
            warn "  (b) Install from gVisor release: see https://gvisor.dev/docs/user_guide/install/"
            warn "  (c) Copy pre-built binary to /usr/local/bin/containerd-shim-runsc-v1"
            warn "containerd WILL FAIL to start the runsc-det runtime without this binary."
        fi
    else
        info "containerd-shim-runsc-v1 found at: ${shim_path}"
    fi

    # ── 9. Pull sandbox (pause) image ─────────────────────────────────────────
    confirm_restart "${yes_flag}"
    info "Restarting containerd …"
    systemctl restart containerd
    sleep 2

    info "Pulling sandbox image ${SANDBOX_IMAGE} (host-side pull, not in-sandbox) …"
    "${CRICTL_BIN}" pull "${SANDBOX_IMAGE}" || {
        warn "Could not pull ${SANDBOX_IMAGE}. If offline, consider:"
        warn "  docker pull registry.k8s.io/pause:3.10.2 && docker save ... | ctr -n k8s.io images import -"
        warn "Continuing — the proof will fail at sandbox creation if pause is missing."
    }

    # ── 10. Import alpine into k8s.io namespace ───────────────────────────────
    info "Importing alpine image into k8s.io namespace (for proof containers) …"
    if ctr -n k8s.io images ls 2>/dev/null | grep -q "docker.io/library/alpine"; then
        info "alpine already present in k8s.io namespace."
    elif docker image inspect alpine:latest &>/dev/null 2>&1; then
        info "Found alpine in docker; piping through ctr import …"
        docker save alpine:latest | ctr -n k8s.io images import -
        info "alpine imported."
    else
        warn "alpine not in docker. Attempting crictl pull …"
        "${CRICTL_BIN}" pull docker.io/library/alpine:latest || {
            warn "crictl pull alpine failed. Ensure network access or pre-load the image."
            warn "Manual import: docker pull alpine:latest && docker save alpine:latest | sudo ctr -n k8s.io images import -"
        }
    fi

    banner "SETUP COMPLETE"
    echo "  Config: ${CONFIG_FILE}"
    echo "  Shim config: ${RUNSC_SHIM_TOML}"
    echo "  crictl: ${CRICTL_BIN}"
    echo "  CNI: ${CNI_BIN_DIR}"
    echo ""
    echo "  Next: sudo bash $0 proof"
}

# ═════════════════════════════════════════════════════════════════════════════
# SUBCOMMAND: proof
# ═════════════════════════════════════════════════════════════════════════════
cmd_proof() {
    banner "PROOF: 2-container det-runsc pod via CRI"

    require_root

    if ! command -v "${CRICTL_BIN}" &>/dev/null; then
        echo "crictl not found. Run: sudo bash $0 setup --yes" >&2; exit 1
    fi

    # Working temp dir for JSON specs
    PROOF_TMP=$(mktemp -d /tmp/det-proof-XXXX)
    trap 'echo "Cleaning up ${PROOF_TMP}"; rm -rf "${PROOF_TMP}"' EXIT

    local LOG_DIR="${PROOF_TMP}/logs"
    mkdir -p "${LOG_DIR}"

    # ── Write pod sandbox JSON ─────────────────────────────────────────────────
    # uid must be unique per run; use timestamp + random suffix
    local UID_SUFFIX; UID_SUFFIX=$(date +%s%3N)
    cat > "${PROOF_TMP}/sandbox.json" <<EOF
{
  "metadata": {
    "name": "det-proof",
    "namespace": "default",
    "attempt": 1,
    "uid": "det-proof-${UID_SUFFIX}"
  },
  "log_directory": "${LOG_DIR}",
  "linux": {}
}
EOF

    # ── Container A: listener ─────────────────────────────────────────────────
    # Uses busybox nc from alpine. The while loop keeps a blocking accept alive
    # so the sentry's deadlock detector sees an externally-notified task and does
    # NOT fire exit-86. Timer-based waits (sleep) evaporate under det; nc accept
    # is a real external wait and is safe.
    # Note: busybox nc on alpine uses BusyBox nc which does NOT support -e.
    # We use: echo PONG | nc -l -p 5555  (single connection then loop)
    # The loop is: while true; do echo PONG | nc -l -p 5555; done
    # Each iteration blocks on accept (external wait). Safe under det.
    cat > "${PROOF_TMP}/listener.json" <<EOF
{
  "metadata": {"name": "listener"},
  "image": {"image": "docker.io/library/alpine:latest"},
  "command": ["sh", "-c", "echo LISTENER_UP; while true; do echo PONG | nc -l -p 5555; done"],
  "log_path": "listener.log",
  "linux": {}
}
EOF

    # ── Container B: client ───────────────────────────────────────────────────
    # Tests joined↔joined 127.0.0.1 TCP (GAP2).
    # sleep 1 evaporates under det (virtual clock fast-forward) — that's fine,
    # the point is just to let the listener's accept be ready. Under det the
    # sequence is still ordered correctly because the sentry serialises execution.
    # We add a small retry loop to tolerate the listener not being ready yet.
    cat > "${PROOF_TMP}/client.json" <<EOF
{
  "metadata": {"name": "client"},
  "image": {"image": "docker.io/library/alpine:latest"},
  "command": ["sh", "-c", "echo CLIENT_START; i=0; while [ \$i -lt 5 ]; do RESP=\$(echo ping | nc -w2 127.0.0.1 5555 2>/dev/null) && break; i=\$((i+1)); done; echo GOT:\${RESP:-EMPTY}; echo CLIENT_DONE"],
  "log_path": "client.log",
  "linux": {}
}
EOF

    # ── Start sandbox ─────────────────────────────────────────────────────────
    info "Creating pod sandbox (runtime: ${RUNTIME_HANDLER}) …"
    local SANDBOX_ID
    SANDBOX_ID=$("${CRICTL_BIN}" runp --runtime "${RUNTIME_HANDLER}" "${PROOF_TMP}/sandbox.json" 2>&1) || {
        fail "crictl runp failed: ${SANDBOX_ID}"
        echo ""
        echo "--- last 40 lines of containerd journal ---"
        journalctl -u containerd --no-pager -n 40 2>/dev/null || true
        exit 1
    }
    info "Sandbox ID: ${SANDBOX_ID}"

    # ── Create and start listener container ────────────────────────────────────
    info "Creating listener container …"
    local LISTENER_ID
    LISTENER_ID=$("${CRICTL_BIN}" create "${SANDBOX_ID}" "${PROOF_TMP}/listener.json" "${PROOF_TMP}/sandbox.json" 2>&1) || {
        fail "crictl create listener failed: ${LISTENER_ID}"
        dump_diagnostics "${SANDBOX_ID}" "" ""
        exit 1
    }
    info "Listener ID: ${LISTENER_ID}"

    info "Starting listener container …"
    "${CRICTL_BIN}" start "${LISTENER_ID}" || {
        fail "crictl start listener failed"
        dump_diagnostics "${SANDBOX_ID}" "${LISTENER_ID}" ""
        exit 1
    }
    # Brief real-time wait for listener to bind (nc -l is quick to bind)
    sleep 1

    # ── Create and start client container ─────────────────────────────────────
    info "Creating client container …"
    local CLIENT_ID
    CLIENT_ID=$("${CRICTL_BIN}" create "${SANDBOX_ID}" "${PROOF_TMP}/client.json" "${PROOF_TMP}/sandbox.json" 2>&1) || {
        fail "crictl create client failed: ${CLIENT_ID}"
        dump_diagnostics "${SANDBOX_ID}" "${LISTENER_ID}" ""
        exit 1
    }
    info "Client ID: ${CLIENT_ID}"

    info "Starting client container …"
    "${CRICTL_BIN}" start "${CLIENT_ID}" || {
        fail "crictl start client failed"
        dump_diagnostics "${SANDBOX_ID}" "${LISTENER_ID}" "${CLIENT_ID}"
        exit 1
    }

    # Wait for client to complete (it runs to completion, not a daemon)
    info "Waiting for client container to finish (up to 10s) …"
    local waited=0
    while [ "${waited}" -lt 10 ]; do
        local client_state
        client_state=$("${CRICTL_BIN}" inspect "${CLIENT_ID}" 2>/dev/null \
            | python3 -c "import sys,json; d=json.load(sys.stdin); print(d['status']['state'])" 2>/dev/null || echo "UNKNOWN")
        if [ "${client_state}" = "CONTAINER_EXITED" ]; then
            info "Client exited."
            break
        fi
        sleep 1
        waited=$((waited + 1))
    done

    # ── Collect logs ──────────────────────────────────────────────────────────
    banner "COLLECTING LOGS"

    local listener_logs client_logs
    listener_logs=$("${CRICTL_BIN}" logs "${LISTENER_ID}" 2>&1 || true)
    client_logs=$("${CRICTL_BIN}" logs "${CLIENT_ID}" 2>&1 || true)

    echo "--- listener logs ---"
    echo "${listener_logs}"
    echo "--- client logs ---"
    echo "${client_logs}"

    # ── GAP3: exec test ───────────────────────────────────────────────────────
    banner "GAP3 EXEC TEST"
    local exec_out exec_rc=0
    exec_out=$("${CRICTL_BIN}" exec "${LISTENER_ID}" echo EXEC_OK 2>&1) || exec_rc=$?
    info "exec output: ${exec_out} (rc=${exec_rc})"

    # ── INSPECTP for netns info ───────────────────────────────────────────────
    banner "NETNS DIAGNOSTICS (inspectp)"
    "${CRICTL_BIN}" inspectp "${SANDBOX_ID}" 2>/dev/null \
        | python3 -c "
import sys, json
d = json.load(sys.stdin)
ns = d.get('info', {}).get('runtimeSpec', {}).get('linux', {}).get('namespaces', [])
for n in ns:
    print(f\"  ns type={n.get('type')} path={n.get('path','<private>')}\")
" 2>/dev/null || "${CRICTL_BIN}" inspectp "${SANDBOX_ID}" 2>/dev/null | head -30 || true

    # ── Container status ──────────────────────────────────────────────────────
    banner "CONTAINER STATUS"
    "${CRICTL_BIN}" ps -a 2>/dev/null | grep -E "det-proof|listener|client|CONTAINER" || true

    # ══════════════════════════════════════════════════════════════════════════
    # VERDICTS
    # ══════════════════════════════════════════════════════════════════════════
    banner "VERDICTS"

    local overall_pass=true

    # GAP1: per-container CRI logs
    local gap1_pass=true
    if echo "${listener_logs}" | grep -q "LISTENER_UP"; then
        pass "GAP1 (stdio/logs): listener log contains LISTENER_UP"
    else
        fail "GAP1 (stdio/logs): listener log does NOT contain LISTENER_UP"
        gap1_pass=false; overall_pass=false
    fi
    if echo "${client_logs}" | grep -q "CLIENT_START"; then
        pass "GAP1 (stdio/logs): client log contains CLIENT_START"
    else
        fail "GAP1 (stdio/logs): client log does NOT contain CLIENT_START"
        gap1_pass=false; overall_pass=false
    fi

    # GAP2: joined↔joined 127.0.0.1 TCP
    if echo "${client_logs}" | grep -q "GOT:PONG"; then
        pass "GAP2 (netns/127.0.0.1): client received PONG from listener (joined↔joined TCP works)"
    else
        fail "GAP2 (netns/127.0.0.1): client did NOT receive PONG"
        info "  client logs: ${client_logs}"
        overall_pass=false
    fi

    # GAP3: exec into joined container
    if [ "${exec_rc}" -eq 0 ] && echo "${exec_out}" | grep -q "EXEC_OK"; then
        pass "GAP3 (exec): crictl exec into listener returned EXEC_OK (exit 0)"
    else
        fail "GAP3 (exec): crictl exec FAILED (rc=${exec_rc})"
        info "  exec output: ${exec_out}"
        overall_pass=false
    fi

    echo ""
    if ${overall_pass}; then
        echo -e "${GREEN}ALL GAPS RESOLVED — CRI/containerd+runsc-shim path works for multi-container det pod.${NC}"
    else
        echo -e "${RED}ONE OR MORE GAPS NOT RESOLVED — see FAIL lines above.${NC}"
        echo ""
        dump_diagnostics "${SANDBOX_ID}" "${LISTENER_ID}" "${CLIENT_ID}"
        exit 1
    fi
}

# ── Diagnostics dump (called on failure) ──────────────────────────────────────
dump_diagnostics() {
    local sandbox_id="${1:-}" listener_id="${2:-}" client_id="${3:-}"
    banner "FAILURE DIAGNOSTICS"

    if [ -n "${listener_id}" ]; then
        echo "--- listener crictl logs ---"
        "${CRICTL_BIN}" logs "${listener_id}" 2>&1 | tail -40 || true
        echo "--- listener crictl inspect (status) ---"
        "${CRICTL_BIN}" inspect "${listener_id}" 2>/dev/null \
            | python3 -c "import sys,json; d=json.load(sys.stdin); print(json.dumps(d.get('status',{}), indent=2))" 2>/dev/null \
            | head -30 || true
    fi
    if [ -n "${client_id}" ]; then
        echo "--- client crictl logs ---"
        "${CRICTL_BIN}" logs "${client_id}" 2>&1 | tail -40 || true
        echo "--- client crictl inspect (status) ---"
        "${CRICTL_BIN}" inspect "${client_id}" 2>/dev/null \
            | python3 -c "import sys,json; d=json.load(sys.stdin); print(json.dumps(d.get('status',{}), indent=2))" 2>/dev/null \
            | head -30 || true
    fi
    echo "--- last 40 lines containerd journal ---"
    journalctl -u containerd --no-pager -n 40 2>/dev/null || true
    echo "--- runsc det logs (if any) ---"
    ls /tmp/runsc-det-logs/ 2>/dev/null && find /tmp/runsc-det-logs/ -name "*.log" -newer /tmp -exec tail -20 {} \; 2>/dev/null | head -80 || true
}

# ═════════════════════════════════════════════════════════════════════════════
# SUBCOMMAND: teardown
# ═════════════════════════════════════════════════════════════════════════════
cmd_teardown() {
    banner "TEARDOWN"
    require_root

    # Stop and remove all det-proof pods
    local pods
    pods=$("${CRICTL_BIN}" pods --name det-proof -q 2>/dev/null || true)
    if [ -n "${pods}" ]; then
        for pod in ${pods}; do
            info "Stopping pod ${pod} …"
            # Stop all containers in pod first
            local conts
            conts=$("${CRICTL_BIN}" ps -a --pod "${pod}" -q 2>/dev/null || true)
            for c in ${conts}; do
                "${CRICTL_BIN}" stop "${c}" 2>/dev/null || true
                "${CRICTL_BIN}" rm "${c}" 2>/dev/null || true
            done
            "${CRICTL_BIN}" stopp "${pod}" 2>/dev/null || true
            "${CRICTL_BIN}" rmp "${pod}" 2>/dev/null || true
        done
        info "Pod(s) removed."
    else
        info "No det-proof pods found."
    fi

    # Restore config
    if [ -f "${CONFIG_BAK}" ]; then
        info "Restoring ${CONFIG_BAK} → ${CONFIG_FILE}"
        mv -f "${CONFIG_BAK}" "${CONFIG_FILE}"
    elif [ -f "${CONFIG_FILE}" ]; then
        info "Removing generated ${CONFIG_FILE} (no backup to restore)"
        rm -f "${CONFIG_FILE}"
    fi

    # Remove shim toml
    rm -f "${RUNSC_SHIM_TOML}"

    # Restart containerd to pick up restored config
    info "Restarting containerd …"
    systemctl restart containerd
    info "Teardown complete."
}

# ═════════════════════════════════════════════════════════════════════════════
# SUBCOMMAND: status
# ═════════════════════════════════════════════════════════════════════════════
cmd_status() {
    banner "STATUS"
    require_root
    info "crictl version:"
    "${CRICTL_BIN}" version 2>&1 || true
    echo ""
    info "crictl info (runtime handlers):"
    "${CRICTL_BIN}" info 2>&1 | python3 -c "
import sys, json
try:
    d = json.load(sys.stdin)
    runtimes = d.get('config', {}).get('containerd', {}).get('runtimes', {})
    for name, cfg in runtimes.items():
        print(f'  handler={name} type={cfg.get(\"runtimeType\",\"?\")}')
except Exception as e:
    print(f'  (parse error: {e})')
" 2>/dev/null || "${CRICTL_BIN}" info 2>&1 | head -30 || true
    echo ""
    info "crictl pods:"
    "${CRICTL_BIN}" pods 2>&1 || true
    echo ""
    info "crictl images (k8s.io namespace):"
    "${CRICTL_BIN}" images 2>&1 | head -20 || true
}

# ═════════════════════════════════════════════════════════════════════════════
# MAIN DISPATCH
# ═════════════════════════════════════════════════════════════════════════════
usage() {
    cat <<EOF
Usage: sudo bash $0 <subcommand> [--yes]

Subcommands:
  setup     Install crictl + CNI, write containerd config, restart containerd.
            Use --yes to skip interactive confirm for containerd restart.
  proof     Run the 2-container det pod proof test.
  all       setup then proof (pass --yes to skip confirm).
  teardown  Remove test pod, restore containerd config, restart containerd.
  status    Show crictl version, runtime handlers, pods, images.

Example run sequence:
  sudo bash cri-det-proof.sh setup --yes
  sudo bash cri-det-proof.sh proof
  sudo bash cri-det-proof.sh teardown

PREREQUISITE: containerd-shim-runsc-v1 must be on PATH (e.g. /usr/local/bin/).
  Already built at bazel-bin/shim/containerd-shim-runsc-v1_/containerd-shim-runsc-v1
  (via: make build TARGETS=//shim:containerd-shim-runsc-v1). 'setup' auto-links it
  from there to /usr/local/bin/containerd-shim-runsc-v1.
EOF
}

YES_FLAG=""
CMD="${1:-}"
shift || true
if [ "${1:-}" = "--yes" ]; then YES_FLAG="--yes"; shift || true; fi

case "${CMD}" in
    setup)    cmd_setup "${YES_FLAG}" ;;
    proof)    cmd_proof ;;
    all)      cmd_setup "${YES_FLAG}"; cmd_proof ;;
    teardown) cmd_teardown ;;
    status)   cmd_status ;;
    *)        usage ;;
esac

#!/usr/bin/env bash
# cri-postgres-proof.sh — CRI/containerd proof for a 2-service DETERMINISTIC pod
#
# Proves that a real PostgreSQL server + psql client work inside a single
# deterministic gVisor sandbox (runsc-det) via containerd/CRI:
#   - Two containers share ONE pod sandbox → ONE sentry → shared loopback netstack.
#   - intra-pod 127.0.0.1 TCP works (network=none loopback-only netstack).
#   - sleep evaporates under virtual clock — readiness uses retry-until-connect.
#   - A bounded workload is injected; its MD5 can be compared across runs to
#     demonstrate output determinism.
#
# ASSUMES setup is already done:
#   - /usr/local/bin/crictl present and working
#   - /etc/crictl.yaml pointing at containerd socket
#   - containerd configured with the `runsc-det` runtime handler
#   - CNI installed
#   - docker.io/library/postgres:17-alpine imported into k8s.io namespace
#
# Usage:
#   sudo bash cri-postgres-proof.sh <subcommand>
#
# Subcommands:
#   proof     Single run: start pod, run workload, print verdicts.
#   proof2    Two runs with fresh pods (same seed=1); compare EVENTS_MD5 values.
#   teardown  Remove any pg-det pods this script may have left behind.
#   status    Dump crictl version, info, pods, images.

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
CRICTL_BIN="/usr/local/bin/crictl"
RUNTIME_HANDLER="runsc-det"
PG_IMAGE="docker.io/library/postgres:17-alpine"
# postgres uid on the alpine image (useradd -u 70)
PG_UID=70
PROOF_TMP=""   # set per run_pod() call

# ── root check ────────────────────────────────────────────────────────────────
require_root() {
    if [ "${EUID}" != "0" ]; then
        echo -e "${RED}ERROR: This script must be run as root.${NC}"
        echo "  Run: sudo bash $0 $*"
        exit 1
    fi
}

# ── Diagnostics dump (called on failure) ─────────────────────────────────────
dump_diagnostics() {
    local sandbox_id="${1:-}" server_id="${2:-}" client_id="${3:-}"
    banner "FAILURE DIAGNOSTICS"

    if [ -n "${server_id}" ]; then
        echo "--- postgres server crictl logs ---"
        "${CRICTL_BIN}" logs "${server_id}" 2>&1 | tail -60 || true
        echo "--- postgres server crictl inspect (status) ---"
        "${CRICTL_BIN}" inspect "${server_id}" 2>/dev/null \
            | python3 -c "import sys,json; d=json.load(sys.stdin); print(json.dumps(d.get('status',{}), indent=2))" 2>/dev/null \
            | head -40 || true
    fi
    if [ -n "${client_id}" ]; then
        echo "--- psql client crictl logs ---"
        "${CRICTL_BIN}" logs "${client_id}" 2>&1 | tail -60 || true
        echo "--- psql client crictl inspect (status) ---"
        "${CRICTL_BIN}" inspect "${client_id}" 2>/dev/null \
            | python3 -c "import sys,json; d=json.load(sys.stdin); print(json.dumps(d.get('status',{}), indent=2))" 2>/dev/null \
            | head -40 || true
    fi
    echo "--- last 50 lines containerd journal ---"
    journalctl -u containerd --no-pager -n 50 2>/dev/null || true
    echo "--- runsc det logs (if any) ---"
    ls /tmp/runsc-det-logs/ 2>/dev/null \
        && find /tmp/runsc-det-logs/ -name "*.log" -newer /tmp -exec tail -20 {} \; 2>/dev/null \
        | head -100 || true
}

# ── teardown_pod: stop+rm containers then stopp+rmp the sandbox ───────────────
# Usage: teardown_pod <sandbox_id> [<container_id>...]
teardown_pod() {
    local sandbox_id="${1:-}"; shift || true
    if [ -z "${sandbox_id}" ]; then return; fi

    info "Tearing down pod ${sandbox_id} …"
    # Stop/rm each passed container id
    for cid in "$@"; do
        [ -z "${cid}" ] && continue
        "${CRICTL_BIN}" stop "${cid}" 2>/dev/null || true
        "${CRICTL_BIN}" rm   "${cid}" 2>/dev/null || true
    done

    # Also enumerate any containers still attached to this sandbox
    local remaining
    remaining=$("${CRICTL_BIN}" ps -a --pod "${sandbox_id}" -q 2>/dev/null || true)
    for cid in ${remaining}; do
        "${CRICTL_BIN}" stop "${cid}" 2>/dev/null || true
        "${CRICTL_BIN}" rm   "${cid}" 2>/dev/null || true
    done

    "${CRICTL_BIN}" stopp "${sandbox_id}" 2>/dev/null || true
    "${CRICTL_BIN}" rmp   "${sandbox_id}" 2>/dev/null || true
    info "Pod ${sandbox_id} removed."
}

# ── run_pod: create sandbox, start both containers, collect results ────────────
# Returns (via echo to caller's variable) the EVENTS_MD5 value found in logs.
# Exits non-zero on hard failure; sets global RUN_PASSED=(true|false).
RUN_PASSED=false
run_pod() {
    local run_label="${1:-run}"   # descriptive label for banner output

    banner "POSTGRES DET PROOF — ${run_label}"

    if ! command -v "${CRICTL_BIN}" &>/dev/null; then
        echo "crictl not found at ${CRICTL_BIN}" >&2; exit 1
    fi

    PROOF_TMP=$(mktemp -d /tmp/pg-det-proof-XXXX)

    # Track IDs so the EXIT trap can always clean up
    local SANDBOX_ID="" SERVER_ID="" CLIENT_ID=""

    # Register an exit trap scoped to this invocation.
    # We use a local cleanup function and re-register it.
    _pg_cleanup() {
        echo ""
        info "Cleaning up temp dir ${PROOF_TMP} and pod resources …"
        teardown_pod "${SANDBOX_ID}" "${SERVER_ID}" "${CLIENT_ID}"
        rm -rf "${PROOF_TMP}"
    }
    trap '_pg_cleanup' EXIT

    local LOG_DIR="${PROOF_TMP}/logs"
    mkdir -p "${LOG_DIR}"

    # ── Write pod sandbox JSON ─────────────────────────────────────────────────
    local UID_SUFFIX; UID_SUFFIX=$(date +%s%3N)
    cat > "${PROOF_TMP}/sandbox.json" <<EOF
{
  "metadata": {
    "name": "pg-det",
    "namespace": "default",
    "attempt": 1,
    "uid": "pg-det-${UID_SUFFIX}"
  },
  "log_directory": "${LOG_DIR}",
  "linux": {}
}
EOF

    # ── Container A: postgres server (long-lived) ─────────────────────────────
    # run_as_user 70 = postgres on the alpine image; initdb refuses root.
    # Command:
    #   1. initdb writes to /tmp/pg (writable, no-sync for speed in det mode)
    #   2. exec postgres in foreground so the container stays alive and keeps
    #      the sentry's deadlock detector happy (blocking accept on port 5432).
    #   3. listen_addresses=127.0.0.1 + unix_socket_directories=/tmp so psql
    #      can reach it either way; we use TCP (deterministic with network=none).
    #   4. fsync=off: deterministic mode has no persistent storage; fsync would
    #      be a no-op anyway but suppresses warnings.
    #
    # NOTE: ALL \$ below are escaped so the HOST shell does NOT expand them.
    # They are literal dollar signs delivered verbatim to the container's sh.
    cat > "${PROOF_TMP}/server.json" <<'ENDJSON'
{
  "metadata": {"name": "postgres"},
  "image": {"image": "docker.io/library/postgres:17-alpine"},
  "command": [
    "sh", "-c",
    "export HOME=/tmp LANG=C LC_ALL=C; echo PG_INIT; initdb -D /tmp/pg -U postgres -A trust --no-sync --locale=C --encoding=UTF8 >/tmp/initdb.out 2>&1; RC=$?; cat /tmp/initdb.out; echo INITDB_EXIT=$RC; if [ \"$RC\" = 0 ]; then echo PG_INITDB_OK; exec postgres -D /tmp/pg -c listen_addresses=127.0.0.1 -c port=5432 -c fsync=off -c unix_socket_directories=/tmp; else echo PG_INITDB_FAIL; while true; do nc -l -p 5599 2>/dev/null || break; done; fi"
  ],
  "log_path": "postgres.log",
  "linux": {
    "security_context": {
      "run_as_user": {"value": 70}
    }
  }
}
ENDJSON

    # ── Container B: psql client (bounded workload) ───────────────────────────
    # Strategy (determinism-safe):
    #   - sleep 1 between retry attempts: under the deterministic scheduler a
    #     sleeping task BLOCKS, yielding the single run-token to postgres so
    #     initdb can make progress.  Virtual time advances on quiescence and the
    #     sleep returns — this is the correct det-friendly pattern.  A busy
    #     no-sleep spin starves postgres and burns the retry budget instantly.
    #   - Up to 300 iterations (generous bound for slow initdb) so a truly-dead
    #     DB still fails rather than hanging forever.
    #   - Workload: create a table, insert 100 rows using gen_random_uuid() and
    #     random() (deterministic under runsc-det seed=1), compute md5 over
    #     ordered rows, print EVENTS_MD5 <hash>.
    #   - echo CLIENT_START / CLIENT_DONE bracket the work for log scanning.
    #
    # Shell escaping discipline:
    #   All \$ are escaped so the HOST shell passes literal $ to the container.
    #   The ENDJSON heredoc delimiter is NOT quoted here (it's inside single-quoted
    #   JSON already); the JSON string values use \" for embedded quotes.
    #   We use a quoted heredoc delimiter (<<'ENDJSON') so bash does NOT touch
    #   anything inside — the entire block is treated as a literal string.
    cat > "${PROOF_TMP}/client.json" <<'ENDJSON'
{
  "metadata": {"name": "client"},
  "image": {"image": "docker.io/library/postgres:17-alpine"},
  "command": [
    "sh", "-c",
    "export HOME=/tmp LANG=C LC_ALL=C; echo CLIENT_START; i=0; until psql -h 127.0.0.1 -p 5432 -U postgres -tAc 'select 1' >/dev/null 2>&1; do i=$((i+1)); [ $i -gt 300 ] && { echo CLIENT_NO_DB; exit 1; }; sleep 1; done; echo CLIENT_CONNECTED; psql -h 127.0.0.1 -p 5432 -U postgres -tAc \"CREATE EXTENSION IF NOT EXISTS pgcrypto;\" 2>/dev/null || true; psql -h 127.0.0.1 -p 5432 -U postgres <<'SQLEOF'\nCREATE TABLE IF NOT EXISTS events (id TEXT, val FLOAT8, ts TIMESTAMPTZ);\nINSERT INTO events SELECT gen_random_uuid()::text, random(), clock_timestamp() FROM generate_series(1,100);\nSELECT 'EVENTS_MD5 ' || md5(string_agg(id || '|' || val::text || '|' || ts::text, ',' ORDER BY id)) FROM events;\nSQLEOF\necho CLIENT_DONE"
  ],
  "log_path": "client.log",
  "linux": {
    "security_context": {
      "run_as_user": {"value": 70}
    }
  }
}
ENDJSON

    # ── Start sandbox ─────────────────────────────────────────────────────────
    info "Creating pod sandbox (runtime: ${RUNTIME_HANDLER}) …"
    SANDBOX_ID=$("${CRICTL_BIN}" runp --runtime "${RUNTIME_HANDLER}" "${PROOF_TMP}/sandbox.json" 2>&1) || {
        fail "crictl runp failed: ${SANDBOX_ID}"
        echo ""
        echo "--- last 40 lines of containerd journal ---"
        journalctl -u containerd --no-pager -n 40 2>/dev/null || true
        exit 1
    }
    info "Sandbox ID: ${SANDBOX_ID}"

    # ── Create and start postgres server container ────────────────────────────
    info "Creating postgres server container …"
    SERVER_ID=$("${CRICTL_BIN}" create "${SANDBOX_ID}" "${PROOF_TMP}/server.json" "${PROOF_TMP}/sandbox.json" 2>&1) || {
        fail "crictl create postgres failed: ${SERVER_ID}"
        dump_diagnostics "${SANDBOX_ID}" "" ""
        exit 1
    }
    info "Server container ID: ${SERVER_ID}"

    info "Starting postgres server container …"
    "${CRICTL_BIN}" start "${SERVER_ID}" || {
        fail "crictl start postgres failed"
        dump_diagnostics "${SANDBOX_ID}" "${SERVER_ID}" ""
        exit 1
    }

    # ── Create and start psql client container ────────────────────────────────
    # No sleep here — the client's own retry loop handles readiness.
    info "Creating psql client container …"
    CLIENT_ID=$("${CRICTL_BIN}" create "${SANDBOX_ID}" "${PROOF_TMP}/client.json" "${PROOF_TMP}/sandbox.json" 2>&1) || {
        fail "crictl create client failed: ${CLIENT_ID}"
        dump_diagnostics "${SANDBOX_ID}" "${SERVER_ID}" ""
        exit 1
    }
    info "Client container ID: ${CLIENT_ID}"

    info "Starting psql client container …"
    "${CRICTL_BIN}" start "${CLIENT_ID}" || {
        fail "crictl start client failed"
        dump_diagnostics "${SANDBOX_ID}" "${SERVER_ID}" "${CLIENT_ID}"
        exit 1
    }

    # ── Wait for client container to reach CONTAINER_EXITED ──────────────────
    # Bounded to ~60 iterations; each poll is a real crictl inspect call.
    # No fixed host-side sleep — we poll container state.  The client itself
    # does sleep 1 between psql attempts (up to 300), so it may legitimately
    # take many real seconds to exit; 60 polls gives enough headroom without
    # assuming any fixed timing.  The postgres server blocks on accept keeping
    # the sentry alive throughout.
    info "Waiting for client container to exit (up to ~60 polls) …"
    local poll=0 client_state="UNKNOWN"
    while [ "${poll}" -lt 60 ]; do
        client_state=$("${CRICTL_BIN}" inspect "${CLIENT_ID}" 2>/dev/null \
            | python3 -c "import sys,json; d=json.load(sys.stdin); print(d['status']['state'])" 2>/dev/null \
            || echo "UNKNOWN")
        if [ "${client_state}" = "CONTAINER_EXITED" ]; then
            info "Client exited after ${poll} poll(s)."
            break
        fi
        poll=$((poll + 1))
    done

    if [ "${client_state}" != "CONTAINER_EXITED" ]; then
        warn "Client container did not exit within poll limit (state: ${client_state})"
    fi

    # ── Collect logs ──────────────────────────────────────────────────────────
    banner "CONTAINER LOGS — ${run_label}"

    local server_logs client_logs
    server_logs=$("${CRICTL_BIN}" logs "${SERVER_ID}" 2>&1 || true)
    client_logs=$("${CRICTL_BIN}" logs "${CLIENT_ID}" 2>&1 || true)

    echo "--- postgres server logs ---"
    echo "${server_logs}"
    echo "--- psql client logs ---"
    echo "${client_logs}"

    # ── Extract EVENTS_MD5 ────────────────────────────────────────────────────
    local events_md5=""
    events_md5=$(echo "${client_logs}" | grep -oP '(?<=EVENTS_MD5 )\S+' 2>/dev/null || true)

    # ══════════════════════════════════════════════════════════════════════════
    # VERDICTS
    # ══════════════════════════════════════════════════════════════════════════
    banner "VERDICTS — ${run_label}"

    local overall_pass=true

    # Verdict 1: server ran initdb successfully
    if echo "${server_logs}" | grep -q "PG_INITDB_OK"; then
        pass "server init: postgres log contains PG_INITDB_OK"
    else
        fail "server init: postgres log does NOT contain PG_INITDB_OK"
        if echo "${server_logs}" | grep -q "PG_INIT"; then
            info "  (PG_INIT marker present; initdb may have failed — check server logs above)"
        fi
        overall_pass=false
    fi

    # Verdict 2: client connected and completed workload
    if echo "${client_logs}" | grep -q "CLIENT_NO_DB"; then
        fail "client connected: client gave up waiting for DB (CLIENT_NO_DB)"
        overall_pass=false
    elif [ -n "${events_md5}" ]; then
        pass "client connected: client reached DB over 127.0.0.1 TCP and computed EVENTS_MD5"
    else
        fail "client connected: EVENTS_MD5 not found in client logs"
        overall_pass=false
    fi

    # Verdict 3: client completed cleanly
    if echo "${client_logs}" | grep -q "CLIENT_DONE"; then
        pass "client workload: CLIENT_DONE marker present"
    else
        fail "client workload: CLIENT_DONE marker NOT found"
        overall_pass=false
    fi

    # Print MD5 prominently
    if [ -n "${events_md5}" ]; then
        echo ""
        echo -e "  ${CYAN}EVENTS_MD5 = ${events_md5}${NC}"
        echo ""
    fi

    if ${overall_pass}; then
        echo -e "${GREEN}ALL VERDICTS PASS — deterministic postgres pod works via CRI/containerd runsc-det.${NC}"
        RUN_PASSED=true
    else
        echo -e "${RED}ONE OR MORE VERDICTS FAILED — see FAIL lines above.${NC}"
        dump_diagnostics "${SANDBOX_ID}" "${SERVER_ID}" "${CLIENT_ID}"
        RUN_PASSED=false
        # Don't exit yet — let EXIT trap clean up, then caller decides
    fi

    # Stash MD5 for the caller (proof2 uses this)
    RUN_MD5="${events_md5}"

    # Explicit teardown before EXIT trap fires (so trap doesn't double-attempt)
    _pg_cleanup
    # Disarm the EXIT trap so it doesn't fire again on normal function return
    trap - EXIT
}

# ═════════════════════════════════════════════════════════════════════════════
# SUBCOMMAND: proof
# ═════════════════════════════════════════════════════════════════════════════
cmd_proof() {
    require_root
    RUN_MD5=""
    run_pod "single-run"
    if ! ${RUN_PASSED}; then
        exit 1
    fi
}

# ═════════════════════════════════════════════════════════════════════════════
# SUBCOMMAND: proof2 — two fresh pods, compare MD5s to prove determinism
# ═════════════════════════════════════════════════════════════════════════════
cmd_proof2() {
    require_root
    banner "DETERMINISM PROOF — 2 independent runs, compare EVENTS_MD5"

    RUN_MD5=""
    run_pod "run-1"
    local md5_run1="${RUN_MD5}"
    local pass_run1="${RUN_PASSED}"

    RUN_MD5=""
    run_pod "run-2"
    local md5_run2="${RUN_MD5}"
    local pass_run2="${RUN_PASSED}"

    banner "DETERMINISM VERDICT"

    if ! ${pass_run1} || ! ${pass_run2}; then
        fail "One or both runs failed — cannot compare MD5s"
        info "  run-1 passed: ${pass_run1}  md5=${md5_run1:-<none>}"
        info "  run-2 passed: ${pass_run2}  md5=${md5_run2:-<none>}"
        exit 1
    fi

    info "run-1 EVENTS_MD5 = ${md5_run1}"
    info "run-2 EVENTS_MD5 = ${md5_run2}"
    echo ""

    if [ -z "${md5_run1}" ] || [ -z "${md5_run2}" ]; then
        fail "determinism: one or both MD5 values are empty"
        exit 1
    fi

    if [ "${md5_run1}" = "${md5_run2}" ]; then
        pass "determinism: EVENTS_MD5 identical across both runs"
        echo -e "  ${CYAN}EVENTS_MD5 = ${md5_run1}${NC}"
        echo ""
        echo -e "${GREEN}DETERMINISM PROVEN — same seed produces identical postgres workload output.${NC}"
    else
        fail "determinism: EVENTS_MD5 values DIFFER"
        info "  run-1: ${md5_run1}"
        info "  run-2: ${md5_run2}"
        echo ""
        echo -e "${RED}DETERMINISM BROKEN — check runsc-det config (seed, network, clock).${NC}"
        exit 1
    fi
}

# ═════════════════════════════════════════════════════════════════════════════
# SUBCOMMAND: teardown — remove any pg-det pods left behind
# ═════════════════════════════════════════════════════════════════════════════
cmd_teardown() {
    banner "TEARDOWN: removing pg-det pods"
    require_root

    local pods
    pods=$("${CRICTL_BIN}" pods --name pg-det -q 2>/dev/null || true)
    if [ -n "${pods}" ]; then
        for pod in ${pods}; do
            info "Stopping pod ${pod} …"
            local conts
            conts=$("${CRICTL_BIN}" ps -a --pod "${pod}" -q 2>/dev/null || true)
            for c in ${conts}; do
                "${CRICTL_BIN}" stop "${c}" 2>/dev/null || true
                "${CRICTL_BIN}" rm   "${c}" 2>/dev/null || true
            done
            "${CRICTL_BIN}" stopp "${pod}" 2>/dev/null || true
            "${CRICTL_BIN}" rmp   "${pod}" 2>/dev/null || true
        done
        info "All pg-det pods removed."
    else
        info "No pg-det pods found."
    fi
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
    info "Pods named pg-det:"
    "${CRICTL_BIN}" pods --name pg-det 2>&1 || true
    echo ""
    info "postgres:17-alpine in k8s.io namespace:"
    ctr -n k8s.io images ls 2>/dev/null | grep postgres || info "  (not found — import with: docker save postgres:17-alpine | sudo ctr -n k8s.io images import -)"
}

# ═════════════════════════════════════════════════════════════════════════════
# MAIN DISPATCH
# ═════════════════════════════════════════════════════════════════════════════
usage() {
    cat <<'EOF'
Usage: sudo bash cri-postgres-proof.sh <subcommand>

Subcommands:
  proof     Single run: start a deterministic postgres+psql pod and print verdicts.
  proof2    Two fresh pods (same seed=1); compare EVENTS_MD5 to prove determinism.
  teardown  Remove any pg-det pods left by this script (does NOT touch containerd config).
  status    Show crictl version, runtime handlers, pg-det pods, postgres image.

Prerequisites (assumed already done — use cri-det-proof.sh setup to establish them):
  - /usr/local/bin/crictl installed and /etc/crictl.yaml written
  - containerd configured with the runsc-det runtime handler (grouping=true, seed=1)
  - CNI plugins installed
  - postgres:17-alpine imported into k8s.io namespace:
      docker pull postgres:17-alpine
      docker save postgres:17-alpine | sudo ctr -n k8s.io images import -

Example:
  sudo bash cri-postgres-proof.sh proof
  sudo bash cri-postgres-proof.sh proof2
EOF
}

CMD="${1:-}"
shift || true

case "${CMD}" in
    proof)    cmd_proof ;;
    proof2)   cmd_proof2 ;;
    teardown) cmd_teardown ;;
    status)   cmd_status ;;
    *)        usage ;;
esac

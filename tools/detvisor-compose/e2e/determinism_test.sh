#!/usr/bin/env bash
# Copyright 2024 The gVisor Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.
#
# e2e/determinism_test.sh — end-to-end determinism verification for the
# detvisor-compose networked example.
#
# WHY THIS TEST REQUIRES PRIVILEGED RUNSC (root):
#   runsc --rootless supports neither the multi-container create/start protocol
#   ("Rootless mode not supported with create") nor --network=sandbox (the
#   in-sandbox netstack that lets services reach each other via 127.0.0.1).
#   Multi-container networking therefore requires root-level runsc. This test
#   skips gracefully when that is not available.
#
# USAGE:
#   ./e2e/determinism_test.sh [--runsc PATH] [--binary PATH]
#
#   --runsc    Path to the runsc binary (default: DETVISOR_RUNSC env var,
#              then bazel-bin/runsc/runsc_/runsc, then 'runsc' on PATH)
#   --binary   Path to the detvisor-compose binary (default: build from repo
#              or DETVISOR_COMPOSE env var)
#
# ENV OVERRIDES:
#   DETVISOR_RUNSC           Path to runsc binary.
#   DETVISOR_COMPOSE         Path to detvisor-compose binary.
#   DETVISOR_E2E_SKIP_SEED2  Set to 1 to skip the second-seed variant run.

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/../../.." && pwd)"
SPEC="${SCRIPT_DIR}/../examples/net-echo.json"

# ---------------------------------------------------------------------------
# Argument parsing
# ---------------------------------------------------------------------------
RUNSC_PATH="${DETVISOR_RUNSC:-}"
COMPOSE_BIN="${DETVISOR_COMPOSE:-}"

while [[ $# -gt 0 ]]; do
  case "$1" in
    --runsc)   RUNSC_PATH="$2"; shift 2 ;;
    --binary)  COMPOSE_BIN="$2"; shift 2 ;;
    *)         echo "unknown flag: $1" >&2; exit 1 ;;
  esac
done

# ---------------------------------------------------------------------------
# Resolve binaries
# ---------------------------------------------------------------------------
resolve_runsc() {
  if [[ -n "${RUNSC_PATH}" ]]; then
    echo "${RUNSC_PATH}"
    return
  fi
  local candidate="${REPO_ROOT}/bazel-bin/runsc/runsc_/runsc"
  if [[ -x "${candidate}" ]]; then
    echo "${candidate}"
    return
  fi
  command -v runsc 2>/dev/null || echo "runsc"
}

resolve_compose() {
  if [[ -n "${COMPOSE_BIN}" ]]; then
    echo "${COMPOSE_BIN}"
    return
  fi
  local candidate="${REPO_ROOT}/bazel-bin/tools/detvisor-compose/detvisor-compose_/detvisor-compose"
  if [[ -x "${candidate}" ]]; then
    echo "${candidate}"
    return
  fi
  command -v detvisor-compose 2>/dev/null || echo "detvisor-compose"
}

RUNSC="$(resolve_runsc)"
COMPOSE="$(resolve_compose)"

# ---------------------------------------------------------------------------
# Privilege check — SKIP if not root or runsc not available
# ---------------------------------------------------------------------------
skip() {
  echo "SKIP: $*"
  exit 0  # exit 0 so CI treats this as a successful skip, not a failure
}

if [[ "$(id -u)" -ne 0 ]]; then
  skip "test requires root (privileged runsc). Run as root or with sudo."
fi

if ! [[ -x "${RUNSC}" ]]; then
  skip "runsc binary not found at '${RUNSC}'. Build with 'make runsc' or set DETVISOR_RUNSC."
fi

if ! [[ -x "${COMPOSE}" ]]; then
  skip "detvisor-compose binary not found at '${COMPOSE}'. Build with 'make build TARGETS=//tools/detvisor-compose' or set DETVISOR_COMPOSE."
fi

# Verify runsc can run as root (sanity check).
if ! "${RUNSC}" --version >/dev/null 2>&1; then
  skip "runsc at '${RUNSC}' does not appear functional."
fi

# ---------------------------------------------------------------------------
# Helper: require docker
# ---------------------------------------------------------------------------
if ! command -v docker >/dev/null 2>&1; then
  skip "docker not found; required to pull/export busybox image."
fi

# Pre-pull busybox so the test doesn't time out on the pull step.
echo "[e2e] pulling busybox:latest (required for net-echo.json)..."
docker pull busybox:latest

# ---------------------------------------------------------------------------
# Test (a): verify --runs 2 --seed 1 → PASS (identical digest + client output)
# ---------------------------------------------------------------------------
echo ""
echo "[e2e] === TEST: verify --runs 2 --seed 1 ==="
echo "[e2e] spec: ${SPEC}"

if "${COMPOSE}" verify \
    -f "${SPEC}" \
    --runs 2 \
    --seed 1 \
    --runsc "${RUNSC}" \
    --privileged; then
  echo "[e2e] TEST (a): PASS — two runs with seed=1 are deterministically identical"
else
  echo "[e2e] TEST (a): FAIL — verify reported a mismatch (or run error)" >&2
  exit 1
fi

# ---------------------------------------------------------------------------
# Test (b): verify --runs 2 --seed 42 → still terminates and PASSes
# This demonstrates a different seed also terminates deterministically.
# ---------------------------------------------------------------------------
if [[ "${DETVISOR_E2E_SKIP_SEED2:-0}" != "1" ]]; then
  echo ""
  echo "[e2e] === TEST (b): verify --runs 2 --seed 42 (different seed, also deterministic) ==="
  if "${COMPOSE}" verify \
      -f "${SPEC}" \
      --runs 2 \
      --seed 42 \
      --runsc "${RUNSC}" \
      --privileged; then
    echo "[e2e] TEST (b): PASS — seed=42 is also deterministic (may differ from seed=1)"
  else
    echo "[e2e] TEST (b): FAIL — verify with seed=42 failed" >&2
    exit 1
  fi
else
  echo "[e2e] TEST (b): SKIPPED (DETVISOR_E2E_SKIP_SEED2=1)"
fi

echo ""
echo "[e2e] ALL TESTS PASSED"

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
# run-timewarp-demo.sh — DetVisor time-warp + determinism demo.
#
# Spins up a 2-service compose (a real PostgreSQL server + a psql client) in ONE
# shared deterministic gVisor sandbox, TWICE with the same seed, and shows:
#
#   (a) TIME-WARP: the client runs `SELECT pg_sleep(86400)` (sleep 1 DAY of
#       virtual DB time). The DB's now() advances by exactly one day while only
#       ~1-2 seconds of REAL wall-clock time elapse. Virtual time is decoupled
#       from real time.
#
#   (b) DETERMINISM: the two same-seed runs produce byte-identical client output
#       (now() before/after, gen_random_uuid(), random()).
#
# The client reaches the db at 127.0.0.1:5432 because both services share the
# sandbox's single deterministic in-sandbox netstack (--network=sandbox).
#
# REQUIREMENTS:
#   * root (privileged runsc): rootless runsc supports neither multi-container
#     create/start nor --network=sandbox. The script re-execs itself via sudo.
#   * docker: pulls/exports the postgres:17-alpine image filesystem.
#   * a deterministic-mode runsc binary (built via `make runsc`).
#   * python3: used for floating-point arithmetic (bc is not assumed present).

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# Repo root is three levels up: tools/detvisor-compose/examples -> repo root.
REPO_ROOT="$(cd "${SCRIPT_DIR}/../../.." && pwd)"
SPEC="${SCRIPT_DIR}/timewarp-compose.json"
SEED="${SEED:-1}"
IMAGE="postgres:17-alpine"

# Re-exec under sudo if not already root. Privileged runsc needs real root.
if [[ "${EUID}" -ne 0 ]]; then
  echo "[demo] not root; re-executing under sudo (privileged runsc requires root)..." >&2
  exec sudo -E "${BASH_SOURCE[0]}" "$@"
fi

# Locate the detvisor-compose binary. Prefer the bazel output, else PATH.
COMPOSE_BIN="${DETVISOR_COMPOSE:-}"
if [[ -z "${COMPOSE_BIN}" ]]; then
  cand="${REPO_ROOT}/bazel-bin/tools/detvisor-compose/detvisor-compose_/detvisor-compose"
  if [[ -x "${cand}" ]]; then
    COMPOSE_BIN="${cand}"
  elif command -v detvisor-compose >/dev/null 2>&1; then
    COMPOSE_BIN="$(command -v detvisor-compose)"
  else
    echo "[demo] ERROR: detvisor-compose binary not found." >&2
    echo "       Build it with: make build TARGETS=//tools/detvisor-compose/..." >&2
    echo "       Or set DETVISOR_COMPOSE=/path/to/detvisor-compose." >&2
    exit 1
  fi
fi

# Locate the runsc binary (must be the DetVisor build with --deterministic).
RUNSC_BIN="${DETVISOR_RUNSC:-}"
if [[ -z "${RUNSC_BIN}" ]]; then
  cand="${REPO_ROOT}/bazel-bin/runsc/runsc_/runsc"
  if [[ -x "${cand}" ]]; then
    RUNSC_BIN="${cand}"
  elif command -v runsc >/dev/null 2>&1; then
    RUNSC_BIN="$(command -v runsc)"
  else
    echo "[demo] ERROR: runsc binary not found." >&2
    echo "       Build it with: make runsc (binary at bazel-bin/runsc/runsc_/runsc)." >&2
    echo "       Or set DETVISOR_RUNSC=/path/to/runsc." >&2
    exit 1
  fi
fi

if ! command -v python3 >/dev/null 2>&1; then
  echo "[demo] ERROR: python3 is required (used for real-elapsed arithmetic)." >&2
  exit 1
fi

echo "[demo] compose binary : ${COMPOSE_BIN}"
echo "[demo] runsc binary   : ${RUNSC_BIN}"
echo "[demo] spec           : ${SPEC}"
echo "[demo] seed           : ${SEED}"
echo "[demo] image          : ${IMAGE} (pulled/exported by docker on first run)"
echo

# Pre-pull the image once so its (slow) network fetch is not counted in the
# per-run REAL elapsed time we report for the time-warp.
echo "[demo] pre-pulling ${IMAGE} ..."
docker pull "${IMAGE}" >/dev/null 2>&1 || {
  echo "[demo] WARNING: docker pull failed; continuing (image may be cached)." >&2
}

# now_s prints the current wall-clock time as a float in seconds (epoch).
now_s() { date +%s.%N; }

# elapsed computes (b - a) to 3 decimals using python3 (bc is not assumed).
elapsed() { python3 -c "import sys; print('%.3f' % (float(sys.argv[2]) - float(sys.argv[1])))" "$1" "$2"; }

# run_once runs the compose once and writes the client's stdout lines to $2.
# It prints the REAL elapsed seconds (float) on stdout. The combined
# orchestrator output is teed to $3 for debugging.
run_once() {
  local idx="$1" client_out="$2" full_log="$3"
  local workdir
  workdir="$(mktemp -d "/tmp/detvisor-timewarp-run${idx}.XXXXXX")"

  local t0 t1
  t0="$(now_s)"
  # --abort-on-exit makes `up` return as soon as the FIRST service exits and
  # tear down the rest. The client is the "job": it exits after DEMO-DONE, which
  # triggers teardown of the never-exiting db (root). Without it, `up` would hang
  # forever waiting on the foreground postgres server.
  #
  # `up` streams each service's stdout/stderr live, line-by-line, prefixed with
  # e.g. "[client/stdout] ". We tee that combined stream to ${full_log} so we can
  # parse the client's payload afterwards without blocking on the stream.
  "${COMPOSE_BIN}" up \
    --privileged \
    --abort-on-exit \
    --runsc "${RUNSC_BIN}" \
    --seed "${SEED}" \
    --workdir "${workdir}" \
    -f "${SPEC}" >"${full_log}" 2>&1 || {
      echo "[demo] ERROR: run ${idx} failed; full log below:" >&2
      cat "${full_log}" >&2
      rm -rf "${workdir}"
      return 1
    }
  t1="$(now_s)"

  # The orchestrator prefixes the client's stdout lines with "[client/stdout] ".
  # Extract just the client payload (strip the prefix), preserving order.
  grep -E '^\[client/stdout\] ' "${full_log}" | sed -E 's/^\[client\/stdout\] //' >"${client_out}" || true

  rm -rf "${workdir}"
  elapsed "${t0}" "${t1}"
}

RUN1_OUT="$(mktemp)"; RUN2_OUT="$(mktemp)"
RUN1_LOG="$(mktemp)"; RUN2_LOG="$(mktemp)"
cleanup() { rm -f "${RUN1_OUT}" "${RUN2_OUT}" "${RUN1_LOG}" "${RUN2_LOG}"; }
trap cleanup EXIT

echo "[demo] === RUN 1 (seed=${SEED}) ==="
REAL1="$(run_once 1 "${RUN1_OUT}" "${RUN1_LOG}")"
echo "[demo] === RUN 2 (seed=${SEED}) ==="
REAL2="$(run_once 2 "${RUN2_OUT}" "${RUN2_LOG}")"

# Pull a value out of a captured client output by its KEY= prefix.
field() { grep -E "^$2=" "$1" | head -n1 | sed -E "s/^$2=//"; }

BEFORE="$(field "${RUN1_OUT}" BEFORE)"
AFTER="$(field "${RUN1_OUT}" AFTER)"
UUID="$(field "${RUN1_OUT}" UUID)"
RAND="$(field "${RUN1_OUT}" RAND)"

if [[ -z "${BEFORE}" || -z "${AFTER}" ]]; then
  echo "[demo] ERROR: could not parse BEFORE/AFTER from client output." >&2
  echo "----- run 1 client output -----" >&2
  cat "${RUN1_OUT}" >&2
  echo "----- run 1 full log (tail) -----" >&2
  tail -n 40 "${RUN1_LOG}" >&2
  exit 1
fi

# Virtual-time delta in seconds, computed by python3 from the two timestamps.
# Postgres now() prints e.g. "2024-01-01 00:00:00.123456+00".
VDELTA_S="$(python3 - "${BEFORE}" "${AFTER}" <<'PY'
import sys, datetime
def parse(s):
    s = s.strip()
    # Normalise "+00" -> "+0000" for %z.
    if len(s) >= 3 and s[-3] in "+-" and s[-2:].isdigit():
        s = s + "00"
    for fmt in ("%Y-%m-%d %H:%M:%S.%f%z", "%Y-%m-%d %H:%M:%S%z",
                "%Y-%m-%d %H:%M:%S.%f", "%Y-%m-%d %H:%M:%S"):
        try:
            return datetime.datetime.strptime(s, fmt)
        except ValueError:
            continue
    raise SystemExit("unparseable timestamp: %r" % s)
b, a = parse(sys.argv[1]), parse(sys.argv[2])
print("%.0f" % (a - b).total_seconds())
PY
)"
VDELTA_H="$(python3 -c "print('%.2f' % (${VDELTA_S}/3600.0))")"
VDELTA_D="$(python3 -c "print('%.4f' % (${VDELTA_S}/86400.0))")"

# Determinism: the two same-seed client outputs must be byte-identical.
if diff -q "${RUN1_OUT}" "${RUN2_OUT}" >/dev/null 2>&1; then
  DET="YES"
else
  DET="NO"
fi

# Average real elapsed across the two runs (just for the headline).
REAL_AVG="$(python3 -c "print('%.3f' % ((${REAL1}+${REAL2})/2.0))")"

echo
echo "==================== DetVisor time-warp demo ===================="
echo "  Run 1 client output:"
sed 's/^/    /' "${RUN1_OUT}"
echo
echo "  now() BEFORE pg_sleep : ${BEFORE}"
echo "  now() AFTER  pg_sleep : ${AFTER}"
echo "  gen_random_uuid()     : ${UUID}"
echo "  random()              : ${RAND}"
echo
echo "  VIRTUAL DB time advanced : ${VDELTA_S} s  (= ${VDELTA_H} h = ${VDELTA_D} days)"
echo "  REAL wall-clock elapsed  : run1=${REAL1}s  run2=${REAL2}s  (avg ${REAL_AVG}s)"
echo "  Determinism (run1 == run2 client output): ${DET}"
echo "-----------------------------------------------------------------"
printf "  HEADLINE: ~%s of virtual DB time in ~%s real seconds; deterministic: %s\n" \
  "${VDELTA_D} day(s)" "${REAL_AVG}" "${DET}"
echo "================================================================="

# Exit non-zero if determinism failed or no virtual time passed.
if [[ "${DET}" != "YES" ]]; then
  echo "[demo] FAIL: runs were not identical." >&2
  echo "----- run 1 -----" >&2; cat "${RUN1_OUT}" >&2
  echo "----- run 2 -----" >&2; cat "${RUN2_OUT}" >&2
  exit 1
fi
if [[ "${VDELTA_S}" -lt 86000 ]]; then
  echo "[demo] FAIL: virtual time did not advance ~1 day (got ${VDELTA_S}s)." >&2
  exit 1
fi

echo "[demo] PASS"

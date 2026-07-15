#!/usr/bin/env bash
# golden-state-local.sh — prove DetVisor determinism with a real postgres workload.
#
# Runs a single postgres container TWICE with the same seed. The client does a
# pile of normally-nondeterministic work — gen_random_uuid(), random(), now(),
# clock_timestamp(), 100 inserts across a pg_sleep(86400) time-warp — then emits
# a canonical LOGICAL dump (md5 over ordered rows + sequence value + aggregates).
# The two dumps must be byte-identical => determinism proven.
#
# Communication is over the postgres UNIX socket (deterministic today). The TCP/
# netstack loopback path has a known determinism leak still being fixed, so this
# demo stays on the unix socket on purpose.
#
# Requires: docker (for the rootfs), and a runsc built with --deterministic
# support. No real root needed — uses `unshare -r` (the container's uid 70 is
# emulated by the sentry).
#
# Usage:  ./golden-state-local.sh [SEED]    (default seed 42)
set -euo pipefail

SEED="${1:-42}"
REPO="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
RUNSC="${DETVISOR_RUNSC:-$REPO/bazel-bin/runsc/runsc_/runsc}"
IMAGE="postgres:17-alpine"
WORK="$(mktemp -d /tmp/golden-state-XXXXXX)"
trap 'rm -rf "$WORK"' EXIT

[ -x "$RUNSC" ] || { echo "runsc not found at $RUNSC (set DETVISOR_RUNSC or run 'make runsc')"; exit 1; }

echo ">> extracting $IMAGE rootfs ..."
mkdir -p "$WORK/rootfs"
cid=$(docker create "$IMAGE" sh)
docker export "$cid" | tar -x --no-same-owner -C "$WORK/rootfs"
docker rm -f "$cid" >/dev/null

# The workload: init, start (unix socket only), rich nondeterministic inserts
# across a one-day time-warp, then a canonical logical-state dump.
WORKLOAD='initdb -D /tmp/pg -U postgres -A trust --no-sync >/tmp/i.log 2>&1 \
&& pg_ctl -D /tmp/pg -o "-c unix_socket_directories=/tmp -c fsync=off -c listen_addresses= -c autovacuum=off" -w start >/tmp/s.log 2>&1 \
&& P="psql -h /tmp -U postgres -tAqX" \
&& $P -c "CREATE TABLE events (id serial primary key, u uuid, r double precision, t timestamptz, ct timestamptz)" >/dev/null \
&& $P -c "INSERT INTO events (u,r,t,ct) SELECT gen_random_uuid(), random(), now(), clock_timestamp() FROM generate_series(1,50)" >/dev/null \
&& $P -c "SELECT pg_sleep(86400)" >/dev/null \
&& $P -c "INSERT INTO events (u,r,t,ct) SELECT gen_random_uuid(), random(), now(), clock_timestamp() FROM generate_series(1,50)" >/dev/null \
&& echo "=== CANONICAL DUMP BEGIN ===" \
&& echo -n "EVENTS_MD5: "  && $P -c "SELECT md5(string_agg(events::text, chr(10) ORDER BY id)) FROM events" \
&& echo -n "SEQ_LAST: "    && $P -c "SELECT last_value FROM events_id_seq" \
&& echo    "STATS:"        && $P -c "SELECT count(*), round(sum(r)::numeric,6), min(t), max(t) FROM events" \
&& echo "=== CANONICAL DUMP END ==="'

WORKLOAD="$WORKLOAD" ROOTFS="rootfs" python3 - "$WORK/config.json" <<'PY'
import json, os, sys
cfg = {
  "ociVersion": "1.0.0",
  "process": {
    "terminal": False,
    "user": {"uid": 70, "gid": 70},
    "args": ["sh", "-c", os.environ["WORKLOAD"]],
    "env": [
      "PATH=/usr/local/bin:/usr/local/sbin:/usr/sbin:/usr/bin:/sbin:/bin",
      "PGDATA=/tmp/pg",
      "LANG=en_US.utf8"
    ],
    "cwd": "/tmp",
    "noNewPrivileges": True
  },
  "root": {"path": os.environ["ROOTFS"], "readonly": False},
  "hostname": "pg",
  "mounts": [
    {"destination": "/proc", "type": "proc", "source": "proc"},
    {"destination": "/dev", "type": "tmpfs", "source": "tmpfs", "options": ["nosuid", "mode=755", "size=65536k"]},
    {"destination": "/tmp", "type": "tmpfs", "source": "tmpfs", "options": ["nosuid", "mode=1777"]}
  ],
  "linux": {"namespaces": [{"type": "pid"}, {"type": "ipc"}, {"type": "uts"}, {"type": "mount"}, {"type": "network"}]},
  "annotations": {}
}
json.dump(cfg, open(sys.argv[1], "w"), indent=2)
PY
python3 -c "import json; json.load(open('$WORK/config.json'))" && echo CONFIG_OK

run_once () {  # $1 = tag
  rm -rf "$WORK/.runsc-$1"
  timeout 240 unshare -r "$RUNSC" --network=none --ignore-cgroups --rootless=false \
    --root="$WORK/.runsc-$1" --deterministic --seed="$SEED" \
    run --bundle="$WORK" "pg$1" 2>&1 \
    | sed -n '/CANONICAL DUMP BEGIN/,/CANONICAL DUMP END/p'
}

echo ">> RUN A (seed $SEED) ..."; run_once A | tee "$WORK/A.txt"
echo ">> RUN B (seed $SEED) ..."; run_once B | tee "$WORK/B.txt"
echo
if diff -u "$WORK/A.txt" "$WORK/B.txt" >/dev/null; then
  echo "RESULT: ✓ byte-identical canonical state across two same-seed runs — DETERMINISM PROVEN"
else
  echo "RESULT: ✗ runs differ:"; diff -u "$WORK/A.txt" "$WORK/B.txt"
  exit 1
fi

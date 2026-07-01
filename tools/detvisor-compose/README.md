# detvisor-compose

`detvisor-compose` is a multi-container orchestrator for [DetVisor](../../DETVISOR_PROGRESS.md)
— the deterministic simulation tester built on gVisor. It translates a
JSON compose-style spec into **one shared gVisor sandbox** in which all
services run under the same sentry kernel, the same deterministic scheduler,
the same virtual clock, and the same in-sandbox netstack.

The key property: given the same seed, every run produces bit-identical output
and an identical **determinism digest** (a rolling hash over all scheduler
grant decisions). `detvisor-compose verify` checks this automatically.

## Requirements

- **Docker** — used to pull and export image filesystems.
- **runsc** — the gVisor sandbox runtime. Build with `make runsc` from the
  repo root; the binary lands at `bazel-bin/runsc/runsc_/runsc`.
- **Multi-container / networked specs** additionally require **privileged
  (root) runsc** — see the [Privileged runsc requirement](#privileged-runsc-requirement) section.

## Build

```
make build TARGETS=//tools/detvisor-compose/...
```

The binary is at `bazel-bin/tools/detvisor-compose/detvisor-compose_/detvisor-compose`.

## Install on PATH (no make required after first build)

`tools/detvisor-compose/install.sh` builds the binary (if needed) and installs
a small wrapper named **`detvisor`** into `~/.local/bin`:

```bash
bash tools/detvisor-compose/install.sh   # run from repo root
```

The wrapper bakes the absolute paths to the built binary and runsc directly
into its body, so it works under `sudo` even when `sudo` resets `PATH`/`HOME`.

**Uninstall:**

```bash
rm ~/.local/bin/detvisor
```

**Usage after install:**

```bash
# Single-service (no root needed):
detvisor up -f tools/detvisor-compose/sample.json

# Multi-container / networked (requires root + privileged runsc):
sudo detvisor up --privileged -f tools/detvisor-compose/examples/net-echo.json

# Check running containers:
detvisor ps -f <spec.json> --workdir <workdir>
```

If `~/.local/bin` is not yet on your `PATH`, the install script prints the
exact line to add to your shell RC (`~/.bashrc` or `~/.zshrc`). It does **not**
edit your RC files automatically.

## Spec format

The spec is a JSON file at the top level. Fields:

| Field      | Type            | Description                                      |
|------------|-----------------|--------------------------------------------------|
| `seed`     | uint64          | Determinism seed for the whole sandbox.           |
| `services` | array of Service | Services to run, in declare-then-use order.      |

**Service fields:**

| Field        | Type              | Description                                                 |
|--------------|-------------------|-------------------------------------------------------------|
| `name`       | string (required) | Unique identifier; used as the OCI container ID.            |
| `image`      | string (required) | Docker image reference; pulled and exported automatically.  |
| `command`    | []string          | Overrides the image's entrypoint+cmd. Optional.             |
| `env`        | map[string]string | Additional environment variables (merged with image env).   |
| `user`       | string            | `"uid"` or `"uid:gid"`. Overrides the image default.       |
| `depends_on` | []string          | Service names that must start before this one.              |
| `volumes`    | []string          | `"host:container"` bind-mounts. Optional.                   |

### Minimal single-service example

```json
{
  "seed": 20240101,
  "services": [
    {
      "name": "worker",
      "image": "busybox:latest",
      "command": ["sh", "-c", "echo hello; date -u"]
    }
  ]
}
```

### Multi-service example (`sample.json`)

```json
{
  "seed": 20240101,
  "services": [
    {
      "name": "db",
      "image": "postgres:17-alpine",
      "command": ["sh", "-c", "initdb -D /tmp/pg -U postgres -A trust --no-sync && ..."],
      "env": {"PGDATA": "/tmp/pg"},
      "user": "70:70",
      "depends_on": []
    },
    {
      "name": "observer",
      "image": "busybox:latest",
      "command": ["sh", "-c", "sleep 2 && date -u && echo 'observer: done'"],
      "depends_on": ["db"]
    }
  ]
}
```

### Networked 2-service example (`examples/net-echo.json`)

```json
{
  "seed": 1,
  "services": [
    {
      "name": "server",
      "image": "busybox:latest",
      "command": ["sh", "-c", "while true; do echo 'DETVISOR-ECHO-RESPONSE' | nc -l -p 5000; done"],
      "depends_on": []
    },
    {
      "name": "client",
      "image": "busybox:latest",
      "command": ["sh", "-c", "i=0; while [ $i -lt 20 ]; do resp=$(nc -w 1 127.0.0.1 5000 2>/dev/null </dev/null); if [ -n \"$resp\" ]; then echo \"client received: $resp\"; exit 0; fi; i=$((i+1)); sleep 0.3; done; echo 'client: no response after retries'; exit 1"],
      "depends_on": ["server"]
    }
  ]
}
```

Both services share the sandbox's in-sandbox netstack, so `127.0.0.1` on the
client reaches the server. The client uses a retry loop (up to 6 seconds total)
because the server container may take a moment to start listening.

**Image requirements:** both services use `busybox:latest`, which must be
pre-pulled (`docker pull busybox:latest`) or will be pulled automatically.

**Busybox `nc` notes:**

- `nc -l -p 5000` listens once on port 5000 then exits; the server wraps it
  in `while true` to accept multiple connections.
- `nc -w 1 127.0.0.1 5000` connects with a 1-second timeout.
- Some busybox builds use `nc -l -p` while others use `nc -l PORT` — the
  `-p` variant is more portable across Alpine-based busybox builds.
- The `-e` (exec) flag is not available in all busybox `nc` builds and is
  intentionally avoided here.

## Time-warp demo

The flagship demo shows the two headline DetVisor properties at once, using a
**real PostgreSQL server** and a **psql client** in one shared sandbox:

1. **Time-warp** — the client runs `SELECT pg_sleep(86400)` (sleep one DAY of
   virtual DB time). The DB's `now()` advances by exactly one day while only
   ~1–2 seconds of **real** wall-clock time elapse. The virtual clock is
   decoupled from real time: blocking on a timer advances virtual time to the
   timer's deadline instantly (discrete-event simulation), so an arbitrarily
   long DB sleep costs ~0 real time.
2. **Determinism** — two same-seed runs produce byte-identical client output
   (`now()` before/after, `gen_random_uuid()`, `random()`).

The spec is [`examples/timewarp-compose.json`](examples/timewarp-compose.json)
(seed `1`). The `db` service is the long-running **root** (it `exec`s `postgres`
in the foreground so the sandbox stays alive); the `client` service `depends_on`
`db`, so `db` topologically sorts first and becomes the sandbox root. The client
connects to the db at **`127.0.0.1:5432`** — this works because both services
share the sandbox's single deterministic in-sandbox netstack
(`--network=sandbox`).

**Image / seed requirements:** both services use `postgres:17-alpine` (pulled
automatically by docker on first run), and the seed must be fixed (here, `1`)
for determinism.

### Run it (one command)

```
sudo tools/detvisor-compose/examples/run-timewarp-demo.sh
```

The script re-execs itself under `sudo` if needed, locates the
`detvisor-compose` and `runsc` binaries (override with `DETVISOR_COMPOSE` /
`DETVISOR_RUNSC`), pre-pulls the image, runs the compose **twice** with the same
seed, measures real elapsed with `date`+`python3` (not `bc`, which is absent on
alpine), compares the two runs, and prints a report. The seed is overridable
via the `SEED` env var.

Equivalently, to run it once by hand:

```
sudo detvisor-compose up --privileged -f tools/detvisor-compose/examples/timewarp-compose.json
```

### Expected output

```
==================== DetVisor time-warp demo ====================
  Run 1 client output:
    BEFORE=2024-01-01 00:00:00.xxxxxx+00
    UUID=<deterministic uuid>
    RAND=<deterministic float>
    AFTER=2024-01-02 00:00:00.xxxxxx+00
    DEMO-DONE

  now() BEFORE pg_sleep : 2024-01-01 00:00:00.xxxxxx+00
  now() AFTER  pg_sleep : 2024-01-02 00:00:00.xxxxxx+00
  ...
  VIRTUAL DB time advanced : 86400 s  (= 24.00 h = 1.0000 days)
  REAL wall-clock elapsed  : run1=1.3s  run2=1.3s  (avg 1.300s)
  Determinism (run1 == run2 client output): YES
-----------------------------------------------------------------
  HEADLINE: ~1.0000 day(s) of virtual DB time in ~1.300 real seconds; deterministic: YES
=================================================================
[demo] PASS
```

### Why this requires privileged runsc

This is a multi-container, networked spec, so it requires **privileged (root)
runsc** — see [Privileged runsc requirement](#privileged-runsc-requirement)
below. Running `up` on a multi-service spec **without** `--privileged` fails
fast with a clear error directing you to re-run as root with `--privileged`.

## Commands

### `up`

```
detvisor-compose up -f <spec.json> [--seed N] [--runsc PATH] [--workdir DIR] [--privileged]
```

Builds OCI bundles from Docker images and launches all services in a single
shared deterministic gVisor sandbox. Blocks until all services exit or until
`SIGINT`/`SIGTERM` is received.

The first service (after topological sorting by `depends_on`) becomes the
sandbox root; remaining services join as sub-containers sharing the same
kernel.

**Signal handling:** `SIGINT` (Ctrl-C) or `SIGTERM` triggers a **clean
teardown**: every launched container is force-deleted in reverse order
(sub-containers before root) before the process exits. A second Ctrl-C while
teardown is in progress hard-exits immediately so the user is never stuck. The
old behaviour (printing "run `down` to clean up" and leaving the sandbox alive
and pegging CPU) is gone.

**`--privileged`** (default `false`): use privileged (non-rootless) runsc with
`--network=sandbox` so all services share the deterministic in-sandbox netstack.
Required for any multi-container or networked spec, and must be run as root.
Without it, only a single-service spec is supported (rootless,
`--network=none`); a multi-service `up` without `--privileged` errors out early.

### `down`

```
detvisor-compose down -f <spec.json> --workdir DIR [--runsc PATH]
```

Force-deletes all containers and removes the work directory. Requires the same
`--workdir` used during `up`.

### `ps`

```
detvisor-compose ps -f <spec.json> --workdir DIR [--runsc PATH]
```

Lists each service's container ID and runsc status by querying the runsc state
directory. Useful for checking whether a sandbox is still running (e.g. after
a Ctrl-C or a crash). The container IDs are the `dvcXXXXXXXX` tokens derived
from service names via `containerID(name)`.

Example output:

```
SERVICE               CONTAINER-ID    STATUS
-------               ------------    ------
db                    dvc1a2b3c4d     running
client                dvc9f8e7d6c     stopped
```

Services whose container ID is not found in the runsc state directory show
`not found` (the sandbox exited cleanly, or `--workdir` does not match).

### `verify`

```
detvisor-compose verify -f <spec.json> [--runs N] [--seed S] [--runsc PATH] [--privileged]
```

Runs the spec `N` times (default: 2), each in a fresh temporary work directory
with runsc debug-logging enabled (`--debug --debug-log=<workdir>/logs/`). After
each run, it:

1. Parses the `DetVisor: determinism digest=0x<hex> steps=<n>` line from the
   debug log files (emitted by runsc at sandbox exit in `--deterministic` mode).
2. Captures each service's stdout.

Then it asserts two invariants across all N runs:

- **(a) Identical digest+steps** — same scheduler decisions, same seed → same
  digest. Mismatch means nondeterminism crept in.
- **(b) Identical per-service stdout** — byte-identical output across runs.

It prints a clear PASS/FAIL report:

```
detvisor-compose verify — determinism report
------------------------------------------------------------
  run 1: digest=0x9c2e0a8fbe7144b8 steps=735  workdir=/tmp/detvisor-verify-run1-12345
  run 2: digest=0x9c2e0a8fbe7144b8 steps=735  workdir=/tmp/detvisor-verify-run2-12346
------------------------------------------------------------
PASS — all runs are deterministically identical
```

On mismatch it prints `FAIL`, shows what differed, and exits non-zero.

**Flags:**

| Flag          | Default | Description                                                  |
|---------------|---------|--------------------------------------------------------------|
| `--runs`      | 2       | Number of runs to execute and compare.                       |
| `--seed`      | 0       | Seed override (0 means use spec's seed).                     |
| `--privileged`| false   | Use privileged runsc with `--network=sandbox`. Required for  |
|               |         | multi-container / networked specs (see below).               |

## Privileged runsc requirement

Multi-container sandboxes with the shared in-sandbox netstack **require root
(privileged) runsc**. This is a runsc limitation, not a DetVisor bug.

Two specific rootless limitations apply:

1. **Multi-container protocol**: `runsc --rootless create` fails with:
   ```
   Rootless mode not supported with create
   ```
   The multi-container OCI protocol (`create` / `start` / `delete` per
   container) is only supported in privileged mode.

2. **Shared netstack**: `runsc --rootless --network=sandbox` fails with:
   ```
   sandbox network isn't supported with --rootless, use --network=none or --network=host
   ```
   The in-sandbox netstack (which lets all services share `127.0.0.1`) requires
   privileged runsc. With `--network=none`, services run in isolated network
   namespaces and cannot reach each other.

**Single-service determinism** (no `create`/`start`, `--network=none`) works
fine in rootless mode and is fully validated (see `DETVISOR_PROGRESS.md`).

To run multi-container or networked specs: run `detvisor-compose` as root with
`--privileged`:

```
sudo detvisor-compose verify -f examples/net-echo.json --runs 2 --seed 1 --privileged
```

## E2E test

`e2e/determinism_test.sh` is a bash script that:

1. Checks for root + a working runsc + docker; **skips** with a clear message
   if unavailable (exit 0, not failure).
2. Runs `detvisor-compose verify -f examples/net-echo.json --runs 2 --seed 1`
   and asserts PASS.
3. Optionally runs with `--seed 42` to confirm a different seed also terminates
   deterministically (skip with `DETVISOR_E2E_SKIP_SEED2=1`).

`e2e/determinism_test.go` is a `go test` wrapper that skips unless
`DETVISOR_E2E_PRIVILEGED=1` is set, then shells out to the bash script. This
makes it an inert (no-op) entry in the normal test suite that can be activated
in a privileged environment.

```
# Run the e2e test (as root, with privileged runsc available):
DETVISOR_E2E_PRIVILEGED=1 bazel test //tools/detvisor-compose/e2e:e2e_test

# Or directly:
sudo bash tools/detvisor-compose/e2e/determinism_test.sh
```

The Bazel target is tagged `manual` so it is excluded from `bazel test //...`
wildcard runs in CI.

## Determinism invariants checked by `verify`

| Invariant         | What it checks                                                  |
|-------------------|-----------------------------------------------------------------|
| `digest` identity | All N runs produce the identical FNV-1a rolling hash over every scheduler grant decision (same seed → same decision sequence). |
| `steps` identity  | The number of scheduler grants is identical across runs.       |
| stdout identity   | Each service's stdout is byte-identical across all N runs.     |

A mismatch in digest or steps indicates nondeterminism in the scheduler
(e.g. a goroutine race, host-time read, or unsealed I/O that was missed). A
mismatch in stdout indicates observable nondeterminism in the workload output.

## Unit tests

The pure-logic functions (`ParseDigestLine`, `CompareRuns`, `ScanDebugLogDir`)
are tested in `verify/verify_test.go` without docker/runsc:

```
bazel test //tools/detvisor-compose/verify:verify_test
```

Existing spec and bundle unit tests:

```
bazel test //tools/detvisor-compose/spec:spec_test
bazel test //tools/detvisor-compose/bundle:bundle_test
```

Build and test everything:

```
make build TARGETS=//tools/detvisor-compose/...
make test TARGETS=//tools/detvisor-compose/...
```

(The e2e target is tagged `manual` and excluded from the wildcard.)

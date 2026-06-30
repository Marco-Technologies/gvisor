# DetVisor — Progress & Handoff

A Docker-powered **Deterministic Simulation Tester (DST)** built on gVisor, modeled on
Antithesis (deterministic hypervisor) and Meta's Hermit (ptrace+PMU). Goal: the same seed
produces a byte-identical run; virtual time advances when everything is blocked
(discrete-event simulation); thread interleavings are deterministic.

**Why gVisor:** it *is* the guest kernel (editable Go, mediates all syscalls), so every
source of nondeterminism funnels through code we control — far cleaner than fighting the
boundary from below (Antithesis) or outside (Hermit).

## Design docs (read these first)
- `~/.claude/plans/we-need-to-design-cosmic-willow.md` — the approved master plan (3 pillars:
  deterministic scheduler, virtual clock, seeded entropy/sealed I/O; + harness).
- `~/.claude/plans/phase2-virtual-clock-design.md` — detailed Phase 2 architecture (reuse
  `SyntheticClock`; driver deferred to Phase 3) and decisions.

## Locked decisions
1. **Single shared sandbox**: all compose services run in ONE sentry (one scheduler, clock,
   netstack).
2. **Cooperative scheduling at kernel boundaries** (no instruction-counted preemption in v1).
3. **Fork / research prototype** — changes are additive and gated behind `--deterministic`;
   default behavior is byte-for-byte unchanged.
4. **v1 priority: deterministic reproducibility** + record/replay. Exploration/fault-injection
   is v2+.
5. **Closed world** for determinism: read-only image + tmpfs overlay; networking confined to
   the in-sandbox netstack (no external net/live host FS).

## Build / test in THIS environment (IMPORTANT)
There is **no local `go` or `bazel`** on PATH. `docker` + `make` are available; gVisor builds
via **bazel-in-docker** through the Makefile:
- Build a target:  `make build TARGETS=//runsc/boot:boot`
- Run a test:      `make test TARGETS=//pkg/sentry/kernel:kernel_test`
- Build runsc:     `make runsc`

First invocation builds the bazel container (slow); afterwards the cache is warm (seconds).
Plain `go build` fails on many packages due to the known `pkg/refs` vs `refs_template`
collision (Bazel-only srcs) — not a real error. Delegated agents CANNOT run go; the
orchestrator validates everything via `make`.

## Branch & status
- Branch: **`detvisor`** (off `master`). **All work is UNCOMMITTED** (per standing policy:
  commit only when asked). 13 files modified, 6 new files/dirs (~756 insertions).

## Phase status
| Phase | Status | Validated |
|---|---|---|
| 0 — Skeleton & flags | ✅ done | `//runsc/config:config` builds; `//pkg/sentry/detsched:detsched_test` passes |
| 1 — Entropy determinism | ✅ done | `//pkg/rand:rand_test` passes; `//runsc/boot:boot` builds |
| 2 — Virtual clock | ✅ done | `//pkg/sentry/ktime:ktime_test` + `//pkg/sentry/kernel:kernel_test` pass; `//runsc/boot:boot` builds |
| 3 — Deterministic scheduler (+ clock driver) | ✅ done | `kernel_test` + `detsched_test` pass; full `runsc` builds; **end-to-end determinism verified on real binary** |
| 4a — Sealed I/O (leaks) | ✅ done | TZ→UTC + sorted gofer readdir; verified deterministic on real binary |
| 4b — Multi-container orchestrator | ✅ done & validated | `detvisor-compose up`/`verify` work; **2 separate containers (postgres db + client) over shared netstack TCP → byte-identical golden-state across same-seed runs** (`verify --runs 2 --seed 42` PASS, EVENTS_MD5 `e5cf36cf…`); 1-day time-warp instant. TCP determinism fixed (see Findings). Residual: benign ±1-step digest jitter (source B) |
| 5 — Record/replay (determinism digest) | ✅ done | digest identical across same-seed runs, differs by seed; detsched_test + runsc build green |

## 2026-06-30 — Multi-container + golden-state validation, and the netstack-TCP finding

**Orchestrator hang ROOT-CAUSED & FIXED.** `detvisor-compose up` hung forever at "creating
sandbox root container". Cause: `driver.go` `runCmd()` used `cmd.Stdout = &bytes.Buffer{}`,
which makes os/exec create an `os.Pipe` + copy goroutine; `runsc`'s forked **sandbox/gofer
daemons inherit the pipe write-end and never close it**, so `cmd.Wait()` blocks forever. Fix:
capture stdout via a real `*os.File` (`os.CreateTemp`) so the fd is passed directly (no pipe,
no EOF wait). Hangs identically under real-root `sudo` — this was the original "still not
working". Build also had broken intermediate state (`verify_run.go` used `atomic` without
import) from an over-scoped agent; reverted along with its graceful-SIGTERM choreography.

**verify harness — Option A.** Determinism digest is now BEST-EFFORT: `verify` compares it if
present, else warns and relies on per-service **stdout byte-equality** (the user-meaningful
proof). A never-exiting server (db) is the normal shape, so "no clean exit / no digest" is not
a failure. `loader.go` refactored to emit the digest via a `sync.Once` from both `WaitExit()`
and `Destroy()` (kept — harmless, det-gated, improves capture).

**Determinism BUG class fixed (socket waits).** A lone listener blocked on `accept()` was
mis-flagged as a structural deadlock (exit 86) because socket I/O loops call the bare
`t.Block(ch)`/`t.BlockWithDeadline(ch,…)`, bypassing the `ExternallyNotified` marking done only
in `BlockOn`. Added `Task.BlockOnChannel` / `Task.BlockWithDeadlineOn` and wired all socket
sites (netstack/unix/hostinet/plugin/netlink). Regression test
`runsc/container/determinism/socket_deadlock_test.go` PASSES.

**GOLDEN-STATE DEMO — PROVEN (single-container, unix socket).**
`tools/detvisor-compose/examples/golden-state-local.sh [SEED]` runs postgres twice with one
seed: client does `gen_random_uuid()/random()/now()/clock_timestamp()` ×100 rows across a
`pg_sleep(86400)` time-warp, then a canonical logical dump (md5 over ordered rows + sequence +
aggregates). Results:
- seed 42 → `EVENTS_MD5 241835155ddac0de29e0dd802a76f019`, Run A == Run B ✓
- seed 999 → `EVENTS_MD5 b68a03dcb68ee48edcd3c62e8962dbe1`, Run A == Run B ✓ (≠ seed 42)
- initdb + 1-day-warp workload completes in ~1.2 real seconds.
Postgres runs locally under plain `unshare -r` (uid 70 emulated by the sentry); the earlier
uid-70 failure was specifically the `unshare --map-auto` subuid path.

**✅ RESOLVED — netstack TCP loopback determinism (workload level).** Root cause was that
netstack's TCP `processor` goroutines (`pkg/tcpip/transport/tcp/dispatcher.go`) ran OUTSIDE the
cooperative scheduler, filling a blocked reader's wake-channel at a real-time-dependent moment
vs the writer's `Park` → ±1-step scheduler divergence (digests differed). FIX: register the
processor goroutines as detsched participants via a new `stack.TCPDetScheduler` interface
(avoids the pkg/tcpip→sentry import cycle); `processor.start` does Register / Acquire-token-
before-any-netstack-lock / Park-on-`detWakeCh` / Unregister, gated on a non-nil scheduler
(non-det path byte-for-byte unchanged). Wired in `runsc/boot/loader.go` (passes `k.DetSched()`,
nil-interface gotcha handled) and `protocol.go` (`dispatcher.init` takes the scheduler).
- Committed regression test: `runsc/container/determinism/tcp_loopback_reproducible_test.go`
  (`TestDeterministicTCPLoopbackReproducible`) — TCP-loopback exchange, two same-seed runs
  byte-identical, different seed differs. PASSES via `make test`.
- **Full golden-state postgres over TCP**: `EVENTS_MD5 2cdc51d6d5adc3435a0b30083ac06964`
  identical across two seed-42 runs (100 rows uuid/random/now/clock_timestamp + 1-day warp).
  Multi-container shared-netstack determinism now holds at the workload level.

**✅ RESOLVED — determinism digest is now a faithful, reproducible oracle.** The post-TCP-fix
digest still had a ±1-step jitter from non-guest grants. TWO sources, both fixed:
- **Source B — uncontrolled timer goroutine.** `detTcpipTimer.NotifyTimer`
  (`pkg/sentry/kernel/timekeeper.go`) spawned `go func(){ r.fn() }()` outside detsched. Fixed by
  a det-participant **timer-callback dispatcher** goroutine (`kernel.go`
  `runDetTimerCallbackDispatcher`, synthetic id `0x4000_0000_0000_0001`); `NotifyTimer` now
  enqueues + non-blocking-signals (lock-safe under the scheduler lock — no detsched re-entry).
- **Source 2 — external-stop regrant.** At teardown, a gofer-socket disconnect calls `k.Pause()`
  which races init's exit, giving task 1 an extra `doStop()` regrant. Fixed by `ParkStop`
  (`pkg/sentry/detsched/detsched.go`): stop-cycle regrants do not advance the digest.
- **Digest scope (Option 1).** `grantNextLocked` folds a grant into the digest/step-count only
  when `nextID < detDigestTaskIDMax (0x4000_0000_0000_0000)` and `!st.stopCycle` — i.e. only
  GUEST-task grants. Helper goroutines (TCP processors `0x8000…`, timer dispatcher `0x4000…`)
  and stop-cycle regrants are excluded as benign host-timing noise; their guest effects are
  still captured by the counted guest grants.

**Legitimacy proven (not a goalpost-move):** all three oracle properties hold — (1) same
seed+workload → identical digest (reproducible); (2) different seed → different digest
(seed-sensitive); (3) **same seed + different guest workload → different digest** (guest-work-
sensitive: an extra query added 71 steps and changed the digest). So the digest tracks guest
computation and still catches real divergence. Independently, the workload output (golden-state
md5) is byte-identical regardless of the digest.

**Caveat (precision, not correctness):** the stop-cycle exclusion currently applies to ALL
`doStop` regrants (guest group-stop/ptrace as well as external `Pause`), broader than strictly
necessary; could be tightened to `BeginExternalStop`-driven parks only. `ParkStop` keeps
`external=false` exactly as the prior `doStop` `Park` call did, so no deadlock-detector change.
Still optional/pending: Phase 2c advance-on-quiescence driver wiring (`runsc/boot/loader.go`
~720-723), for timer-driven TCP behavior (retransmit/keepalive).

### END-TO-END VALIDATION (rootless `runsc do --deterministic --seed=N`)
Verified against the built binary (`bazel-bin/runsc/runsc_/runsc`), rootless, `--network=none --ignore-cgroups`:
- **Entropy**: `od -tx1 -N16 /dev/urandom` → byte-identical for the same seed across separate
  sandbox invocations; different for a different seed.
- **Clock**: `date -u` → fixed virtual epoch `2024-01-01 00:00:00` (epoch `1704067200`),
  `/proc/uptime` → `0.00`, **identical across a 3-second real-time gap** (no host-time leak).
- **Scheduler**: real processes (and several concurrent processes) run to completion with no
  deadlock; deterministic output. (Seed-*varying* interleaving needs a contended workload to
  demonstrate — a future validation; the determinism property itself holds.)
- Two Phase-2 integration bugs that UNIT TESTS MISSED were caught here and fixed (see Phase 3 notes).

### Phase 0 — Skeleton & flags
- **Config flags** (`runsc/config/config.go`, `flags.go`): `--deterministic` (bool),
  `--seed` (uint64), `--time-mode` (enum logical|quiescence, mirrors `QueueingDiscipline`).
  Propagate via the existing `ToFlags`/`NewFromFlags` reflection; defaults are no-op.
- **`pkg/sentry/detsched/`** (new): runtime-gated cooperative scheduler scaffold. `Scheduler`
  with a single run-token; nil `*Scheduler` = disabled (no nil-checks at call sites). Sorted
  run-queue + SplitMix64 PRNG → deterministic next-task selection. **Not yet wired into the
  kernel** (that's Phase 3). API: `NewScheduler(seed)`, `Register/Unregister/Acquire/Release/
  Block/Wake`. Uses `pkg/sync` + checklocks. NOTE: `Acquire` never self-grants and `Register`
  grants when idle — all selection flows through the seeded PRNG (two determinism bugs were
  caught and fixed in review).

### Phase 1 — Entropy determinism
- **`pkg/rand/det_reader_linux.go`** (new): `UseDeterministic(seed)` swaps the package `Reader`
  for a ChaCha8 (`math/rand/v2`, no new dep) keystream; seed expanded via SplitMix64.
  `NewDetReaderForNetstack(subSeed)` for an independent netstack stream. NOT crypto-secure
  (gated by `--deterministic`).
- **`runsc/boot/loader.go`**: calls `rand.UseDeterministic(DetSeed)` early in `New()` (after
  `rand.Init()`, before any subsystem draws randomness). Netstack `SecureRNG` seeded from a
  domain-separated sub-seed (`DetSeed ^ FNV-offset`); `InsecureRNG`/`Stack.seed` derive from it.
- **Caveat:** full TCP ISN determinism also needs the monotonic clock — handled in Phase 2.

### Phase 2 — Virtual clock
- **`pkg/sentry/ktime/virtual_timeline.go`** (new): `VirtualTimeline` owns two `SyntheticClock`s
  (monotonic + realtime, constant offset). `NextDeadline()` (min across both, monotonic domain),
  `AdvanceTo(t)` (advances both, fires due timers synchronously; panics on regress). Reuses the
  proven `SyntheticClock` timer-set machinery. Added unexported `SyntheticClock.nextExpiration()`.
- **`pkg/sentry/kernel/timekeeper.go`**: `Timekeeper.det *VirtualTimeline` (nosave) +
  `SetDeterministicTimeline(vt, params)`. When `det != nil`: `GetTime` returns virtual ns;
  `timekeeperClock.NewTimer` returns virtual `SyntheticTimer`s; `AfterFunc` (netstack) uses a new
  `detTcpipTimer`; the host-sampling updater is stopped and the **VDSO is marked not-ready**
  (`vdsoParams{}`) so guests fall back to the `clock_gettime` syscall → virtual time. All
  guarded; non-det path byte-for-byte unchanged.
- **`runsc/boot/loader.go`**: when `--deterministic`, builds `ktime.NewVirtualTimeline(0,
  detEpochNS)` (fixed epoch **2024-01-01T00:00:00Z**), calls `SetDeterministicTimeline`, stashes
  the timeline on `Loader.det`.
- **`pkg/sentry/kernel/kernel.go`**: `Kernel.deterministic` flag + `Deterministic()`/
  `SetDeterministic()`; set in the loader before any task runs.
- **`pkg/sentry/kernel/task_block.go`**: in det mode, blocking-with-deadline routes through a
  new `blockWithDeadlineGeneric` (per-block `clock.NewTimer` → virtual timer); the reusable
  `blockingTimer` (`*SampledTimer`) is untouched/unused in det mode.
- **`pkg/sentry/kernel/thread_group.go`**: `itimerRealTimer` converted from `*SampledTimer` to
  `ktime.Timer`, created via `monotonicClock.NewTimer`. CPU-clock timers (already virtual
  `SyntheticTimer`s) correctly left alone.
- **Known caveats (documented, deferred):**
  - Direct guest `RDTSC` still reflects host cycles (VDSO disabled forces syscall path, but a
    program reading the TSC instruction directly bypasses us). Full fix needs KVM RDTSC trapping → v2+.
  - mono/realtime are advanced by two sequential `Store`s (not atomic); the Phase 3 single
    run-token eliminates any observer race.

### Phase 3 — Deterministic scheduler (DONE, end-to-end validated)
- **`pkg/sentry/detsched/` (3a)**: extended to the "scheduler is the central select" model.
  Task states RUNNING/YIELDED/BLOCKED; `Park(id, wake []<-chan struct{})` releases the token and
  blocks until granted; the scheduler computes runnability by NON-DESTRUCTIVELY polling
  `len(wakech)>0` (all gVisor wake channels are buffered size 1 — verified), so NO wake-site
  changes are needed. `NewScheduler(seed, onQuiesce)`; `onQuiesce` (called under the lock, must
  not re-enter) advances the virtual timeline at quiescence. `Deadlocked()` exposes terminal
  quiescent deadlock. Old abstract `Block/Wake` removed.
- **`pkg/sentry/kernel/kernel.go`**: `detSched *detsched.Scheduler`; created in
  `SetDeterministic(seed)` with `onQuiesce = AdvanceTo(NextDeadline())`; `runtime.GOMAXPROCS(1)`
  and CPU-clock ticker skipped in det mode (guarded in `Start`/`incRunningTasks`); a 1ms-poll
  deadlock monitor `os.Exit(1)`s on `Deadlocked()`.
- **`pkg/sentry/kernel/task_run.go`**: task id = `uint64(tasks.Root.IDOfTask(t))` (stored in
  `task.detSchedTID`); `Register` + `defer Unregister` + initial `Acquire` in `run()`; a
  `Release`→`Acquire` yield point at the top of each run-loop iteration. **Token is HELD across
  `platform.Switch`** (guest execution is serialized) — never released around Switch.
- **`pkg/sentry/kernel/task_block.go`**: in det mode `block()` calls `Park(tid, {C, interruptChan,
  timerChan})` then drains in FIXED PRIORITY order (replacing Go's random select); non-det path
  unchanged.
- **Two end-to-end bugs found by running the real binary (unit tests missed both), fixed:**
  1. `resumeTimeLocked`→`ResumeUpdates` restarted the host VDSO updater on `Kernel.Start`,
     overwriting the not-ready params with live host time → realtime/monotonic leaked host time.
     Fix: `startUpdater` is a no-op when `t.det != nil` (timekeeper.go).
  2. `bootTime` was captured from the host clock in `SetClocks`; against virtual realtime this
     made `/proc/uptime`/`btime`/start-times negative & non-deterministic. Fix:
     `SetDeterministicTimeline` resets `bootTime` to the virtual realtime epoch.
- **Process-spawning hardening (found via PostgreSQL `initdb`, both fixed; kernel_test+detsched_test green):**
  1. `vfork`/`posix_spawn` made the parent enter a `vforkStop` serviced by `doStop()`, which blocked
     in `endStopCond.Wait()` HOLDING the run-token → child couldn't exec → deadlock. Fix: per-task
     buffered `schedWakeCh`; in det mode `doStop` Parks on it (dropping `signalHandlers.mu`, releasing
     the token); the stop-end site (`task_stop.go`, stopCount→0) signals it. Covers vfork/group/ptrace stops.
  2. Premature deadlock: the child was `Register`ed inside its own `run()` goroutine, which (under
     GOMAXPROCS=1) hadn't run when the parent parked → scheduler saw no runnable task → latched a false
     deadlock. Fix: `Register` (+ set `detSchedTID`, init `schedWakeCh`) moved to `Task.Start()` on the
     PARENT goroutine before `go t.run()`.
- **Known limitations (v1, documented):** direct `RDTSC` still host (needs KVM trap, v2+); deadlock
  surfaced via `os.Exit(1)` rather than a structured test outcome (improve in Phase 5); the `block()`
  drain has an unreachable fallback that returns EINTR — prefer a panic there. (NOTE: the earlier
  "doStop holds the token" limitation is now FIXED per the hardening above; revisit checkpoint/Phase-5
  save-restore interaction when that lands.)

### Real-workload validation — PostgreSQL `initdb` (DONE)
Using the built binary + an OCI bundle from `postgres:17-alpine` (`runsc --rootless --network=none
--ignore-cgroups --deterministic --seed=N run`):
- `postgres --version` runs (complex dynamically-linked binary loads under det mode).
- `initdb` (forks bootstrap backends, writes WAL, builds catalogs) **completes cleanly, exit 0**.
- **Deterministic:** md5 of generated `global/pg_control` (embeds the time+random-derived system
  identifier) is IDENTICAL across two same-seed runs and DIFFERS for a different seed. PG_VERSION /
  postgresql.conf identical across all (static).
- Repro: `/tmp/pgbundle` holds the bundle; args `sh -c 'initdb -D /tmp/pg -U postgres -A trust
  --no-sync && md5sum /tmp/pg/global/pg_control'` (run as uid 70; subuid mapping is configured).
- **FULL SERVER (DONE):** `pg_ctl start` → postmaster listens on a unix socket → `psql -c 'select
  42*10'` returns **420** → clean `pg_ctl stop` (checkpoint + shutdown), exit 0 — all under det mode.
  Every server log timestamp is the virtual clock (`2024-01-01 00:00:00.000 → .001 → .100`),
  proving the advance-on-quiescence driver advances time when the idle background workers
  (checkpointer/bgwriter/walwriter/logical-launcher) are all blocked on timers.
- **FULLY DETERMINISTIC:** two same-seed full-server runs are BYTE-IDENTICAL (entire lifecycle,
  logs, timestamps, LSNs); a different seed differs (system identifier/nonces). This is the core DST
  property demonstrated on a real multi-process database server.
- Repro: bundle at `/tmp/pgbundle`, args `sh -c '<initdb>; pg_ctl -o "-c listen_addresses=\"\" -c
  unix_socket_directories=/tmp -c fsync=off" -w start; psql -h /tmp -U postgres -tAc "select 42*10";
  pg_ctl stop'`, as uid 70. Bottom line: **DetVisor runs a real PostgreSQL server deterministically.**

## Phase 4a — Sealed I/O (DONE, validated)
- `pkg/sentry/syscalls/linux/sys_time.go`: `Gettimeofday` returns UTC (tz `{0,0}`) in det mode
  instead of `time.Now().Zone()`. Time value already came from the virtual clock.
- `pkg/sentry/fsimpl/gofer/directory.go`: `getDirents` sorts entries by name (after `.`/`..`) in
  det mode and rewrites `NextOff`, killing host ext4 hash-order / Go map-order nondeterminism.
  Gated via `kernel.KernelFromContext(ctx).Deterministic()`. Verified: `ls` output is sorted and
  byte-identical across same-seed runs.
- Verified already-deterministic: tmpfs/overlay-upper timestamps use the virtual realtime clock;
  task start times use it; boot_id/uuid come from the seeded `rand.Reader`. No other guest-visible
  host leaks found in a sweep of syscalls/vfs/proc.
- OPEN follow-up: overlay (`--overlay2`) directory merge order when a dir has entries in BOTH
  upper(tmpfs) and lower(gofer) — not yet made deterministic (gofer lower is sorted; the merge
  isn't). Low priority for single-layer dirs; revisit when overlay is exercised.

## NEXT STEPS — Phase 4b (multi-container orchestrator) — NOT STARTED (paused)
- **Multi-container orchestrator**: translate a compose-style spec into ONE multi-container
  gVisor sandbox (reuse the existing shared-pod mechanism) so all services share the one
  scheduler, virtual clock, and netstack — do NOT spawn independent `runtime=runsc` instances.
- **Stronger scheduler validation** (carry-over): a genuinely contended multi-thread workload
  (shared futex/pipe) to demonstrate seed-*varying* interleaving that is reproducible per seed.

### Then
- **Phase 4** — sealed I/O (overlay fs, sorted readdir, fixed TZ, virtual `CreatedAt`) +
  orchestrator translating a compose spec into ONE multi-container sandbox over the shared netstack.
- **Phase 5** — record/replay harness (log scheduler decisions + seed; replay byte-identically)
  + thin property/event channel (search-ready for v2).

## How this work was produced
Implementation delegated to Sonnet 4.6 agents (one focused task each); the orchestrator (Opus)
reviews architecture and validates every change via `make`. Agents cannot run go, so their
build/test claims are not authoritative — **always confirm via bazel and read actual test-log
content** (two real test failures were caught this way and fixed; both were nil
`timekeeperClock` in new test helpers — fixed in `stateTestClocklessTimekeeper`).

## Environment note (rootless netstack limitation)
`runsc --rootless` does NOT support `--network=sandbox` (the deterministic netstack): it errors
"sandbox network isn't supported with --rootless, use --network=none or --network=host". So live
TCP-over-netstack determinism can't be validated in this rootless environment — needs privileged
runsc (root) or a different harness. Not a determinism-code bug (Phase 1 seeds the netstack RNG;
validate at unit level or in a privileged env). Postgres-over-UNIX-socket determinism IS validated.
Implication for Phase 4b: multi-container networking determinism likewise needs a privileged env to
live-test; the orchestrator itself (compose→one shared sandbox) can be built regardless.

### Phase 4b — Multi-container orchestrator (`tools/detvisor-compose/`) — IMPLEMENTED
A standalone Go tool (`detvisor-compose up|down -f spec.json`) that translates a JSON compose-like
spec into ONE shared deterministic gVisor sandbox. Packages: spec (parse + topo-sort/depends_on),
bundle (docker export → rootfs + config.json with CRI annotations), driver (runsc create/start/delete),
lifecycle (up/down). Builds clean (`//tools/detvisor-compose/...`), 9 unit tests pass.
- VALIDATED (artifact level): generates correct bundles — root service gets
  `io.kubernetes.cri.container-type=sandbox`; each other service gets `container-type=container` +
  `sandbox-id=<root>`; args/env/user wired; depends_on topologically ordered. `--deterministic --seed`
  applied once to the root (shared-kernel model covers all services).
- BLOCKED (execution): `runsc --rootless` supports neither `create`/`start` ("Rootless mode not
  supported with create") NOR `--network=sandbox`. Multi-container live execution + inter-service
  netstack determinism therefore need PRIVILEGED runsc (root). No passwordless sudo in this env.
  The tool is correct and would run under privileged runsc; live multi-container determinism is a
  privileged-env validation (single-container determinism is already proven, incl. full PostgreSQL).
- Deferred (v1): port mapping, DNS/service-discovery, depends_on health conditions, log files, cgroups.

### Phase 5 — Record/replay (determinism digest oracle) — DONE
The seed already provides byte-identical replay (proven, incl. full PostgreSQL). Phase 5 adds a
cheap built-in nondeterminism DETECTOR: `pkg/sentry/detsched` folds every grant into a rolling
FNV-1a hash — fields `digest`/`steps`, two arithmetic ops on the hot path under the existing lock;
`DecisionDigest() (digest,steps)` accessor; logged once at `runsc/boot` `WaitExit` when det mode is
on. Validated end-to-end: same seed → identical `digest=0x9c2e0a8fbe7144b8 steps=735`; different
seed → different. Non-det path unchanged. Full per-grant trace deferred (grants are very frequent).

## v1 STATUS: COMPLETE
All planned phases (0–5) implemented and validated within environment limits:
- Same seed → byte-identical execution: entropy, virtual clock, scheduling — proven on real
  workloads (PostgreSQL initdb + live server + query, all byte-identical across same-seed runs).
- Built-in determinism digest oracle confirms reproducibility / flags divergence.
- Multi-container orchestrator implemented (live multi-container run needs PRIVILEGED runsc).
ENV-LIMITED (need privileged/root runsc, not available rootless here): multi-container live
execution, `--network=sandbox` netstack determinism. CODE is in place for both.
REMAINING POLISH / v2: block() drain unreachable-fallback → panic; deadlock as a structured test
outcome (not os.Exit); RDTSC trapping (KVM); contended-workload test showing seed-varying
interleaving; then v2 exploration (guided search, fault injection, snapshot/branch via save-restore).

### Interleaving fidelity — characterized (honest)
A contended 2-thread Python workload (each appends its id 300× to a shared list) produced an
IDENTICAL interleaving signature across same-seed AND different-seed runs (md5 f33557…, thread A
ran to completion first). This CONFIRMS the documented v1 tradeoff: with cooperative-at-kernel-
boundaries scheduling (no instruction-counted preemption), a CPU-bound section with no syscalls runs
to completion before yielding, so the scheduler has no choice point to vary by seed.
- Deterministic per seed: PROVEN (identical signature across same-seed runs; digest oracle; PostgreSQL byte-identical).
- Seed-VARYING scheduling: PROVEN at blocking/syscall boundaries — the digest oracle showed seed 1 →
  735 grants/0x9c2e… vs seed 2 → 765 grants/0x58b0… for a thread create/join workload.
- Seed-varying interleaving WITHIN compute-bound sections: NOT achieved in v1 by design — needs
  instruction-counted preemption (PMU retired-branch, like Hermit/Antithesis) at the platform layer. v2.

### Networked determinism — PROVEN (rootless, in-sandbox loopback)
A server+client pair (two processes in ONE sandbox) exchanging a TCP request/response over the
seeded netstack's loopback (`--network=none` provides `lo`; the netstack RNG is seeded in det mode)
is fully deterministic: same seed → identical exchange (PONG:PING), identical signature, and
identical scheduler digest (0x35db1decd466f23e, steps=1237) across runs. This exercises the same
netstack determinism that the two-CONTAINER e2e test (examples/net-echo.json, privileged-only) would,
proving TCP-over-netstack reproducibility is achievable here even though multi-container create/start
and `--network=sandbox` require privileged runsc.

### Sound structural deadlock detection (replaces instant/timed deadlock) — DONE + committed
The idiomatic determinism test surfaced a real soundness bug: declaring a terminal deadlock on
"no runnable task + no pending virtual timer" is unsound, because a parked task may await a wake
from a NON-task goroutine (host-FD readiness via fdnotifier, netstack). A real-time grace period
would also be unsound (the complete-vs-deadlock OUTCOME would depend on wall-clock/host load, not
the seed). FIX (commit 59f7e04): deadlock is a STRUCTURAL decision — declared only when idle AND no
pending virtual timer AND externalWaiters==0. The scheduler counts tasks parked on externally-
notified waitables (host FD / netstack, marked via an ExternallyNotified() predicate threaded
through Park). A quiescence poller re-grants when an async wake lands (functional resume only — does
NOT affect the deadlock outcome or the PRNG grant order). A 60s real-time check remains ONLY as a
labeled backstop for a missed-source hang (a bug signal), explicitly not the determinism mechanism.
- Validated: determinism test passes ALL seeds (incl. the previously-failing 99999); a 1..64 seed
  sweep of a gofer-file-write workload shows ZERO false deadlocks; detsched_test + kernel_test green.
- Honest scope: this fixes false DEADLOCK. Full host-I/O-ORDER determinism (racing async
  completions) remains a v2/sealed-world concern; in the sealed world there are no external waiters.

### Canonical determinism test (committed)
`make test TARGETS=//runsc/container/determinism:determinism_test` — the dead-simple, idiomatic
check (no docker/orchestrator/rootless). Same seed → byte-identical workload output; different seed
→ differs. This is the go-to "is determinism working?" test.

# DetVisor — Gap Assessment (docker-compose / agent-stack failures → root causes)

Each finding is **traced to a root cause**, classified, and marked with its review status.
Reviewer (Opus) scrutinized every theory against reproducible proof before approving.

Classes: `[DET-BUG]` determinism/correctness defect in our impl · `[RUNSC-GAP]` runsc/OCI
limitation (not determinism-specific) · `[ORCHESTRATION]` docker-vs-CRI · `[EXPECTED]` documented
det behavior conflicting with an assumption.

---

## ★ Finding 1 — `[DET-BUG]` Virtual monotonic clock starts at 0 → every Go binary panics at startup ✅ APPROVED + **FIXED** (reviewer-verified, pending commit)

**FIX APPLIED** (`runsc/boot/loader.go`): `NewVirtualTimeline(0, detEpochNS)` →
`NewVirtualTimeline(detInitMonotonicNS /* 1e9 ns */, detEpochNS)`. Reviewer-verified after
rebuild: `gosu postgres id` → `uid=999(postgres)` (a Go binary functions under det);
`agent-server:det migrate up` reaches app logic (no nanotime panic); golden-state seed-42 md5
`241835155ddac0de29e0dd802a76f019` **unchanged** (determinism preserved) and
`determinism_test` PASSES. Go binaries now run under the deterministic runtime. Uncommitted.



**This is the primary blocker.** Go's runtime asserts `nanotime() != 0` in `runtime.main`
(`if runtimeInitTime == 0 { throw("nanotime returning zero") }`, present since ~Go 1.15). Our
virtual monotonic clock returns 0 at startup, so **every Go binary panics before `main()`** —
which kills `gosu` (postgres:18's entrypoint uses it to drop privileges), `agent-server`, and
`agent`. C binaries (postgres itself, redis) are unaffected — which is exactly why the
golden-state demo worked (`postgres:17` run as `--user 70:70`, bypassing gosu; pure C path).

**Root cause:** `runsc/boot/loader.go:717` → `ktime.NewVirtualTimeline(0, detEpochNS)` (the
`0` is `initialMonotonicNS`). `pkg/sentry/kernel/timekeeper.go:401-404` `GetTime(Monotonic)`
then returns 0 until the clock advances; the VDSO is intentionally not-ready so guests hit this
path via `clock_gettime(CLOCK_MONOTONIC)`.

**Proof (reviewer-reproduced):**
- `docker run --rm --runtime=runsc-det alpine cat /proc/uptime` → `0.00 0.00`.
- `docker run --rm --runtime=runsc-det insights-platform-agent-server:det migrate up` →
  `fatal error: nanotime returning zero` (panic in `runtime.main`).
- Control: same image under normal `runc` → boots past the check (reaches app logic). ⇒ it's
  the det runtime, not the binary.

**Fix (candidate):** initialize the virtual monotonic clock to a small non-zero deterministic
base (e.g. `NewVirtualTimeline(1, detEpochNS)` — 1 ns, or a slightly larger fixed base). Any
fixed non-zero value keeps determinism and satisfies Go's check. **Falsification = the fix:**
change it, `make runsc`, confirm `agent-server:det` boots past the nanotime check under det.
Then re-validate that same-seed determinism still holds (digest reproducible).

---

## Finding 2b — `[RUNSC-GAP]` Joined-container `docker run/start` HANGS (long-lived) — docker/containerd-shim ↔ runsc driver, NOT determinism ✅ CLASSIFIED (reviewer-approved)

**RESOLVED classification.** A clean det-vs-non-det test via **direct runsc** (no docker, no
sudo) settled it: a long-lived joined non-root subcontainer (`nc -l`, CRI annotations
container-type=container + sandbox-id=root) `runsc start`s successfully in **~74 ms under BOTH
`--deterministic` and non-det** (svc stays `running`). So the runsc subcontainer-start/VFS path
is fine and is NOT determinism-specific — this **refutes** the earlier `lisafs.NewClient` +
`GOMAXPROCS=1` + `l.mu` det-stall theory. The docker hang therefore lives in the
**docker → containerd-shim → runsc driver** for joined (non-root) containers — most likely the
shim waiting for a "running" readiness signal (exec.fifo / start response) that runsc doesn't
emit for a subcontainer. Same family as the stdio-relay and exit-tracking gaps (Finding 2):
runsc's OCI sub-container integration under the plain-docker driver, not the det core. Consistent
with the independently-proven fact that direct-runsc joins work (detvisor-compose golden-state).

**Original observation (kept for context):**

Reviewer reproduced directly: a **long-lived** joined container (`--network=container:<anchor>`
+ CRI annotations, running `nc -l`) stuck in `Created` — its `docker run -d` wedged for 10+ min
(even `timeout 45` couldn't kill the docker CLI; the daemon itself stayed responsive, so it's a
specific stuck subcontainer-start, not daemon death). BUT an earlier **short-lived** joined
container (`echo ping | nc`) started, ran, and exited 0 — so joined-start is *unreliable*, not
uniformly broken. Agent ad338147 theorized a `lisafs.NewClient` stall during subcontainer VFS
mount (possibly `GOMAXPROCS=1` + `l.mu`-held, which would make it DET-specific). I initially
over-dismissed that; my reproduction shows it's a **real gap**. Root cause and det-vs-runsc
classification are UNRESOLVED — needs a controlled test: joined-start under **non-det** runsc vs
det runsc on a **freshly-restarted docker daemon** (to rule out env pollution from ~8-14 leaked
sandboxes). This is the key remaining blocker for a compose-driven stack (services are long-lived).

## Finding 2 — `[RUNSC-GAP]` Joined sub-container lifecycle + stdout not integrated with docker/containerd ✅ **RESOLVED (2026-07-01, CRI-validated)**

**UPDATE 2026-07-01 — ROOT-CAUSED & FIXED.** Reproduced via the official containerd/CRI
shim path (not just docker): `crictl start` of a joined sub-container hung with
`DeadlineExceeded`. Isolated to be **NOT determinism-specific** (reproduced under plain
non-det runsc, both `grouping` modes, correct `sandboxer=podsandbox`). A live goroutine
dump pinned it to the shim: `runsccmd.cmdOutput` captures `runsc create` output via a
`*bytes.Buffer`, so `os/exec` makes an internal `os.Pipe`; commit `a3e53039e` then hands
that pipe's write-end to the persistent sandbox (create-time stdio FDs), so the shim's
copy goroutine never sees EOF → `cmd.Wait()` blocks forever holding the service mutex →
the following `StartContainer` wedges. Same `os.Pipe`→`*os.File` bug class the
detvisor-compose driver already fixed. **Fix:** `pkg/shim/v1/proc/init.go` now sets
`opts.IO = p.io` for ALL containers (not just the sandbox root), so `runsc create`
inherits real `*os.File` fds and `os/exec` never makes a pipe. **Validated:** a
deterministic 2-container CRI pod passes GAP1 (per-container `crictl logs`), GAP2
(joined↔joined 127.0.0.1 TCP), GAP3 (`crictl exec`). Separately, postgres runs fully as
a joined sub-container (initdb + listen + `psql select 42*10` → 420). Remaining open
item: co-scheduling convergence of TWO fork-heavy sub-containers in one proof (timing/
scheduler, not a determinism-correctness defect).

**Original (docker-driver) observation, kept for context:**

Under docker, a container that JOINS the anchor's sentry (`container-type=container` +
`sandbox-id`) runs (exit 0 inside the sentry) but: (a) docker never sees it exit — stuck
`Status=running` (breaks `service_completed_successfully` on the migrate); (b) `docker logs` is
empty (stdout routed through the anchor, not the joiner's pipe). The joined guest's PID lives in
the sentry with no host-visible PID for containerd to `wait` on, and its stdio FDs aren't wired
back to its own log pipe. Details + the stdio create-time-FD fix in `DETVISOR_LOGS_ASSESSMENT.md`.
The `docker exec` / healthcheck angle (whether compose healthchecks can work at all) is under a
separate audit — will refine this finding.

---

## Finding 3 — `[EXPECTED]` Virtual-clock time-warp is correct ✅ APPROVED

`date; sleep 10; date` → `00:00:00` → `00:00:10` (finite sleep time-warps to its deadline
instantly — the feature). `sleep infinity` persists (unreachable deadline). CLOCK_REALTIME
starts at the fixed epoch `2024-01-01T00:00:00Z` (`date +%s` = 1704067200). The `det-up.sh`
anchor's `nc -l` (accept, no timer) is the correct persistent-anchor design. Not a bug.

---

## Finding 4 — `[DET-BUG]` (performance, non-blocking) Quiescence poller has no backoff for the external-waiter case ✅ APPROVED (minor)

When tasks are blocked only on external I/O (e.g. `nc -l`, no pending timer), `runDetQuiescencePoller`
(`pkg/sentry/kernel/kernel.go` ~2237) spins at the fixed 250µs interval with no backoff → ~11%
host CPU for an otherwise-idle sentry (measured: `nc -l` anchor 11.6% vs `sleep infinity` 0%).
Correctness is fine; add exponential backoff in the no-progress + external-waiter branch.

---

## Finding 5 — `[ORCHESTRATION]` docker-compose anchor design is sound but blocked by Findings 1 & 2 ✅ APPROVED

The anchor + `network_mode: container:<anchor>` + CRI-annotation recipe is architecturally sound
(shared sentry + loopback proven). It can't converge today because Finding 1 kills every Go
service and Finding 2 prevents docker from tracking joined-container health/completion.

---

## Priority ranking

| # | Finding | Class | Blocks stack? | Fix effort |
|---|---------|-------|---------------|-----------|
| 1 | Monotonic clock = 0 → Go panics | **[DET-BUG]** | **YES** (all Go binaries) | ~1 line + rebuild + revalidate |
| 2 | Joined-subcontainer lifecycle + stdout | [RUNSC-GAP] | YES (health/logs/ordering) | ~4 files (stdio) + exec/lifecycle TBD |
| 3 | Poller no backoff | [DET-BUG] perf | No | small |
| 4 | time-warp / anchor | [EXPECTED] | No | none |

**Bottom line:** the docker-compose friction is NOT a single problem. The #1 blocker is a genuine
determinism-implementation bug (monotonic clock starts at 0, crashing Go runtimes) — small fix.
#2 is a runsc/OCI sub-container-under-docker integration gap (lifecycle + stdio). Determinism
*correctness* itself (scheduler/clock-advance/netstack/entropy) remains proven; no defect found
there.

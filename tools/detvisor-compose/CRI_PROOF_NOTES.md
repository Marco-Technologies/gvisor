# CRI Proof Notes — DetVisor Multi-Container Pod via containerd/CRI

## Wiring Decision: gVisor shim (io.containerd.runsc.v1) — NOT runc-v2+BinaryName

**Chosen:** `runtime_type = "io.containerd.runsc.v1"` + `ConfigPath` pointing to `runsc-det.toml`
(which sets `binary_name = /tmp/det-runsc.sh` and `grouping = true`).

**Why not runc-v2+BinaryName?** The runc-v2 shim (`io.containerd.runc.v2`) does forward OCI
annotations to the underlying runtime, so `runsc` would see `io.kubernetes.cri.container-type`
and `io.kubernetes.cri.sandbox-id` (as proven in `runsc/specutils/cri.go`). However, the
runc-v2 shim spawns a **separate shim process per container**. That means separate sentries,
separate loopback netstacks, and GAP2 (joined↔joined 127.0.0.1 TCP) persists. The proof would
not be meaningful.

The gVisor shim (`containerd-shim-runsc-v1`) implements `grouping = true` — all containers in
a pod share ONE shim process → ONE sentry → ONE loopback netstack → intra-pod 127.0.0.1 works.
This is what we need to prove. Evidence: `test/root/crictl_test.go` (`TestCrictlOneShim`,
`TestExecWithGrouping` — both verify single-shim grouping via `containerd-shim-runsc-v1`).

**Fallback comment** in the script documents the runc-v2 path and why it's insufficient.

---

## Exact runsc-det Runtime Stanza (containerd 2.x / version=4)

```toml
# /etc/containerd/config.toml (version=4, containerd 2.3.1)

[plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.runsc-det]
  runtime_type = 'io.containerd.runsc.v1'
  sandboxer = 'shim'

  [plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.runsc-det.options]
    TypeUrl = 'io.containerd.runsc.v1.options'
    ConfigPath = '/etc/containerd/runsc-det.toml'
```

Key schema points for containerd 2.x vs 1.x:
- Plugin key changed: `io.containerd.cri.v1.runtime` replaces `io.containerd.grpc.v1.cri`
- Config version bumped: `version = 4` (was `version = 2`)
- `sandboxer = 'shim'` is required (2.x default is `podsandbox` which enables the Sandbox API;
  the gVisor shim does not implement the full Sandbox controller — per `test/root/crictl_sandbox_test.go`,
  `TestSandboxControllerUnimplemented` — so we must use `sandboxer = 'shim'` to fall back to
  the classic shim path)

### runsc-det.toml (ConfigPath file)

```toml
# /etc/containerd/runsc-det.toml
binary_name = "/tmp/det-runsc.sh"   # det wrapper: --deterministic --seed=1 --network=none --ignore-cgroups
grouping = true                      # single shim → single sentry per pod

[runsc_config]
  deterministic = "true"
  seed          = "1"
  network       = "none"
  ignore-cgroups = "true"
  debug          = "true"
  debug-log      = "/tmp/runsc-det-logs/%ID%/"
```

`binary_name` and `grouping` keys sourced from: `shim/shimutils/shimutils.go` (line 447-448).
`[runsc_config]` flag pass-through sourced from: `g3doc/user_guide/containerd/configuration.md`.

---

## Tool Versions and URLs

| Tool | Version | URL |
|------|---------|-----|
| crictl | v1.31.1 | https://github.com/kubernetes-sigs/cri-tools/releases |
| CNI plugins | v1.5.1 | https://github.com/containernetworking/plugins/releases |
| pause/sandbox image | registry.k8s.io/pause:3.10.2 | (default from `containerd config default` on this system) |
| alpine (proof workload) | latest | imported from local docker or crictl pull |

---

## Pause Image Decision

The script uses `registry.k8s.io/pause:3.10.2` (the default from `containerd config default`
on the target system). This is pulled on the **host** by crictl — not inside the gVisor
sandbox — so network=none in runsc does NOT block it. If offline, import from docker:

```sh
docker pull registry.k8s.io/pause:3.10.2
docker save registry.k8s.io/pause:3.10.2 | sudo ctr -n k8s.io images import -
```

---

## Repo Files Used

| Purpose | File |
|---------|------|
| CRI annotation constants (container-type, sandbox-id) | `runsc/specutils/cri.go` |
| Config schema for containerd shim (ConfigPath, TypeUrl) | `g3doc/user_guide/containerd/configuration.md` |
| Canonical CRI test (grouping, exec, logs) | `test/root/crictl_test.go` |
| Sandbox controller unimplemented (why sandboxer=shim) | `test/root/crictl_sandbox_test.go` |
| binary_name / grouping keys in shim config | `shim/shimutils/shimutils.go` |
| containerd 2.x schema version=4 | `containerd config default` (live system) |

---

## Assumptions and Risks

1. **containerd-shim-runsc-v1 must be built and on PATH.** This is the largest blocker. The
   script checks `/usr/local/bin/containerd-shim-runsc-v1` and the bazel-bin path. If absent,
   setup prints a clear warning. Build with: `cd /home/owner/Work/gvisor && make runsc-shim`
   (verify exact Makefile target — the shim target may be `containerd-shim-runsc-v1` or similar).

2. **containerd restart bounces Docker shims.** All running Docker containers will lose their
   shim connection momentarily. The containers themselves survive (they run in the kernel), but
   any in-flight docker exec / attach will be interrupted. The script warns and requires `--yes`
   or interactive confirm.

3. **CNI bridge conflict.** The conflist creates `detbr0` on `10.88.0.0/16`. If that subnet
   overlaps with an existing Docker bridge, routing will be confused. With `--network=none`,
   runsc ignores the host CNI result for the netstack, so intra-pod TCP still works via the
   sentry's loopback. CNI is required only to not hard-fail sandbox creation.

4. **sandboxer=shim is required.** containerd 2.x defaults to `sandboxer = 'podsandbox'`
   which enables the Sandbox API. `TestSandboxControllerUnimplemented` in
   `test/root/crictl_sandbox_test.go` shows that gVisor's shim returns Unimplemented for
   CreateSandbox, causing pod creation to fail. The config explicitly overrides to `sandboxer = 'shim'`.

5. **Det invariants in proof containers.** The listener uses `while true; do echo PONG | nc -l -p 5555; done`
   — each iteration blocks on `nc -l` (socket accept), which is an external wait and keeps the
   sentry alive. `sleep` is NOT used as a wait because it evaporates under det. The client uses
   a retry loop (`nc -w2`) but since timer-based `sleep` also evaporates, the retries happen
   near-instantaneously under det; this is fine since the listener should already be ready.

---

## How to Run

```sh
# Step 1: one-time setup (installs crictl, CNI, writes config, restarts containerd)
sudo bash /home/owner/Work/gvisor/tools/detvisor-compose/cri-det-proof.sh setup --yes

# Step 2: run the proof
sudo bash /home/owner/Work/gvisor/tools/detvisor-compose/cri-det-proof.sh proof

# Or both in one shot:
sudo bash /home/owner/Work/gvisor/tools/detvisor-compose/cri-det-proof.sh all --yes
```

---

## How to Interpret

| Verdict | Meaning |
|---------|---------|
| `PASS GAP1 (stdio/logs)` | CRI correctly relays stdio for joined containers; `crictl logs` returns output. The docker-driver gap (empty logs) is resolved. |
| `PASS GAP2 (netns/127.0.0.1)` | Both pod members share the same sentry loopback netstack (shim grouping works). Joined↔joined 127.0.0.1 TCP succeeds. |
| `PASS GAP3 (exec)` | `crictl exec` into a joined container returns exit 0. The docker-driver exit-127 gap is resolved. |
| Any `FAIL` | See the detailed dump below the verdicts. Check containerd journal, runsc debug logs in `/tmp/runsc-det-logs/`. |

---

## How to Undo (teardown)

```sh
sudo bash /home/owner/Work/gvisor/tools/detvisor-compose/cri-det-proof.sh teardown
```

This removes the test pod, restores `/etc/containerd/config.toml` from backup (or removes the
generated one), removes `/etc/containerd/runsc-det.toml`, and restarts containerd.

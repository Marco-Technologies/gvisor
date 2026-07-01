// Copyright 2024 The gVisor Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package lifecycle orchestrates the full up/down lifecycle of a
// detvisor-compose session: build bundles, launch containers in depends_on
// order, stream logs, and tear everything down cleanly.
package lifecycle

import (
	"context"
	"fmt"
	"hash/fnv"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"

	"gvisor.dev/gvisor/tools/detvisor-compose/bundle"
	"gvisor.dev/gvisor/tools/detvisor-compose/driver"
	"gvisor.dev/gvisor/tools/detvisor-compose/spec"
)

// containerID maps a service name to the runsc container ID used for
// create/start/delete and for the CRI sandbox-id annotation.
//
// runsc resolves container IDs by PREFIX match, so a service name that is a
// prefix of another (e.g. "agent" vs "agent-server", or "postgres" vs
// "postgres-migrate") would be ambiguous and fail with "id X is ambiguous and
// could refer to multiple containers". We therefore derive a FIXED-LENGTH ID
// from the name: since all IDs are the same length, none can be a prefix of
// another. The mapping is deterministic and order-independent so that `up` and
// `down` (which iterate in different orders) agree on the same IDs. Service
// names remain the human-facing labels in logs.
func containerID(name string) string {
	h := fnv.New32a()
	_, _ = h.Write([]byte(name))
	return fmt.Sprintf("dvc%08x", h.Sum32())
}

// UpOptions controls the `up` command.
type UpOptions struct {
	// SpecPath is the path to the JSON spec file.
	SpecPath string

	// WorkDir is the directory used for OCI bundle storage. If empty, a temp
	// dir is created automatically.
	WorkDir string

	// RunscPath is the path to the runsc binary.
	RunscPath string

	// Seed overrides the seed in the spec when non-zero.
	Seed uint64

	// Privileged controls whether privileged (root) runsc is used. When true,
	// --rootless is omitted so all services share the deterministic in-sandbox
	// netstack via --network=none (all containers reach each other on 127.0.0.1
	// with no host veth pair). When false, --rootless and --network=none are
	// used; this only supports a single service because rootless runsc supports
	// neither the multi-container create/start protocol nor shared subcontainers.
	Privileged bool

	// AbortOnExit, when true, makes Up return as soon as ANY single service
	// container exits (like docker-compose --abort-on-container-exit). All
	// remaining containers are then force-deleted (via the deferred teardown)
	// and Up returns the first-exiting container's status. This is essential for
	// a server+client compose where the server (e.g. a database) runs forever in
	// the foreground: without it, Up would block until every service exits and
	// hang on the never-exiting server. When false (the default), Up waits for
	// ALL services to exit.
	AbortOnExit bool
}

// DownOptions controls the `down` command.
type DownOptions struct {
	// SpecPath is the path to the JSON spec file.
	SpecPath string

	// WorkDir is the directory used for OCI bundle storage.
	WorkDir string

	// RunscPath is the path to the runsc binary.
	RunscPath string
}

// Up builds bundles and launches all services in one shared gVisor sandbox.
// It blocks until all containers exit (or SIGINT/SIGTERM is received), then
// tears down.
//
// Signal handling: SIGINT/SIGTERM cancel an internal context, which causes the
// wait-select loop to unblock and return. The deferred teardown then runs
// normally (reverse-order delete of every launched container). A second Ctrl-C
// while teardown is in progress hard-exits immediately so the user is never
// stuck.
func Up(opts UpOptions) error {
	// sigCtx is cancelled when the first SIGINT/SIGTERM arrives, so the
	// wait-select loop can unblock and the deferred teardown runs normally.
	sigCtx, cancelSig := context.WithCancel(context.Background())
	defer cancelSig() // no-op if already cancelled; keeps cancel from leaking

	// Load and validate spec.
	s, err := spec.Load(opts.SpecPath)
	if err != nil {
		return fmt.Errorf("loading spec: %w", err)
	}

	// Override seed if specified on the CLI.
	if opts.Seed != 0 {
		s.Seed = opts.Seed
	}

	// Topologically sort by depends_on.
	ordered, err := spec.TopoSort(s.Services)
	if err != nil {
		return fmt.Errorf("resolving service order: %w", err)
	}

	// Multi-container sandboxes require privileged (root) runsc: rootless runsc
	// supports neither the create/start multi-container protocol nor shared
	// subcontainers (--network=none is used in both modes; the issue is the
	// rootless restriction on create/start, not the network flag). Fail early
	// with a clear, actionable message rather than letting runsc emit a cryptic
	// "Rootless mode not supported with create" error mid-launch.
	if len(ordered) > 1 && !opts.Privileged {
		return fmt.Errorf("spec has %d services but --privileged was not set: "+
			"multi-container sandboxes and inter-service networking require "+
			"privileged (root) runsc (rootless runsc supports neither "+
			"multi-container create/start nor shared subcontainers). Re-run as root "+
			"with --privileged, e.g. 'sudo detvisor-compose up --privileged -f %s'",
			len(ordered), opts.SpecPath)
	}

	// Prepare work directory.
	workDir, err := resolveWorkDir(opts.WorkDir)
	if err != nil {
		return fmt.Errorf("resolving work dir: %w", err)
	}

	// The root container ID is the (collision-free) ID of the first sorted
	// service. All subcontainers reference this as their CRI sandbox-id.
	rootSvc := ordered[0]
	rootID := containerID(rootSvc.Name)

	// Create the runsc root state dir inside workDir.
	runscRoot := filepath.Join(workDir, ".runsc")
	if err := os.MkdirAll(runscRoot, 0o755); err != nil {
		return fmt.Errorf("creating runsc root dir: %w", err)
	}

	// DETVISOR_DEBUG=1 turns on runsc --debug + per-container debug logs under
	// <workdir>/logs/. Invaluable for diagnosing why a container exited (it also
	// contains the DetVisor determinism digest + any deadlock/quiescence lines).
	debug := os.Getenv("DETVISOR_DEBUG") == "1"
	var debugLog string
	if debug {
		logDir := filepath.Join(workDir, "logs")
		if err := os.MkdirAll(logDir, 0o755); err != nil {
			return fmt.Errorf("creating debug log dir: %w", err)
		}
		debugLog = logDir + "/" // trailing slash → runsc writes timestamped files
		fmt.Printf("[detvisor-compose] DETVISOR_DEBUG=1: runsc debug logs → %s\n", logDir)
	}

	drvCfg := &driver.Config{
		RunscPath:     opts.RunscPath,
		RootDir:       runscRoot,
		Seed:          s.Seed,
		Deterministic: true,
		Privileged:    opts.Privileged,
		Debug:         debug,
		DebugLog:      debugLog,
	}

	// Build all bundles before launching anything so that failures are caught
	// early (before any containers are started).
	bundleDirs := make(map[string]string, len(ordered))
	for i, svc := range ordered {
		isRoot := i == 0
		bOpts := bundle.BuildOptions{
			WorkDir: workDir,
			RootID:  rootID,
		}
		bundleDir, err := bundle.Build(svc, isRoot, bOpts)
		if err != nil {
			return fmt.Errorf("building bundle for service %q: %w", svc.Name, err)
		}
		bundleDirs[svc.Name] = bundleDir
		fmt.Printf("[detvisor-compose] built bundle for service %q at %s\n", svc.Name, bundleDir)
	}

	// Launch: create+start root, then subcontainers in order.
	//
	// launchedMu guards `launched` against the signal handler, which may read
	// it from a goroutine concurrently with appends during the launch phase.
	// In practice the signal handler only cancels the context (and the teardown
	// runs in the defer after the launch loop completes), but the mutex makes
	// the data-race detector happy and is minimal overhead.
	var launchedMu sync.Mutex
	var launched []string // container IDs in creation order; teardown is reversed

	defer func() {
		// Teardown on exit — runs whether Up returns normally, from a signal
		// cancellation, or from an error mid-launch. Reverse order ensures
		// sub-containers are deleted before the root sandbox.
		launchedMu.Lock()
		toDelete := make([]string, len(launched))
		copy(toDelete, launched)
		launchedMu.Unlock()

		fmt.Printf("[detvisor-compose] tearing down %d container(s)\n", len(toDelete))
		for i := len(toDelete) - 1; i >= 0; i-- {
			id := toDelete[i]
			fmt.Printf("[detvisor-compose] deleting container %q\n", id)
			if err := drvCfg.Delete(id); err != nil {
				// Best-effort: "not found" is fine (container may already be gone).
				fmt.Fprintf(os.Stderr, "[detvisor-compose] warning: deleting %q: %v\n", id, err)
			}
		}
	}()

	// Signal handler: on the FIRST SIGINT/SIGTERM, cancel sigCtx so the
	// wait-select loop below unblocks and Up() returns normally — letting the
	// deferred teardown above run. A second signal (e.g. a second Ctrl-C while
	// teardown is in progress) hard-exits immediately so the user is never stuck.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		sig, ok := <-sigCh
		if !ok {
			return // channel closed on Up() return (signal.Stop + close below)
		}
		fmt.Printf("\n[detvisor-compose] received %v; tearing down...\n", sig)
		cancelSig() // unblocks the wait-select; deferred teardown runs normally

		// Second signal during teardown → hard exit so the user is never stuck.
		sig2, ok := <-sigCh
		if !ok {
			return
		}
		fmt.Fprintf(os.Stderr, "\n[detvisor-compose] received second signal (%v); hard-exiting\n", sig2)
		os.Exit(1)
	}()
	// Stop signal delivery and close the channel when Up returns, so the
	// goroutine above can exit cleanly rather than leak.
	defer func() {
		signal.Stop(sigCh)
		close(sigCh)
	}()

	// Create and start the root (sandbox) container.
	fmt.Printf("[detvisor-compose] creating sandbox root container %q (id=%s)\n", rootSvc.Name, rootID)
	if err := drvCfg.Create(rootID, bundleDirs[rootSvc.Name]); err != nil {
		return fmt.Errorf("creating root container %q: %w", rootSvc.Name, err)
	}
	launchedMu.Lock()
	launched = append(launched, rootID)
	launchedMu.Unlock()

	// Stream root container logs in a background goroutine.
	// We do NOT call Start for the root separately here — instead we start it
	// and let it run. We use a goroutine to start so we can continue with
	// subcontainers.
	//
	// Judgment call: runsc `create` then `start` is correct. The root container
	// runs its workload after `start`; we don't wait for it to exit before
	// starting subcontainers because in the multi-container model the root
	// typically runs a long-lived process (e.g. a database server). Each service
	// runs concurrently inside the shared kernel.
	//
	// serviceExit reports a single service's completion: the service name and the
	// error returned by `runsc start` (nil on a clean exit-0, non-nil on a
	// non-zero exit or a start failure).
	type serviceExit struct {
		name string
		err  error
	}
	// Buffered to len(ordered) so a goroutine never blocks sending its result
	// even if we have already returned (abort-on-exit case).
	exits := make(chan serviceExit, len(ordered))

	// startService launches one service and blocks (in its goroutine) until that
	// service's container actually exits, then reports on the exits channel.
	//
	// The root and subcontainers need DIFFERENT wait strategies:
	//   - root (isSub=false): StartStreaming runs `runsc start <root>` and streams
	//     the sandbox's stdout/stderr; for the root/sandbox that call blocks until
	//     the root process exits (its stdio is wired via the sandbox boot path).
	//   - subcontainer (isSub=true): `runsc start <sub>` returns as soon as the
	//     container is LAUNCHED (not when it exits), so we must explicitly
	//     `runsc wait` for the real exit. Without this the orchestrator mistakes
	//     "started" for "exited" and tears the whole stack down within
	//     milliseconds (SIGKILLing every still-booting service).
	startService := func(display, id string, isSub bool) {
		go func() {
			fmt.Printf("[detvisor-compose] starting service %q\n", display)
			var err error
			if !isSub {
				_, err = drvCfg.StartStreaming(display, id, false)
			} else {
				if serr := drvCfg.Start(id); serr != nil {
					err = serr
				} else if code, werr := drvCfg.Wait(id); werr != nil {
					err = werr
				} else if code != 0 {
					err = fmt.Errorf("exited with status %d", code)
				}
			}
			if err != nil {
				fmt.Fprintf(os.Stderr, "[detvisor-compose] service %q exited with error: %v\n", display, err)
			}
			exits <- serviceExit{name: display, err: err}
		}()
	}

	startService(rootSvc.Name, rootID, false)

	// Sub-containers.
	for i := 1; i < len(ordered); i++ {
		svc := ordered[i]
		id := containerID(svc.Name)
		fmt.Printf("[detvisor-compose] creating sub-container %q (id=%s, sandbox=%s)\n", svc.Name, id, rootID)
		if err := drvCfg.Create(id, bundleDirs[svc.Name]); err != nil {
			return fmt.Errorf("creating sub-container %q: %w", svc.Name, err)
		}
		launchedMu.Lock()
		launched = append(launched, id)
		launchedMu.Unlock()
		startService(svc.Name, id, true)
	}

	if opts.AbortOnExit {
		// Abort-on-exit: return as soon as the FIRST service exits OR a signal
		// arrives. The deferred teardown force-deletes all remaining containers.
		select {
		case first := <-exits:
			if first.err != nil {
				return fmt.Errorf("service %q exited with error (aborting remaining services): %w", first.name, first.err)
			}
			fmt.Printf("[detvisor-compose] service %q exited; aborting remaining services\n", first.name)
			return nil
		case <-sigCtx.Done():
			// Signal received: deferred teardown handles cleanup; return an error
			// so the caller exits non-zero.
			return fmt.Errorf("interrupted by signal")
		}
	}

	// Default: wait for ALL services to exit, or until a signal cancels sigCtx.
	var errs []string
	remaining := len(ordered)
	for remaining > 0 {
		select {
		case e := <-exits:
			remaining--
			if e.err != nil {
				errs = append(errs, fmt.Sprintf("service %q: %v", e.name, e.err))
			}
		case <-sigCtx.Done():
			// Signal received; stop waiting. The deferred teardown (already
			// registered) will delete all launched containers on the way out.
			return fmt.Errorf("interrupted by signal")
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("one or more services failed: %s", strings.Join(errs, "; "))
	}

	fmt.Println("[detvisor-compose] all services exited")
	return nil
}

// PSOptions controls the `ps` command.
type PSOptions struct {
	// SpecPath is the path to the JSON spec file (used to map container IDs to
	// human-readable service names).
	SpecPath string

	// WorkDir is the work directory used during `up` (same --workdir value).
	// Used to locate the runsc root state directory (<workdir>/.runsc).
	WorkDir string

	// RunscPath is the path to the runsc binary.
	RunscPath string
}

// PS lists the status of every service defined in the spec by querying the
// runsc state directory. It prints a table mapping service name ↔ container
// ID ↔ runsc status. Services not found in the runsc state are shown as
// "not found" (the sandbox may have already exited or the wrong workdir was
// given).
//
// Example output:
//
//	SERVICE    CONTAINER-ID  STATUS
//	db         dvc1a2b3c4d   running
//	client     dvc9f8e7d6c   stopped
func PS(opts PSOptions) error {
	s, err := spec.Load(opts.SpecPath)
	if err != nil {
		return fmt.Errorf("loading spec: %w", err)
	}

	workDir := opts.WorkDir
	if workDir == "" {
		return fmt.Errorf("--workdir is required for ps (must match the workdir used in up)")
	}

	runscRoot := filepath.Join(workDir, ".runsc")
	drvCfg := &driver.Config{
		RunscPath: opts.RunscPath,
		RootDir:   runscRoot,
	}

	states, err := drvCfg.List()
	if err != nil {
		return fmt.Errorf("listing containers: %w", err)
	}

	// Build a lookup: container ID → status.
	statusByID := make(map[string]string, len(states))
	for _, cs := range states {
		statusByID[cs.ID] = cs.Status
	}

	// Print a table in spec order (which matches topo launch order after sort,
	// but we use raw spec order here so output is stable and predictable).
	fmt.Printf("%-20s  %-14s  %s\n", "SERVICE", "CONTAINER-ID", "STATUS")
	fmt.Printf("%-20s  %-14s  %s\n", "-------", "------------", "------")
	for _, svc := range s.Services {
		id := containerID(svc.Name)
		status, ok := statusByID[id]
		if !ok {
			status = "not found"
		}
		fmt.Printf("%-20s  %-14s  %s\n", svc.Name, id, status)
	}
	return nil
}

// Down tears down a running compose session by deleting all containers and
// removing the work directory.
func Down(opts DownOptions) error {
	s, err := spec.Load(opts.SpecPath)
	if err != nil {
		return fmt.Errorf("loading spec: %w", err)
	}

	workDir := opts.WorkDir
	if workDir == "" {
		return fmt.Errorf("--workdir is required for down (must match the workdir used in up)")
	}

	runscRoot := filepath.Join(workDir, ".runsc")
	drvCfg := &driver.Config{
		RunscPath: opts.RunscPath,
		RootDir:   runscRoot,
	}

	// Delete in reverse spec order (sub-containers before root).
	for i := len(s.Services) - 1; i >= 0; i-- {
		name := s.Services[i].Name
		fmt.Printf("[detvisor-compose] deleting container %q\n", name)
		if err := drvCfg.Delete(containerID(name)); err != nil {
			fmt.Fprintf(os.Stderr, "[detvisor-compose] warning: %v\n", err)
		}
	}

	// Remove work directory.
	fmt.Printf("[detvisor-compose] removing work dir %s\n", workDir)
	if err := os.RemoveAll(workDir); err != nil {
		fmt.Fprintf(os.Stderr, "[detvisor-compose] warning: removing work dir: %v\n", err)
	}

	fmt.Println("[detvisor-compose] down complete")
	return nil
}

// resolveWorkDir returns the effective work directory, creating a temp dir if
// the provided path is empty.
func resolveWorkDir(path string) (string, error) {
	if path != "" {
		if err := os.MkdirAll(path, 0o755); err != nil {
			return "", fmt.Errorf("creating work dir %q: %w", path, err)
		}
		return path, nil
	}
	dir, err := os.MkdirTemp("", "detvisor-compose-*")
	if err != nil {
		return "", fmt.Errorf("creating temp work dir: %w", err)
	}
	return dir, nil
}

// defaultRunscPath returns a reasonable default path for the runsc binary.
// Preference order:
//  1. DETVISOR_RUNSC env var
//  2. bazel-bin output path (gVisor repo build)
//  3. "runsc" on PATH
func defaultRunscPath() string {
	if v := os.Getenv("DETVISOR_RUNSC"); v != "" {
		return v
	}
	// Try the standard bazel-bin output path relative to the repo root.
	// This works when detvisor-compose is run from within the gVisor source
	// tree after `make runsc`.
	candidate := "bazel-bin/runsc/runsc_/runsc"
	if _, err := os.Stat(candidate); err == nil {
		abs, err := filepath.Abs(candidate)
		if err == nil {
			return abs
		}
	}
	// Fall back to PATH lookup.
	if p, err := exec.LookPath("runsc"); err == nil {
		return p
	}
	return "runsc"
}

// DefaultRunscPath is the exported version of defaultRunscPath for use by
// the main package.
var DefaultRunscPath = defaultRunscPath

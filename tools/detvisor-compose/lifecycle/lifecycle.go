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
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"gvisor.dev/gvisor/tools/detvisor-compose/bundle"
	"gvisor.dev/gvisor/tools/detvisor-compose/driver"
	"gvisor.dev/gvisor/tools/detvisor-compose/spec"
)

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
func Up(opts UpOptions) error {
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

	// The root container ID is the name of the first service in sorted order.
	rootSvc := ordered[0]
	rootID := rootSvc.Name

	// Create the runsc root state dir inside workDir.
	runscRoot := filepath.Join(workDir, ".runsc")
	if err := os.MkdirAll(runscRoot, 0o755); err != nil {
		return fmt.Errorf("creating runsc root dir: %w", err)
	}

	drvCfg := &driver.Config{
		RunscPath:     opts.RunscPath,
		RootDir:       runscRoot,
		Seed:          s.Seed,
		Deterministic: true,
		Privileged:    opts.Privileged,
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
	var launched []string // service names in creation order, for teardown
	defer func() {
		// Teardown on exit (reversed order: sub-containers before root).
		for i := len(launched) - 1; i >= 0; i-- {
			name := launched[i]
			fmt.Printf("[detvisor-compose] deleting container %q\n", name)
			if err := drvCfg.Delete(name); err != nil {
				fmt.Fprintf(os.Stderr, "[detvisor-compose] warning: deleting %q: %v\n", name, err)
			}
		}
	}()

	// Catch SIGINT/SIGTERM and propagate to runsc (which forwards signals to
	// managed containers). The deferred teardown above runs when Up() returns
	// normally. On abrupt signal, the caller may need to run `down` to clean
	// up any containers left running. os.Exit bypasses defers intentionally to
	// avoid double-delete races.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		sig := <-sigCh
		fmt.Printf("\n[detvisor-compose] received %v; run 'detvisor-compose down' to clean up\n", sig)
		code := 130
		if sig == syscall.SIGTERM {
			code = 143
		}
		os.Exit(code)
	}()

	// Create and start the root (sandbox) container.
	fmt.Printf("[detvisor-compose] creating sandbox root container %q\n", rootID)
	if err := drvCfg.Create(rootID, bundleDirs[rootID]); err != nil {
		return fmt.Errorf("creating root container %q: %w", rootID, err)
	}
	launched = append(launched, rootID)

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

	startService := func(name string) {
		go func() {
			fmt.Printf("[detvisor-compose] starting service %q\n", name)
			// StartStreaming forwards the container's stdout/stderr live,
			// prefixed with "[<name>/stdout] " / "[<name>/stderr] ". We do not
			// capture here (the operator-facing `up` only needs the live stream);
			// the verify path captures separately.
			_, err := drvCfg.StartStreaming(name, name, false)
			if err != nil {
				fmt.Fprintf(os.Stderr, "[detvisor-compose] service %q exited with error: %v\n", name, err)
			}
			exits <- serviceExit{name: name, err: err}
		}()
	}

	startService(rootID)

	// Sub-containers.
	for i := 1; i < len(ordered); i++ {
		svc := ordered[i]
		fmt.Printf("[detvisor-compose] creating sub-container %q (sandbox=%s)\n", svc.Name, rootID)
		if err := drvCfg.Create(svc.Name, bundleDirs[svc.Name]); err != nil {
			return fmt.Errorf("creating sub-container %q: %w", svc.Name, err)
		}
		launched = append(launched, svc.Name)
		startService(svc.Name)
	}

	if opts.AbortOnExit {
		// Abort-on-exit: return as soon as the FIRST service exits. The deferred
		// teardown force-deletes all remaining (still-running) containers, which
		// stops a never-exiting server (e.g. the db). We return the first-exiting
		// service's status so the caller's exit code reflects the "job" result.
		first := <-exits
		if first.err != nil {
			return fmt.Errorf("service %q exited with error (aborting remaining services): %w", first.name, first.err)
		}
		fmt.Printf("[detvisor-compose] service %q exited; aborting remaining services\n", first.name)
		return nil
	}

	// Default: wait for ALL services to exit.
	var errs []string
	for range ordered {
		e := <-exits
		if e.err != nil {
			errs = append(errs, fmt.Sprintf("service %q: %v", e.name, e.err))
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("one or more services failed: %s", strings.Join(errs, "; "))
	}

	fmt.Println("[detvisor-compose] all services exited")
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
		if err := drvCfg.Delete(name); err != nil {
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

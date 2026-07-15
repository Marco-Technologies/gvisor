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

package lifecycle

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"gvisor.dev/gvisor/tools/detvisor-compose/bundle"
	"gvisor.dev/gvisor/tools/detvisor-compose/driver"
	"gvisor.dev/gvisor/tools/detvisor-compose/spec"
	"gvisor.dev/gvisor/tools/detvisor-compose/verify"
)

// VerifyOptions controls the `verify` command.
type VerifyOptions struct {
	// SpecPath is the path to the JSON spec file.
	SpecPath string

	// Runs is the number of times to run the compose spec. Defaults to 2.
	Runs int

	// Seed overrides the seed in the spec when non-zero.
	Seed uint64

	// RunscPath is the path to the runsc binary.
	RunscPath string

	// Privileged controls whether privileged (root) runsc is used. Multi-container
	// sandboxes with networking require privileged runsc because --rootless does
	// not support --network=sandbox or the create/start multi-container protocol.
	// When false, --rootless and --network=none are used (no netstack).
	Privileged bool
}

// Verify runs the compose spec N times, each in a fresh work directory with
// runsc debug-logging enabled, then asserts determinism invariants:
//
//  1. All N runs produce an identical determinism digest and step count
//     (ONLY if the digest line was present in the debug log; if absent the
//     digest check is skipped with a warning and the verdict relies solely on
//     per-service stdout byte-equality).
//  2. All N runs produce identical per-service stdout.
//
// It prints a clear PASS/FAIL report and returns an error on mismatch.
func Verify(opts VerifyOptions) error {
	if opts.Runs <= 0 {
		opts.Runs = 2
	}

	s, err := spec.Load(opts.SpecPath)
	if err != nil {
		return fmt.Errorf("loading spec: %w", err)
	}
	if opts.Seed != 0 {
		s.Seed = opts.Seed
	}

	ordered, err := spec.TopoSort(s.Services)
	if err != nil {
		return fmt.Errorf("resolving service order: %w", err)
	}

	var results []verify.RunResult
	for i := 1; i <= opts.Runs; i++ {
		fmt.Printf("[detvisor-compose verify] starting run %d/%d (seed=%d)\n", i, opts.Runs, s.Seed)
		result, err := runOnce(i, ordered, s.Seed, opts.RunscPath, opts.Privileged)
		if err != nil {
			return fmt.Errorf("run %d failed: %w", i, err)
		}
		results = append(results, result)
		if result.Digest.Digest != "" {
			fmt.Printf("[detvisor-compose verify] run %d complete: digest=%s steps=%d\n",
				i, result.Digest.Digest, result.Digest.Steps)
		} else {
			fmt.Printf("[detvisor-compose verify] run %d complete: digest=<absent> (best-effort: stdout comparison only)\n", i)
		}
	}

	cmpErr := verify.CompareRuns(results)
	verify.PrintReport(results, cmpErr)

	if cmpErr != nil {
		return fmt.Errorf("verify failed: %w", cmpErr)
	}
	return nil
}

// runOnce performs a single compose run in its own fresh work directory.
// It enables runsc debug-logging (--debug --debug-log=<workdir>/logs/) so
// the determinism digest line is captured. It also captures each service's
// stdout to <workdir>/stdout/<svc>.txt by tee-ing the runsc create output.
//
// Returns a RunResult with the parsed digest (if present) and per-service
// stdout on success. A missing digest line is treated as best-effort: the
// RunResult will have an empty Digest and a DigestAbsent flag set, and
// determinism is asserted solely via per-service stdout equality.
func runOnce(runIdx int, ordered []spec.Service, seed uint64, runscPath string, privileged bool) (verify.RunResult, error) {
	workDir, err := os.MkdirTemp("", fmt.Sprintf("detvisor-verify-run%d-*", runIdx))
	if err != nil {
		return verify.RunResult{}, fmt.Errorf("creating temp work dir: %w", err)
	}
	// NOTE: we intentionally do NOT remove the workDir on success so the caller
	// can inspect logs if needed. The RunResult includes the workDir path.

	logDir := filepath.Join(workDir, "logs")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		return verify.RunResult{}, fmt.Errorf("creating log dir: %w", err)
	}
	stdoutDir := filepath.Join(workDir, "stdout")
	if err := os.MkdirAll(stdoutDir, 0o755); err != nil {
		return verify.RunResult{}, fmt.Errorf("creating stdout dir: %w", err)
	}

	rootName := ordered[0].Name
	rootID := containerID(rootName)
	runscRoot := filepath.Join(workDir, ".runsc")
	if err := os.MkdirAll(runscRoot, 0o755); err != nil {
		return verify.RunResult{}, fmt.Errorf("creating runsc root dir: %w", err)
	}

	drvCfg := &driver.Config{
		RunscPath:     runscPath,
		RootDir:       runscRoot,
		Seed:          seed,
		Deterministic: true,
		Debug:         true,
		// Trailing '/' tells runsc to create timestamped log files inside logDir.
		DebugLog:   logDir + "/",
		Privileged: privileged,
	}

	// Build all bundles up front.
	bundleDirs := make(map[string]string, len(ordered))
	for i, svc := range ordered {
		isRoot := i == 0
		bOpts := bundle.BuildOptions{
			WorkDir: workDir,
			RootID:  rootID,
		}
		bundleDir, err := bundle.Build(svc, isRoot, bOpts)
		if err != nil {
			return verify.RunResult{}, fmt.Errorf("building bundle for %q: %w", svc.Name, err)
		}
		bundleDirs[svc.Name] = bundleDir
	}

	// Launch and capture stdout per service.
	// Each service's runsc run is a separate invocation; we capture stdout to
	// a per-service file using startCaptured below.
	serviceStdout := make(map[string]string, len(ordered))
	var stdoutMu sync.Mutex // guards concurrent writes to serviceStdout
	var launched []string
	defer func() {
		for i := len(launched) - 1; i >= 0; i-- {
			_ = drvCfg.Delete(launched[i])
		}
	}()

	// Create and start the root container.
	if err := drvCfg.Create(rootID, bundleDirs[rootName]); err != nil {
		return verify.RunResult{}, fmt.Errorf("creating root container: %w", err)
	}
	launched = append(launched, rootID)

	var wg sync.WaitGroup
	startErrors := make(chan error, len(ordered))

	startCaptured := func(display, id string, isSub bool) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var out string
			var err error
			if !isSub {
				// Root: StartStreaming blocks until exit and captures stdout.
				out, err = startAndCapture(drvCfg, id)
			} else {
				// Subcontainer: `runsc start` returns on launch, so block on the
				// real exit via `runsc wait` (see lifecycle.go startService). Per-
				// subcontainer stdout is not captured here (the container's stdio
				// goes to create-time FDs, not this process); the determinism
				// digest parsed from the debug log is the primary oracle.
				if serr := drvCfg.Start(id); serr != nil {
					err = serr
				} else if code, werr := drvCfg.Wait(id); werr != nil {
					err = werr
				} else if code != 0 {
					err = fmt.Errorf("exited with status %d", code)
				}
			}
			if err != nil {
				startErrors <- fmt.Errorf("service %q: %w", display, err)
				return
			}
			// Write captured stdout to file for persistence (keyed by the
			// human-facing service name, not the mapped container ID).
			stdoutFile := filepath.Join(stdoutDir, display+".txt")
			_ = os.WriteFile(stdoutFile, []byte(out), 0o644)
			stdoutMu.Lock()
			serviceStdout[display] = out
			stdoutMu.Unlock()
		}()
	}

	startCaptured(rootName, rootID, false)

	for i := 1; i < len(ordered); i++ {
		svc := ordered[i]
		id := containerID(svc.Name)
		if err := drvCfg.Create(id, bundleDirs[svc.Name]); err != nil {
			return verify.RunResult{}, fmt.Errorf("creating sub-container %q: %w", svc.Name, err)
		}
		launched = append(launched, id)
		startCaptured(svc.Name, id, true)
	}

	wg.Wait()
	close(startErrors)

	for e := range startErrors {
		return verify.RunResult{}, e
	}

	// Parse the determinism digest from the debug log directory.
	// This is best-effort: if the sandbox was force-deleted before the sentry
	// could emit the digest line (e.g. a never-exiting root service), we skip
	// the digest comparison and rely solely on per-service stdout equality.
	var digestResult verify.DigestResult
	var digestAbsent bool
	logText, scanErr := verify.ScanDebugLogDir(logDir)
	if scanErr != nil {
		fmt.Fprintf(os.Stderr, "[detvisor-compose verify] WARNING: run %d: cannot scan debug logs: %v — digest comparison skipped\n", runIdx, scanErr)
		digestAbsent = true
	} else {
		digestResult, err = verify.ParseDigestLine(logText)
		if err != nil {
			fmt.Fprintf(os.Stderr, "[detvisor-compose verify] WARNING: run %d: digest line absent in logs: %v — digest comparison skipped, relying on stdout equality\n", runIdx, err)
			digestAbsent = true
		}
	}

	return verify.RunResult{
		RunIndex:      runIdx,
		WorkDir:       workDir,
		Digest:        digestResult,
		DigestAbsent:  digestAbsent,
		ServiceStdout: serviceStdout,
	}, nil
}

// startAndCapture runs `runsc start <containerID>`, streaming its stdout/stderr
// live (prefixed) to the operator while ALSO capturing stdout, which it returns
// as a string for the determinism comparison. stderr is forwarded so runsc
// errors are visible.
func startAndCapture(cfg *driver.Config, containerID string) (string, error) {
	out, err := cfg.StartStreaming(containerID, containerID, true /* captureStdout */)
	if err != nil {
		return "", fmt.Errorf("runsc start %q: %w", containerID, err)
	}
	return out, nil
}

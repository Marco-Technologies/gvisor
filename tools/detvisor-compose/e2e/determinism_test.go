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

// Package e2e contains the end-to-end determinism test for detvisor-compose.
//
// WHY THIS TEST IS GATED ON DETVISOR_E2E_PRIVILEGED=1:
//
// runsc --rootless does NOT support:
//  1. The multi-container create/start protocol ("Rootless mode not supported
//     with create") — so any spec with more than one service cannot be
//     launched rootless.
//  2. --network=sandbox (the in-sandbox netstack) — so services cannot reach
//     each other via 127.0.0.1 in rootless mode (runsc errors: "sandbox
//     network isn't supported with --rootless").
//
// Multi-container networking determinism therefore requires privileged (root)
// runsc. This is an environment constraint, not a code limitation — the code
// is correct and fully functional under privileged runsc.
//
// The test is structured as a real `go test` target so it participates in the
// normal build graph and is inert (skipped) in CI environments that don't
// have privileged runsc. To run it manually:
//
//	DETVISOR_E2E_PRIVILEGED=1 go test ./tools/detvisor-compose/e2e/...
//
// or via bazel (the target is tagged "manual" so it's excluded from wildcard
// runs):
//
//	DETVISOR_E2E_PRIVILEGED=1 bazel test //tools/detvisor-compose/e2e:e2e_test
package e2e

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

// TestDeterminismE2E shells out to the e2e bash script and asserts it exits 0
// (PASS) or that it prints "SKIP" (which the script signals via exit 0 too).
//
// The test is unconditionally skipped unless DETVISOR_E2E_PRIVILEGED=1 is set.
// See package doc for the rationale.
func TestDeterminismE2E(t *testing.T) {
	if os.Getenv("DETVISOR_E2E_PRIVILEGED") != "1" {
		t.Skip("skipping e2e test: set DETVISOR_E2E_PRIVILEGED=1 to run " +
			"(requires root + privileged runsc + docker)")
	}

	// Locate the shell script. Try several strategies in order:
	//   1. DETVISOR_E2E_SCRIPT env var (explicit override)
	//   2. Adjacent to this file (direct `go test` invocation from the source tree)
	//   3. Bazel runfiles path (TEST_SRCDIR / TEST_WORKSPACE)
	script := os.Getenv("DETVISOR_E2E_SCRIPT")
	if script == "" {
		_, thisFile, _, ok := runtime.Caller(0)
		if ok {
			candidate := filepath.Join(filepath.Dir(thisFile), "determinism_test.sh")
			if _, err := os.Stat(candidate); err == nil {
				script = candidate
			}
		}
	}
	if script == "" {
		// Bazel runfiles: TEST_SRCDIR/<workspace>/tools/detvisor-compose/e2e/determinism_test.sh
		if srcDir := os.Getenv("TEST_SRCDIR"); srcDir != "" {
			ws := os.Getenv("TEST_WORKSPACE")
			if ws == "" {
				ws = "gvisor"
			}
			candidate := filepath.Join(srcDir, ws, "tools", "detvisor-compose", "e2e", "determinism_test.sh")
			if _, err := os.Stat(candidate); err == nil {
				script = candidate
			}
		}
	}
	if script == "" {
		t.Fatal("determinism_test.sh not found; set DETVISOR_E2E_SCRIPT or run from the source tree")
	}

	cmd := exec.Command("bash", script)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	// Pass through environment so DETVISOR_RUNSC, DETVISOR_COMPOSE, etc. work.
	cmd.Env = os.Environ()

	if err := cmd.Run(); err != nil {
		t.Errorf("e2e test script failed: %v", err)
	}
}

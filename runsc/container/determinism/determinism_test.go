// Copyright 2026 The gVisor Authors.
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

// Package determinism contains the canonical end-to-end check that DetVisor's
// deterministic simulation mode (--deterministic/--seed) yields byte-identical
// execution for a given seed. It is intentionally a tiny, isolated, fast
// go_test target so it can be run on its own as the "is determinism working?"
// smoke test, separate from the large //runsc/container:container_test target.
package determinism

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"gvisor.dev/gvisor/pkg/log"
	"gvisor.dev/gvisor/pkg/test/testutil"
	"gvisor.dev/gvisor/runsc/config"
	"gvisor.dev/gvisor/runsc/container"
	"gvisor.dev/gvisor/runsc/flag"
	"gvisor.dev/gvisor/runsc/specutils"
)

func TestMain(m *testing.M) {
	config.RegisterFlags(flag.CommandLine)
	log.SetLevel(log.Debug)
	if err := testutil.ConfigureExePath(); err != nil {
		panic(err.Error())
	}
	// Re-exec into a new user namespace as (mapped) root so the test can
	// create/start a sandbox without --rootless, matching the idiom used by
	// runsc/container:container_test.
	if err := specutils.MaybeRunAsRoot(); err != nil {
		fmt.Fprintf(os.Stderr, "Error running as root: %v", err)
		os.Exit(123)
	}
	os.Exit(m.Run())
}

// detConfig builds a TestConfig with deterministic mode enabled for the given
// seed.
func detConfig(t *testing.T, seed uint64) *config.Config {
	conf := testutil.TestConfig(t)
	// TestConfig already sets Network=NetworkNone; do NOT enable rootless.
	conf.Deterministic = true
	conf.DetSeed = seed
	return conf
}

// runWorkloadCaptureOutput runs a fresh container that reads nondeterministic
// inputs (entropy + time) and writes them to a host-visible file, then returns
// the file's contents.
//
// We capture output via a file in the bind-mounted scratch dir rather than a
// pipe/console: the init process's stdio is wired to the test process's own
// stdio by the container API, so a file is the simplest, most robust way to
// recover exactly what the guest produced.
func runWorkloadCaptureOutput(t *testing.T, conf *config.Config) []byte {
	t.Helper()

	// A unique output path per invocation under the scratch dir, which
	// NewSpecWithArgs bind-mounts into the guest read-write.
	outDir, err := os.MkdirTemp(testutil.TmpDir(), "det-out")
	if err != nil {
		t.Fatalf("error creating output dir: %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(outDir) })
	outFile := filepath.Join(outDir, "out.txt")

	// Workload reads two sources of nondeterminism and prints them:
	//   - 16 bytes of entropy from /dev/urandom (seeded ChaCha8 in det mode), and
	//   - the wall-clock seconds (virtual fixed epoch in det mode).
	// od, date and sh are coreutils/busybox staples present in the test rootfs
	// (the container root is the host filesystem "/"), and are exactly the
	// commands used to validate det mode by hand.
	script := fmt.Sprintf(
		"{ od -An -tx1 -N16 /dev/urandom; date -u +%%s; } > %q", outFile)
	spec := testutil.NewSpecWithArgs("sh", "-c", script)

	_, bundleDir, cleanup, err := testutil.SetupContainer(spec, conf)
	if err != nil {
		t.Fatalf("error setting up container: %v", err)
	}
	defer cleanup()

	args := container.Args{
		ID:        testutil.RandomContainerID(),
		Spec:      spec,
		BundleDir: bundleDir,
		Attached:  true,
	}
	ws, err := container.Run(conf, args)
	if err != nil {
		t.Fatalf("error running container: %v", err)
	}
	if !ws.Exited() || ws.ExitStatus() != 0 {
		t.Fatalf("workload failed, waitStatus: %v", ws)
	}

	out, err := os.ReadFile(outFile)
	if err != nil {
		t.Fatalf("error reading workload output: %v", err)
	}
	if len(out) == 0 {
		t.Fatal("workload produced no output")
	}
	return out
}

// TestDeterministicReproducible proves the core DST property: two separate
// sandbox runs with the same seed produce byte-identical output, even though
// the workload reads entropy and the clock.
func TestDeterministicReproducible(t *testing.T) {
	const seed = 12345
	first := runWorkloadCaptureOutput(t, detConfig(t, seed))
	second := runWorkloadCaptureOutput(t, detConfig(t, seed))

	if string(first) != string(second) {
		t.Errorf("same-seed runs differ; determinism broken\nfirst:\n%s\nsecond:\n%s",
			first, second)
	} else {
		t.Logf("same-seed output (byte-identical across runs):\n%s", first)
	}
}

// TestDifferentSeedDiffers proves the seed actually drives nondeterministic
// inputs: two runs with different seeds must differ. The virtual clock uses a
// fixed epoch regardless of seed, so the difference is guaranteed by the
// entropy bytes; the asserted-on output includes both, which is sufficient.
func TestDifferentSeedDiffers(t *testing.T) {
	a := runWorkloadCaptureOutput(t, detConfig(t, 12345))
	b := runWorkloadCaptureOutput(t, detConfig(t, 99999))

	if string(a) == string(b) {
		t.Errorf("different-seed runs produced identical output; seed has no effect\noutput:\n%s", a)
	} else {
		t.Logf("different seeds differ as expected\nseed 12345:\n%s\nseed 99999:\n%s", a, b)
	}
}

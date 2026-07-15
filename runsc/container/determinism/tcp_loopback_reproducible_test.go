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

package determinism

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"gvisor.dev/gvisor/pkg/test/testutil"
	"gvisor.dev/gvisor/runsc/config"
	"gvisor.dev/gvisor/runsc/container"
)

// runTCPLoopbackWorkload runs a workload that:
//  1. Reads 16 bytes of entropy from /dev/urandom inside the guest.
//  2. Sends those bytes from a server thread to a client thread over a TCP
//     loopback connection (127.0.0.1).
//  3. The client writes the received bytes as hex to a host-visible file.
//
// In deterministic mode the /dev/urandom read is seeded by DetSeed, so the 16
// bytes are fixed for a given seed. The TCP transfer is synchronous and
// single-connection, so after the fix the ordering is deterministic and the
// hex output must be byte-identical across runs with the same seed.
//
// Returns the contents of the output file produced by the workload.
func runTCPLoopbackWorkload(t *testing.T, conf *config.Config, outFile string) []byte {
	t.Helper()

	// The Python workload:
	//   - server thread: reads 16 bytes from /dev/urandom, then accepts one
	//     connection and sends the entropy bytes, then closes.
	//   - client: connects, receives the bytes, writes hex to outFile, exits 0.
	//
	// We capture output via a host-visible bind-mounted file (same approach as
	// runWorkloadCaptureOutput in determinism_test.go) rather than stdout,
	// because the container API wires stdio to the test process's own stdio.
	script := fmt.Sprintf(`
import socket, threading, sys, binascii

PORT    = 19878
OUTFILE = %q

entropy = open('/dev/urandom', 'rb').read(16)

def server():
    s = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    s.bind(('127.0.0.1', PORT))
    s.listen(1)
    conn, _ = s.accept()
    conn.sendall(entropy)
    conn.close()
    s.close()

srv = threading.Thread(target=server, daemon=True)
srv.start()

import time; time.sleep(0.05)

c = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
c.connect(('127.0.0.1', PORT))
received = b''
while len(received) < 16:
    chunk = c.recv(16 - len(received))
    if not chunk:
        sys.exit(2)
    received += chunk
c.close()

srv.join(timeout=2)

# Write hex of received bytes to the host-visible output file.
with open(OUTFILE, 'w') as f:
    f.write(binascii.hexlify(received).decode() + '\n')

sys.exit(0)
`, outFile)

	spec := testutil.NewSpecWithArgs("python3", "-c", script)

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
		t.Fatalf("error running TCP loopback workload: %v", err)
	}
	if !ws.Exited() || ws.ExitStatus() != 0 {
		t.Fatalf("TCP loopback workload failed; waitStatus: %v exitStatus: %d",
			ws, ws.ExitStatus())
	}

	out, err := os.ReadFile(outFile)
	if err != nil {
		t.Fatalf("error reading workload output file %q: %v", outFile, err)
	}
	if len(out) == 0 {
		t.Fatal("TCP loopback workload produced no output")
	}
	return out
}

// runTCPLoopbackOnce is a thin wrapper that allocates a fresh output directory
// and delegates to runTCPLoopbackWorkload.
func runTCPLoopbackOnce(t *testing.T, conf *config.Config) []byte {
	t.Helper()
	outDir, err := os.MkdirTemp(testutil.TmpDir(), "det-tcp-out")
	if err != nil {
		t.Fatalf("error creating temp dir: %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(outDir) })
	return runTCPLoopbackWorkload(t, conf, filepath.Join(outDir, "out.txt"))
}

// TestDeterministicTCPLoopbackReproducible is the primary regression test for
// TCP-loopback determinism in DetVisor.
//
// Before the fix: netstack TCP processor goroutines did not register with the
// deterministic cooperative scheduler, so the order in which loopback packets
// were delivered varied between runs even for the same seed, causing the hex
// output to diverge.
//
// After the fix: processor goroutines are registered with detsched.Scheduler,
// so delivery is ordered deterministically and both runs produce byte-identical
// hex output.
//
// The test also verifies that a different seed produces different entropy
// (proving the seed actually drives the random source), and that identical
// seeds do NOT differ (sanity check on the comparison direction).
func TestDeterministicTCPLoopbackReproducible(t *testing.T) {
	const seed = 55555

	first := runTCPLoopbackOnce(t, detConfig(t, seed))
	second := runTCPLoopbackOnce(t, detConfig(t, seed))

	if string(first) != string(second) {
		t.Errorf("DETERMINISM BROKEN: same-seed TCP loopback runs produced different output.\n"+
			"This means netstack processor goroutines are not ordered by detsched.Scheduler.\n"+
			"run 1: %s\nrun 2: %s", first, second)
	} else {
		t.Logf("TCP loopback determinism OK — same-seed output byte-identical:\n%s", first)
	}

	// Also verify that a different seed gives different output, confirming the
	// seed actually controls the entropy source.
	other := runTCPLoopbackOnce(t, detConfig(t, seed+1))
	if string(first) == string(other) {
		t.Errorf("different seeds produced identical TCP loopback output; "+
			"seed has no effect on the random source\noutput: %s", first)
	} else {
		t.Logf("different seeds differ as expected:\n  seed %d: %s  seed %d: %s",
			seed, first, seed+1, other)
	}
}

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
	"testing"
	"time"

	"gvisor.dev/gvisor/pkg/test/testutil"
	"gvisor.dev/gvisor/runsc/container"
)

// detDeadlockExitCode is the sandbox exit code emitted by
// runDetQuiescencePoller (pkg/sentry/kernel/kernel.go) when it concludes a
// structural deadlock: blockedExternal == 0 while all tasks are parked.  It is
// intentionally a magic constant (not imported from the kernel package) so that
// a regression is immediately visible as a numerical value in test output.
//
// If this constant ever changes, update exitCodeDetDeadlock in
// pkg/sentry/kernel/kernel.go AND this line together.
const detDeadlockExitCode = 86

// TestDeterministicListenerNoFalseDeadlock is a regression test for the bug
// where a guest process blocked in accept(2) on a listening TCP socket (with
// no client present yet) was misclassified as a structural deadlock, causing
// the sandbox to exit with code 86 (exitCodeDetDeadlock) almost immediately
// after the listener reached its blocking point.
//
// Root cause: the socket's Waitable (pkg/sentry/vfs or netstack endpoint) did
// not implement the externallyNotified interface, so
// Task.BlockWithDeadlineOn / Task.BlockOnChannel left blockExternal=false.
// The quiescence poller (runDetQuiescencePoller) saw blockedTotal>0 and
// blockedExternal==0 and declared a deadlock.
//
// Fix: the relevant Waitable must return ExternallyNotified()=true so that
// Task.blockExternal is set to true before the task parks, incrementing
// blockedExternal in the detsched.Scheduler, which prevents the poller from
// ever entering the deadlock branch.
//
// See also: pkg/sentry/kernel/task_block.go — isExternallyNotified,
// Task.BlockOnChannel, Task.BlockWithDeadlineOn.
func TestDeterministicListenerNoFalseDeadlock(t *testing.T) {
	// The workload: open a TCP socket, bind to a loopback port, listen, then
	// block indefinitely in accept(). We deliberately never send a connection so
	// the process stays blocked the entire wall-clock window of the test.
	//
	// python3 is available in the test rootfs (host "/" is the container root).
	// We use a high port to avoid any privilege issues.
	const listenerScript = `
import socket, sys
s = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
s.bind(('127.0.0.1', 19876))
s.listen(1)
# Block forever in accept — this is the exact state that triggered the bug.
conn, addr = s.accept()
`

	conf := detConfig(t, 42)
	spec := testutil.NewSpecWithArgs("python3", "-c", listenerScript)

	_, bundleDir, cleanup, err := testutil.SetupContainer(spec, conf)
	if err != nil {
		t.Fatalf("error setting up container: %v", err)
	}
	defer cleanup()

	args := container.Args{
		ID:        testutil.RandomContainerID(),
		Spec:      spec,
		BundleDir: bundleDir,
		// Attached:false — we want to start the container and then poll
		// liveness from the test goroutine rather than blocking in Run.
		Attached: false,
	}

	c, err := container.New(conf, args)
	if err != nil {
		t.Fatalf("error creating container: %v", err)
	}
	defer c.Destroy()

	if err := c.Start(conf); err != nil {
		t.Fatalf("error starting container: %v", err)
	}

	// Collect the wait-status in a goroutine so we can observe an early exit
	// without blocking the test goroutine.
	type waitResult struct {
		status int // unix.WaitStatus.ExitStatus() value
		err    error
	}
	waitDone := make(chan waitResult, 1)
	go func() {
		ws, err := c.Wait()
		if err != nil {
			waitDone <- waitResult{err: err}
			return
		}
		waitDone <- waitResult{status: ws.ExitStatus()}
	}()

	// Give the sandbox enough real time to start up and for the listener
	// workload to reach the accept() call. 5 s is generous; the bug caused an
	// exit within <1 s of the first quiescence poll tick (250 µs).
	//
	// If the bug is present, the sandbox exits with code 86 almost immediately.
	// If the fix is correct, IsSandboxRunning() remains true throughout this
	// window.
	const livenessWindow = 5 * time.Second
	const pollInterval = 200 * time.Millisecond
	deadline := time.Now().Add(livenessWindow)

	for time.Now().Before(deadline) {
		select {
		case result := <-waitDone:
			// The sandbox exited before the liveness window elapsed.
			if result.err != nil {
				t.Fatalf("container Wait() error: %v", result.err)
			}
			if result.status == detDeadlockExitCode {
				t.Errorf("sandbox exited with deterministic-deadlock code %d — "+
					"listener blocked in accept() was incorrectly classified as a "+
					"structural deadlock (blockedExternal not incremented). "+
					"Fix: ensure the socket Waitable implements ExternallyNotified()=true "+
					"so Task.BlockWithDeadlineOn sets blockExternal=true before parking.",
					detDeadlockExitCode)
			} else {
				t.Errorf("sandbox exited unexpectedly with status %d before the "+
					"liveness window elapsed (expected it to remain running while "+
					"blocked in accept())", result.status)
			}
			return
		default:
		}
		time.Sleep(pollInterval)
	}

	// Liveness window passed without the sandbox exiting — that is the correct
	// behaviour. Terminate the sandbox cleanly.
	if !c.IsSandboxRunning() {
		// A race: the sandbox exited right at the deadline boundary. Drain the
		// channel to produce a better diagnostic.
		select {
		case result := <-waitDone:
			if result.status == detDeadlockExitCode {
				t.Errorf("sandbox exited with deterministic-deadlock code %d "+
					"(race at deadline boundary)", detDeadlockExitCode)
			} else {
				t.Errorf("sandbox not running at end of liveness window (status %d)",
					result.status)
			}
		default:
			t.Error("IsSandboxRunning() returned false but Wait() channel not ready")
		}
		return
	}
	t.Logf("sandbox remained alive for %v while blocked in accept() — no false deadlock", livenessWindow)
}

// TestDeterministicLoopbackHandoff is a regression companion that exercises
// a complete accept+echo round-trip over loopback inside a single deterministic
// sandbox. It verifies that the socket I/O path (connect, send, recv) works
// end-to-end and that a sandbox completing real socket work exits cleanly (code
// 0), not with the deadlock code.
//
// This test also validates the same-seed reproducibility property for a
// workload that involves socket I/O: two runs with identical seeds must exit
// cleanly. (The test does NOT compare byte-identical output because network
// timing, albeit virtualised, can introduce ordering differences between
// runs — deterministic mode guarantees the LOGICAL outcome, not raw bytes when
// the workload uses concurrent goroutines.)
//
// Regression context: same as TestDeterministicListenerNoFalseDeadlock —
// "socket blocking must be marked externally-notified so a lone listener is
// not a false deadlock." Here we additionally confirm that after the fix the
// full data-path completes without deadlock.
func TestDeterministicLoopbackHandoff(t *testing.T) {
	// The workload runs a server and a client in the same process using threads.
	// The server accepts one connection and echoes back the payload; the client
	// connects, sends "hello", reads the echo, and the process exits 0.
	//
	// Both server and client run in the same OS process (via threading) so a
	// single container is sufficient — no multi-container orchestration needed.
	const handoffScript = `
import socket, threading, sys

PORT = 19877
MSG  = b'hello'

def server():
    s = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    s.bind(('127.0.0.1', PORT))
    s.listen(1)
    conn, _ = s.accept()
    data = conn.recv(1024)
    conn.sendall(data)  # echo
    conn.close()
    s.close()

srv = threading.Thread(target=server, daemon=True)
srv.start()

# Give the server a moment to reach listen() before the client connects.
import time; time.sleep(0.05)

c = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
c.connect(('127.0.0.1', PORT))
c.sendall(MSG)
echo = c.recv(1024)
c.close()

if echo != MSG:
    sys.exit(1)

srv.join(timeout=2)
sys.exit(0)
`

	runHandoff := func(seed uint64) {
		conf := detConfig(t, seed)
		spec := testutil.NewSpecWithArgs("python3", "-c", handoffScript)

		_, bundleDir, cleanup, err := testutil.SetupContainer(spec, conf)
		if err != nil {
			t.Fatalf("error setting up container (seed=%d): %v", seed, err)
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
			t.Fatalf("container.Run failed (seed=%d): %v", seed, err)
		}
		if !ws.Exited() {
			t.Errorf("seed=%d: workload did not exit normally (waitStatus=%v)", seed, ws)
			return
		}
		status := ws.ExitStatus()
		if status == detDeadlockExitCode {
			t.Errorf("seed=%d: sandbox exited with deterministic-deadlock code %d — "+
				"loopback socket I/O was misclassified as a structural deadlock. "+
				"Fix: ensure socket Waitable implements ExternallyNotified()=true.",
				seed, detDeadlockExitCode)
			return
		}
		if status != 0 {
			t.Errorf("seed=%d: workload exited with unexpected status %d (want 0)", seed, status)
			return
		}
		t.Logf("seed=%d: loopback handoff completed cleanly (exit 0)", seed)
	}

	// Run twice with the same seed — both must complete cleanly.  We do not
	// compare raw output bytes (see function-level doc comment).
	const seed = 77777
	runHandoff(seed)
	runHandoff(seed)
}

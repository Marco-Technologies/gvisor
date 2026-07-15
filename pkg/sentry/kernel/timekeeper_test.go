// Copyright 2018 The gVisor Authors.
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

package kernel

import (
	"testing"
	"time"

	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/sentry/contexttest"
	"gvisor.dev/gvisor/pkg/sentry/ktime"
	"gvisor.dev/gvisor/pkg/sentry/pgalloc"
	sentrytime "gvisor.dev/gvisor/pkg/sentry/time"
	"gvisor.dev/gvisor/pkg/sentry/usage"
)

// mockClocks is a sentrytime.Clocks that simply returns the times in the
// struct.
type mockClocks struct {
	monotonic int64
	realtime  int64
}

// Update implements sentrytime.Clocks.Update. It does nothing.
func (*mockClocks) Update() (monotonicParams sentrytime.Parameters, monotonicOk bool, realtimeParam sentrytime.Parameters, realtimeOk bool) {
	return
}

// Update implements sentrytime.Clocks.GetTime.
func (c *mockClocks) GetTime(id sentrytime.ClockID) (int64, error) {
	switch id {
	case sentrytime.Monotonic:
		return c.monotonic, nil
	case sentrytime.Realtime:
		return c.realtime, nil
	default:
		return 0, linuxerr.EINVAL
	}
}

// stateTestClocklessTimekeeper returns a test Timekeeper which has not had
// SetClocks called.
func stateTestClocklessTimekeeper(tb testing.TB) (*Timekeeper, *VDSOParamPage) {
	ctx := contexttest.Context(tb)
	mf := pgalloc.MemoryFileFromContext(ctx)
	fr, err := mf.Allocate(hostarch.PageSize, pgalloc.AllocOpts{Kind: usage.Anonymous})
	if err != nil {
		tb.Fatalf("failed to allocate memory: %v", err)
	}
	params := NewVDSOParamPage(mf, fr)
	// Initialize the monotonic/realtime timekeeperClocks exactly as
	// NewTimekeeper does, so tests that exercise tk.monotonicClock /
	// tk.realtimeClock (e.g. NewTimer) don't dereference a nil clock.
	tk := &Timekeeper{}
	tk.realtimeClock = &timekeeperClock{tk: tk, c: sentrytime.Realtime}
	tk.monotonicClock = &timekeeperClock{tk: tk, c: sentrytime.Monotonic}
	return tk, params
}

func stateTestTimekeeper(tb testing.TB) *Timekeeper {
	t, params := stateTestClocklessTimekeeper(tb)
	t.SetClocks(sentrytime.NewCalibratedClocks(), params)
	return t
}

// TestTimekeeperMonotonicZero tests that monotonic time starts at zero.
func TestTimekeeperMonotonicZero(t *testing.T) {
	c := &mockClocks{
		monotonic: 100000,
	}

	tk, params := stateTestClocklessTimekeeper(t)
	tk.SetClocks(c, params)
	defer tk.Destroy()

	now, err := tk.GetTime(sentrytime.Monotonic)
	if err != nil {
		t.Errorf("GetTime err got %v want nil", err)
	}
	if now != 0 {
		t.Errorf("GetTime got %d want 0", now)
	}

	c.monotonic += 10

	now, err = tk.GetTime(sentrytime.Monotonic)
	if err != nil {
		t.Errorf("GetTime err got %v want nil", err)
	}
	if now != 10 {
		t.Errorf("GetTime got %d want 10", now)
	}
}

// TestTimekeeperMonotonicJumpForward tests that monotonic time jumps forward
// after restore.
func TestTimekeeperMonotonicForward(t *testing.T) {
	c := &mockClocks{
		monotonic: 900000,
		realtime:  600000,
	}

	tk, params := stateTestClocklessTimekeeper(t)
	tk.restored = make(chan struct{})
	tk.saveMonotonic = 100000
	tk.saveRealtime = 400000
	tk.SetClocks(c, params)
	defer tk.Destroy()

	// The monotonic clock should jump ahead by 200000 to 300000.
	//
	// The new system monotonic time (900000) is irrelevant to what the app
	// sees.
	now, err := tk.GetTime(sentrytime.Monotonic)
	if err != nil {
		t.Errorf("GetTime err got %v want nil", err)
	}
	if now != 300000 {
		t.Errorf("GetTime got %d want 300000", now)
	}
}

// TestTimekeeperMonotonicJumpBackwards tests that monotonic time does not jump
// backwards when realtime goes backwards.
func TestTimekeeperMonotonicJumpBackwards(t *testing.T) {
	c := &mockClocks{
		monotonic: 900000,
		realtime:  400000,
	}

	tk, params := stateTestClocklessTimekeeper(t)
	tk.restored = make(chan struct{})
	tk.saveMonotonic = 100000
	tk.saveRealtime = 600000
	tk.SetClocks(c, params)
	defer tk.Destroy()

	// The monotonic clock should remain at 100000.
	//
	// The new system monotonic time (900000) is irrelevant to what the app
	// sees and we don't want to jump the monotonic clock backwards like
	// realtime did.
	now, err := tk.GetTime(sentrytime.Monotonic)
	if err != nil {
		t.Errorf("GetTime err got %v want nil", err)
	}
	if now != 100000 {
		t.Errorf("GetTime got %d want 100000", now)
	}
}

// --- DetVisor deterministic-mode Timekeeper tests (Phase 2b) ---
//
// Coverage: GetTime delegation, monotonicClock.NewTimer / realtimeClock.NewTimer
// delegation, and timer firing on AdvanceTo.
//
// What is NOT covered here (deferred to integration tests in Phase 2c/3):
//   - The full VDSO not-ready write path (requires a real MemoryFile page).
//   - AfterFunc / detTcpipTimer (requires netstack wiring; not tested here
//     because standing up a full netstack in a unit test is not warranted).
//   - Save/restore of the VirtualTimeline (det is nosave; the orchestrator
//     calls SetDeterministicTimeline again after restore — analogous to
//     SetClocks-after-restore, which the existing tests above cover).

// stateTestDetTimekeeper returns a Timekeeper with a VirtualTimeline installed.
// The timeline has monotonic=0 and realtime=detEpochNS (the fixed epoch).
// The VDSOParamPage write is exercised but the result is not checked here
// (it panics if the page cannot be accessed, which would fail the test).
func stateTestDetTimekeeper(tb testing.TB, vt *ktime.VirtualTimeline) *Timekeeper {
	tb.Helper()
	tk, params := stateTestClocklessTimekeeper(tb)
	tk.SetClocks(&mockClocks{monotonic: 1e9, realtime: 2e9}, params)
	tk.SetDeterministicTimeline(vt, params)
	return tk
}

// TestTimekeeperDetGetTime verifies that GetTime returns values from the
// VirtualTimeline after SetDeterministicTimeline is called, ignoring the
// host mockClocks values entirely.
func TestTimekeeperDetGetTime(t *testing.T) {
	const (
		initMono = int64(0)
		initReal = int64(1704067200) * int64(1e9) // 2024-01-01T00:00:00Z
		delta    = int64(5e9)                      // 5 seconds in nanoseconds
	)
	vt := ktime.NewVirtualTimeline(initMono, initReal)
	tk := stateTestDetTimekeeper(t, vt)
	defer tk.Destroy()

	// Immediately after construction — should reflect initial values.
	mono, err := tk.GetTime(sentrytime.Monotonic)
	if err != nil {
		t.Fatalf("GetTime(Monotonic) err: %v", err)
	}
	if mono != initMono {
		t.Errorf("GetTime(Monotonic) got %d, want %d", mono, initMono)
	}

	real, err := tk.GetTime(sentrytime.Realtime)
	if err != nil {
		t.Fatalf("GetTime(Realtime) err: %v", err)
	}
	if real != initReal {
		t.Errorf("GetTime(Realtime) got %d, want %d", real, initReal)
	}

	// Advance the timeline by 5 seconds.
	vt.AdvanceTo(ktime.FromNanoseconds(initMono + delta))

	mono, err = tk.GetTime(sentrytime.Monotonic)
	if err != nil {
		t.Fatalf("GetTime(Monotonic) after advance err: %v", err)
	}
	if want := initMono + delta; mono != want {
		t.Errorf("GetTime(Monotonic) after advance got %d, want %d", mono, want)
	}

	real, err = tk.GetTime(sentrytime.Realtime)
	if err != nil {
		t.Fatalf("GetTime(Realtime) after advance err: %v", err)
	}
	if want := initReal + delta; real != want {
		t.Errorf("GetTime(Realtime) after advance got %d, want %d", real, want)
	}
}

// TestTimekeeperDetGetTimeBypassesHostClocks verifies that host clock values
// are completely ignored in deterministic mode. Even if the mockClocks returns
// a large value, GetTime should return the virtual value.
func TestTimekeeperDetGetTimeBypassesHostClocks(t *testing.T) {
	const (
		initMono    = int64(0)
		initReal    = int64(1704067200) * int64(1e9)
		hostMono    = int64(999_000_000_000) // large host value, must be ignored
		hostReal    = int64(888_000_000_000)
	)
	vt := ktime.NewVirtualTimeline(initMono, initReal)

	tk, params := stateTestClocklessTimekeeper(t)
	tk.SetClocks(&mockClocks{monotonic: hostMono, realtime: hostReal}, params)
	tk.SetDeterministicTimeline(vt, params)
	defer tk.Destroy()

	mono, err := tk.GetTime(sentrytime.Monotonic)
	if err != nil {
		t.Fatalf("GetTime(Monotonic) err: %v", err)
	}
	if mono != initMono {
		t.Errorf("GetTime(Monotonic) got %d (host leaked?), want %d", mono, initMono)
	}

	real, err := tk.GetTime(sentrytime.Realtime)
	if err != nil {
		t.Fatalf("GetTime(Realtime) err: %v", err)
	}
	if real != initReal {
		t.Errorf("GetTime(Realtime) got %d (host leaked?), want %d", real, initReal)
	}
}

// testTimerListener is a ktime.Listener that records expiry counts.
type testTimerListener struct {
	expirations uint64
}

func (l *testTimerListener) NotifyTimer(exp uint64) {
	l.expirations += exp
}

// TestTimekeeperDetMonotonicTimerFiresOnAdvance verifies that a timer created
// via monotonicClock.NewTimer (the path used by task blocking timers and
// blockingTimer) fires synchronously when VirtualTimeline.AdvanceTo passes
// its deadline, and does NOT fire in real time.
func TestTimekeeperDetMonotonicTimerFiresOnAdvance(t *testing.T) {
	const (
		initMono   = int64(0)
		initReal   = int64(1704067200) * int64(1e9)
		deadlineNS = int64(10e9) // 10 seconds in nanoseconds
	)
	vt := ktime.NewVirtualTimeline(initMono, initReal)
	tk := stateTestDetTimekeeper(t, vt)
	defer tk.Destroy()

	// Create a timer on the monotonic clock via the timekeeperClock, which is
	// the same path used by task.blockingTimer and POSIX interval timers.
	listener := &testTimerListener{}
	timer := tk.monotonicClock.NewTimer(listener)
	defer timer.Destroy()

	// Arm the timer at 10s on the virtual monotonic clock.
	timer.Set(ktime.Setting{
		Enabled: true,
		Next:    ktime.FromNanoseconds(deadlineNS),
	}, nil)

	// The timer must NOT have fired yet (virtual time is still at 0).
	if listener.expirations != 0 {
		t.Fatalf("timer fired before AdvanceTo: expirations=%d", listener.expirations)
	}

	// Advance to just before the deadline — timer must still not fire.
	vt.AdvanceTo(ktime.FromNanoseconds(deadlineNS - 1))
	if listener.expirations != 0 {
		t.Errorf("timer fired before deadline: expirations=%d", listener.expirations)
	}

	// Advance past the deadline — timer must fire synchronously.
	vt.AdvanceTo(ktime.FromNanoseconds(deadlineNS))
	if listener.expirations == 0 {
		t.Errorf("timer did not fire after AdvanceTo deadline: expirations=%d", listener.expirations)
	}
}

// TestTimekeeperDetRealtimeTimerFiresOnAdvance verifies that a timer created
// via realtimeClock.NewTimer fires when AdvanceTo moves realtime past its
// deadline.
func TestTimekeeperDetRealtimeTimerFiresOnAdvance(t *testing.T) {
	const (
		initMono   = int64(0)
		initReal   = int64(1704067200) * int64(1e9)
		deadlineNS = initReal + int64(5e9) // initReal + 5 seconds
	)
	vt := ktime.NewVirtualTimeline(initMono, initReal)
	tk := stateTestDetTimekeeper(t, vt)
	defer tk.Destroy()

	listener := &testTimerListener{}
	timer := tk.realtimeClock.NewTimer(listener)
	defer timer.Destroy()

	// Arm at initReal + 5s (in realtime domain).
	timer.Set(ktime.Setting{
		Enabled: true,
		Next:    ktime.FromNanoseconds(deadlineNS),
	}, nil)

	if listener.expirations != 0 {
		t.Fatalf("realtime timer fired before AdvanceTo: expirations=%d", listener.expirations)
	}

	// AdvanceTo 5s on the monotonic axis — realtime advances lockstep.
	// Monotonic target = 5s; realtime = initReal + 5s = deadlineNS.
	vt.AdvanceTo(ktime.FromNanoseconds(int64(5e9)))
	if listener.expirations == 0 {
		t.Errorf("realtime timer did not fire after AdvanceTo: expirations=%d", listener.expirations)
	}
}

// TestTimekeeperDetTimerDoesNotFireInRealTime verifies the critical guarantee:
// a timer created in det mode must not fire merely because real wall time
// has passed. This is tested by sleeping for a short real duration while
// the VirtualTimeline is not advanced and verifying no expiry occurred.
//
// Note: SyntheticTimers NEVER fire on real time by design (they fire only in
// Store/Add calls), so this test is really confirming the delegation path.
func TestTimekeeperDetTimerDoesNotFireInRealTime(t *testing.T) {
	const (
		initMono   = int64(0)
		initReal   = int64(1704067200) * int64(1e9)
		deadlineNS = int64(1) // 1 nanosecond in virtual time — extremely soon
	)
	vt := ktime.NewVirtualTimeline(initMono, initReal)
	tk := stateTestDetTimekeeper(t, vt)
	defer tk.Destroy()

	listener := &testTimerListener{}
	timer := tk.monotonicClock.NewTimer(listener)
	defer timer.Destroy()

	// Set a 1ns deadline on virtual time — in real time this would fire
	// essentially immediately if the timer used a real host timer.
	timer.Set(ktime.Setting{
		Enabled: true,
		Next:    ktime.FromNanoseconds(deadlineNS),
	}, nil)

	// Sleep 10ms of real time — long enough for a real timer to fire.
	time.Sleep(10 * time.Millisecond)

	// The timer must NOT have fired, because virtual time was never advanced.
	if listener.expirations != 0 {
		t.Errorf("det timer fired in real time (expirations=%d) — SampledTimer path used instead of SyntheticTimer", listener.expirations)
	}

	// Now advance past the deadline and verify it fires.
	vt.AdvanceTo(ktime.FromNanoseconds(deadlineNS))
	if listener.expirations == 0 {
		t.Errorf("det timer did not fire after AdvanceTo: expirations=%d", listener.expirations)
	}
}

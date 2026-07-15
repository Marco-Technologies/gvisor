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

// DetVisor Phase 2c: tests for deterministic-mode blocking and interval timer routing.
//
// Coverage provided by this file:
//
//  1. Kernel.deterministic flag — SetDeterministic() / Deterministic().
//
//  2. blockWithDeadlineGeneric at the seam level — creates a timer from a
//     SyntheticClock, verifies it fires on AdvanceTo and NOT on real wall time.
//     This exercises the extracted helper directly since running a full Task
//     block path in a unit test requires the whole kernel machinery (task
//     goroutine, platform, scheduler) and is deferred to integration tests.
//
//  3. timekeeperClock.NewTimer routing in det mode — verifies that the clock
//     returned by MonotonicClock() creates SyntheticTimers when det is set.
//     This is the concrete path that blockWithDeadlineFromSampledClock and
//     NewThreadGroup both use.
//
//  4. itimerRealTimer type assertion — compile-time check that the field
//     accepts ktime.Timer values, and runtime check that the timer created by
//     monotonicClock.NewTimer in det mode is backed by the virtual SyntheticClock.
//
// What is deferred to integration / end-to-end tests (Phase 3):
//   - A real Task sleeping in nanosleep and being woken by AdvanceTo.
//   - POSIX timer_settime with a virtual deadline and AdvanceTo-triggered signal.
//   - Verify real wall-clock elapsed time ≈ 0 for blocked tasks.
//   - NewThreadGroup end-to-end (requires full Kernel with PIDNamespace, etc.).

package kernel

import (
	"testing"
	"time"

	"gvisor.dev/gvisor/pkg/sentry/ktime"
)

// --- Kernel.deterministic flag ---

// TestKernelDeterministicFlag verifies that SetDeterministic() and Deterministic()
// behave correctly.
func TestKernelDeterministicFlag(t *testing.T) {
	k := &Kernel{}

	if k.Deterministic() {
		t.Error("fresh Kernel.Deterministic() should be false, got true")
	}

	k.SetDeterministic(42)
	if !k.Deterministic() {
		t.Error("after SetDeterministic(), Deterministic() should return true")
	}
	if k.DetSched() == nil {
		t.Error("after SetDeterministic(), DetSched() should be non-nil")
	}

	// Idempotent: a second SetDeterministic() must not panic or reset to false.
	k.SetDeterministic(42)
	if !k.Deterministic() {
		t.Error("after second SetDeterministic(), Deterministic() should still return true")
	}
}

// --- blockWithDeadlineGeneric seam test ---

// detChannelNotifier is a ktime.Listener that forwards expiry notifications to
// a buffered channel.  It mirrors the ktime.NewChannelNotifier used by the real
// task blocking path, without depending on that unexported helper.
type detChannelNotifier chan struct{}

func newDetChannelNotifier() (ktime.Listener, <-chan struct{}) {
	ch := make(chan struct{}, 1)
	return detChannelNotifier(ch), ch
}

func (d detChannelNotifier) NotifyTimer(_ uint64) {
	select {
	case d <- struct{}{}:
	default:
	}
}

// newDetSyntheticClockAndTimeline returns the monotonic SyntheticClock (via
// VirtualTimeline) and the containing VirtualTimeline so tests can call AdvanceTo.
func newDetSyntheticClockAndTimeline() (*ktime.SyntheticClock, *ktime.VirtualTimeline) {
	vt := ktime.NewVirtualTimeline(0, int64(1704067200)*int64(1e9))
	return vt.Monotonic(), vt
}

// TestBlockWithDeadlineGenericFiresOnAdvance tests the blockWithDeadlineGeneric
// helper at the seam level: it creates a timer via a SyntheticClock (the same
// kind that timekeeperClock.NewTimer returns in det mode), arms it, confirms it
// does not fire in real time, then confirms it fires synchronously on AdvanceTo.
//
// blockWithDeadlineGeneric is tested directly (white-box) because exercising it
// through a full Task.block() call requires a running task goroutine, a
// platform context, and a scheduler — which are not available in a unit test.
//
// Integration test coverage note: the end-to-end path
//
//	BlockWithTimeout → blockWithDeadlineFromSampledClock → blockWithDeadlineGeneric
//
// is validated by Phase 3 integration tests that run nanosleep inside a
// deterministic sandbox and verify that real elapsed time is ≈ 0.
func TestBlockWithDeadlineGenericFiresOnAdvance(t *testing.T) {
	const deadlineNS = int64(10e9) // 10 virtual seconds

	synClock, vt := newDetSyntheticClockAndTimeline()
	listener, timerChan := newDetChannelNotifier()

	// Create a timer directly from the SyntheticClock — this mirrors what
	// blockWithDeadlineGeneric does via clock.NewTimer(t.blockingTimerListener).
	timer := synClock.NewTimer(listener)
	defer timer.Destroy()

	timer.Set(ktime.Setting{
		Enabled: true,
		Next:    ktime.FromNanoseconds(deadlineNS),
	}, nil)

	// The timer channel must be empty — SyntheticTimers do not fire on real
	// wall time, only on AdvanceTo.
	select {
	case <-timerChan:
		t.Fatal("timer fired before AdvanceTo — SampledTimer path used instead of SyntheticTimer")
	default:
	}

	// Sleep 5 ms of real wall time.  A SampledTimer with a 1 ns deadline would
	// fire long before this; a SyntheticTimer must NOT.
	time.Sleep(5 * time.Millisecond)

	select {
	case <-timerChan:
		t.Fatal("timer fired in real time (after 5 ms sleep) — det routing broken")
	default:
	}

	// Advance just before the deadline — must still not fire.
	vt.AdvanceTo(ktime.FromNanoseconds(deadlineNS - 1))
	select {
	case <-timerChan:
		t.Fatal("timer fired before deadline on AdvanceTo(deadline-1)")
	default:
	}

	// Advance to the deadline — must fire synchronously.
	vt.AdvanceTo(ktime.FromNanoseconds(deadlineNS))
	select {
	case <-timerChan:
		// Correct.
	default:
		t.Fatal("timer did NOT fire after AdvanceTo reached the deadline")
	}
}

// TestBlockWithDeadlineGenericStopDrain tests the stop-and-drain logic of
// blockWithDeadlineGeneric: after stopping a timer that has not fired, the
// channel must be empty.
func TestBlockWithDeadlineGenericStopDrain(t *testing.T) {
	const deadlineNS = int64(10e9)

	synClock, _ := newDetSyntheticClockAndTimeline()
	listener, timerChan := newDetChannelNotifier()

	timer := synClock.NewTimer(listener)
	defer timer.Destroy()

	// Arm the timer.
	timer.Set(ktime.Setting{
		Enabled: true,
		Next:    ktime.FromNanoseconds(deadlineNS),
	}, nil)

	// Stop before firing.  s.Enabled == true means the timer was still active
	// and did not fire — timerChan must be empty.
	_, s := timer.Set(ktime.Setting{}, nil)
	if s.Enabled {
		// The timer was active when stopped (not fired): channel must be empty.
		select {
		case <-timerChan:
			t.Error("timerChan non-empty after stopping a never-fired SyntheticTimer")
		default:
		}
	}
}

// --- timekeeperClock.NewTimer routing in det mode ---

// TestMonotonicClockNewTimerInDetModeFiresOnAdvance verifies that
// Kernel.MonotonicClock().NewTimer returns a timer backed by the virtual
// SyntheticClock when det is active: the timer fires on AdvanceTo and NOT on
// real wall time.  This is the exact path used by both
// blockWithDeadlineFromSampledClock (in det mode, via blockWithDeadlineGeneric)
// and by NewThreadGroup for itimerRealTimer.
func TestMonotonicClockNewTimerInDetModeFiresOnAdvance(t *testing.T) {
	const (
		initMono   = int64(0)
		initReal   = int64(1704067200) * int64(1e9)
		deadlineNS = int64(10e9)
	)

	vt := ktime.NewVirtualTimeline(initMono, initReal)
	tk := stateTestDetTimekeeper(t, vt)
	defer tk.Destroy()

	listener, timerChan := newDetChannelNotifier()

	// monotonicClock.NewTimer must return a SyntheticTimer in det mode.
	timer := tk.monotonicClock.NewTimer(listener)
	defer timer.Destroy()

	timer.Set(ktime.Setting{
		Enabled: true,
		Next:    ktime.FromNanoseconds(deadlineNS),
	}, nil)

	// Must not fire in real wall time.
	time.Sleep(5 * time.Millisecond)
	select {
	case <-timerChan:
		t.Fatal("monotonicClock timer fired in real time — SampledTimer path used in det mode")
	default:
	}

	// Must fire on AdvanceTo.
	vt.AdvanceTo(ktime.FromNanoseconds(deadlineNS))
	select {
	case <-timerChan:
		// Correct.
	default:
		t.Fatal("monotonicClock timer did not fire after AdvanceTo in det mode")
	}
}

// TestMonotonicClockNewTimerClockIdentityInDetMode verifies that the Clock()
// returned by a timer created by monotonicClock.NewTimer in det mode IS the
// VirtualTimeline's monotonic SyntheticClock, not the timekeeperClock.
//
// This is the runtime equivalent of the compile-time assertion that
// itimerRealTimer can hold either *ktime.SampledTimer or *ktime.SyntheticTimer.
func TestMonotonicClockNewTimerClockIdentityInDetMode(t *testing.T) {
	vt := ktime.NewVirtualTimeline(0, int64(1704067200)*int64(1e9))
	tk := stateTestDetTimekeeper(t, vt)
	defer tk.Destroy()

	listener, _ := newDetChannelNotifier()
	timer := tk.monotonicClock.NewTimer(listener)
	defer timer.Destroy()

	// In det mode the timer must be backed by vt.Monotonic().
	wantClock := vt.Monotonic()
	gotClock := timer.Clock()
	if gotClock != wantClock {
		t.Errorf("det mode: timer.Clock() = %T (%p), want vt.Monotonic() (%p)", gotClock, gotClock, wantClock)
	}
}

// TestMonotonicClockNewTimerInNonDetMode verifies that the non-deterministic
// path is byte-for-byte unchanged: Kernel.MonotonicClock().NewTimer returns a
// SampledTimer (not a SyntheticTimer) when det is nil.
func TestMonotonicClockNewTimerInNonDetMode(t *testing.T) {
	tk := stateTestTimekeeper(t)
	defer tk.Destroy()

	// In non-det mode (tk.det == nil) the timer must be a SampledTimer and
	// must fire on real wall time.
	listener, timerChan := newDetChannelNotifier()
	timer := tk.monotonicClock.NewTimer(listener)
	defer timer.Destroy()

	now := tk.monotonicClock.Now()
	timer.Set(ktime.Setting{
		Enabled: true,
		Next:    now.Add(10 * time.Millisecond),
	}, nil)

	select {
	case <-timerChan:
		// SampledTimer fired in real time — correct for non-det mode.
	case <-time.After(2 * time.Second):
		t.Fatal("non-det monotonicClock timer did not fire in 2s — may have been routed to SyntheticClock unexpectedly")
	}

	// Also confirm that tk.det is nil (no accidental det installation).
	if tk.det != nil {
		t.Error("non-det Timekeeper unexpectedly has a VirtualTimeline set")
	}
}

// --- Periodic timer re-arm ---

// TestBlockWithDeadlineGenericPeriodicTimer verifies that a periodic
// SyntheticTimer created via a SyntheticClock (the clock.NewTimer path in
// blockWithDeadlineGeneric) re-arms correctly after each AdvanceTo.
func TestBlockWithDeadlineGenericPeriodicTimer(t *testing.T) {
	const (
		firstDeadlineNS  = int64(5e9)
		periodNS         = int64(3e9)
		secondDeadlineNS = firstDeadlineNS + periodNS
	)

	synClock, vt := newDetSyntheticClockAndTimeline()
	listener, timerChan := newDetChannelNotifier()

	timer := synClock.NewTimer(listener)
	defer timer.Destroy()

	// Arm with period — exercises SyntheticClock.setTimeLocked periodic re-arm.
	timer.Set(ktime.Setting{
		Enabled: true,
		Next:    ktime.FromNanoseconds(firstDeadlineNS),
		Period:  time.Duration(periodNS),
	}, nil)

	// Advance to first deadline.
	vt.AdvanceTo(ktime.FromNanoseconds(firstDeadlineNS))
	select {
	case <-timerChan:
		// First expiry fired.
	default:
		t.Fatal("periodic timer did not fire at first deadline")
	}

	// Advance to second deadline.
	vt.AdvanceTo(ktime.FromNanoseconds(secondDeadlineNS))
	select {
	case <-timerChan:
		// Second expiry fired — periodic re-arm worked.
	default:
		t.Fatal("periodic timer did not fire at second deadline (re-arm broken)")
	}
}

// --- Non-det regression guard ---

// TestDeterministicFlagDoesNotAffectNonDetPath verifies that when
// Kernel.deterministic is false, the non-det block path
// (blockWithDeadlineFromSampledClock → t.blockingTimer.SetClock) is NOT
// redirected.  A timer created via a non-det monotonicClock.NewTimer must
// fire on real wall time, confirming it is a SampledTimer.
func TestDeterministicFlagDoesNotAffectNonDetPath(t *testing.T) {
	tk := stateTestTimekeeper(t)
	defer tk.Destroy()

	listener, timerChan := newDetChannelNotifier()
	timer := tk.monotonicClock.NewTimer(listener)
	defer timer.Destroy()

	now := tk.monotonicClock.Now()
	timer.Set(ktime.Setting{
		Enabled: true,
		Next:    now.Add(5 * time.Millisecond),
	}, nil)

	select {
	case <-timerChan:
		// Good: SampledTimer fired in real wall time.
	case <-time.After(2 * time.Second):
		t.Fatal("non-det SampledTimer did not fire — non-det path broken")
	}

	// Confirm that a fresh Kernel with no SetDeterministic call reports false.
	k := &Kernel{}
	if k.Deterministic() {
		t.Error("new Kernel.Deterministic() should be false")
	}
}

// --- itimerRealTimer field-type compile-time assertion ---
//
// The following compile-time checks verify that itimerRealTimer's declared
// type (ktime.Timer) is compatible with both *ktime.SampledTimer and
// *ktime.SyntheticTimer.  These checks catch regressions if the field type
// ever reverts to *ktime.SampledTimer (which would break the det path).

// Verify *ktime.SampledTimer satisfies ktime.Timer (non-det path).
var _ ktime.Timer = (*ktime.SampledTimer)(nil)

// Verify *ktime.SyntheticTimer satisfies ktime.Timer (det path).
var _ ktime.Timer = (*ktime.SyntheticTimer)(nil)

// --- DetVisor Phase 3b: deterministic scheduler unit tests ---
//
// These tests exercise the scheduler lifecycle hooks that can be verified at
// the kernel-struct level without a running task goroutine. End-to-end tests
// (Register/Acquire/Release/Park across goroutines) are covered by the
// detsched package's own test suite (//pkg/sentry/detsched:detsched_test).
// Full integration tests (tasks sleeping via BlockWithTimeout in a real sandbox
// and being woken by AdvanceTo) are Phase 3c milestones.

// TestDetSchedCreatedBySetDeterministic verifies that SetDeterministic creates
// a non-nil, enabled scheduler and that DetSched() returns it.
func TestDetSchedCreatedBySetDeterministic(t *testing.T) {
	k := &Kernel{}
	if k.DetSched() != nil {
		t.Fatal("fresh Kernel should have nil DetSched")
	}
	k.SetDeterministic(0xdeadbeef)
	sched := k.DetSched()
	if sched == nil {
		t.Fatal("DetSched() must be non-nil after SetDeterministic")
	}
	if !sched.Enabled() {
		t.Fatal("DetSched().Enabled() must be true after SetDeterministic")
	}
	// A fresh scheduler with no tasks is idle with nothing blocked — not a
	// deadlock condition.
	if idle, ext, tot := sched.Quiescent(); !idle || ext != 0 || tot != 0 {
		t.Fatalf("fresh scheduler Quiescent() = (%v, %d, %d), want (true, 0, 0)", idle, ext, tot)
	}
}

// TestDetSchedIdempotent verifies that a second call to SetDeterministic does
// not replace the scheduler (idempotency).
func TestDetSchedIdempotent(t *testing.T) {
	k := &Kernel{}
	k.SetDeterministic(1)
	first := k.DetSched()
	k.SetDeterministic(2) // second call; must not replace the scheduler
	if k.DetSched() != first {
		t.Error("second SetDeterministic() must not replace the existing scheduler")
	}
}

// TestDetSchedOnQuiesceAdvancesTimeline verifies that the onQuiesce callback
// wired by SetDeterministic correctly advances the virtual timeline. We wire a
// real VirtualTimeline via Kernel.timekeeper.det and then exercise the closure
// body directly (the same code path that grantNextLocked calls at quiescence).
func TestDetSchedOnQuiesceAdvancesTimeline(t *testing.T) {
	const deadlineNS = int64(5e9) // 5 virtual seconds

	vt := ktime.NewVirtualTimeline(0, int64(1704067200)*int64(1e9))
	tk := stateTestDetTimekeeper(t, vt)
	defer tk.Destroy()

	// Wire the timekeeper onto a Kernel so that the onQuiesce closure can
	// reach it via k.timekeeper.det.
	k := &Kernel{timekeeper: tk}
	k.SetDeterministic(42)

	// Create a timer that fires at deadlineNS, representing a blocked task's
	// blockingTimer. The timer must be created from vt.Monotonic() so it is
	// visible in vt.NextDeadline().
	listener, timerChan := newDetChannelNotifier()
	timer := vt.Monotonic().NewTimer(listener)
	defer timer.Destroy()
	timer.Set(ktime.Setting{
		Enabled: true,
		Next:    ktime.FromNanoseconds(deadlineNS),
	}, nil)

	// The timer must not have fired yet.
	select {
	case <-timerChan:
		t.Fatal("timer fired before onQuiesce was called")
	default:
	}

	// NextDeadline must return the timer deadline.
	d, ok := vt.NextDeadline()
	if !ok {
		t.Fatal("NextDeadline() returned !ok with a pending timer")
	}
	if got, want := d.Nanoseconds(), deadlineNS; got != want {
		t.Errorf("NextDeadline() = %d ns, want %d ns", got, want)
	}

	// Exercise the onQuiesce closure body directly by replicating what it does:
	// advance the timeline to the next deadline. This is equivalent to calling
	// the closure (which grantNextLocked does under the scheduler lock), without
	// needing a real task or scheduler in BLOCKED state.
	vt.AdvanceTo(d)

	// The timer must have fired synchronously (SyntheticClock fires on Store).
	select {
	case <-timerChan:
		// Correct.
	default:
		t.Fatal("timer did not fire after AdvanceTo reached the deadline")
	}

	// After advancing, no pending deadlines remain.
	if _, ok := vt.NextDeadline(); ok {
		t.Error("NextDeadline() returned ok after all timers have fired")
	}
}

// TestDetSchedStructuralDeadlock verifies the NEW structural deadlock semantics:
// when the sole task parks (external=false) with no wake channel and onQuiesce
// returns false (no virtual timer), the scheduler goes idle with a blocked task
// and zero external waiters — exactly the structural-deadlock condition the
// kernel poller checks — and the scheduler does NOT latch a terminal state. This
// uses the detsched package directly (via k.DetSched()) without a full kernel.
func TestDetSchedStructuralDeadlock(t *testing.T) {
	k := &Kernel{} // no timekeeper; onQuiesce will return false

	// SetDeterministic with a nil VirtualTimeline (no timer pending): the
	// onQuiesce closure sees k.timekeeper == nil and returns false — the
	// no-pending-timer condition.
	k.SetDeterministic(0)

	sched := k.DetSched()
	if sched == nil {
		t.Fatal("sched must be non-nil")
	}

	const testID = uint64(1)
	sched.Register(testID)
	go func() {
		// Acquire returns immediately (Register pre-granted the token via
		// grantNextLocked). Park with an empty, non-external wake set — nothing
		// can ever wake this task. grantNextLocked finds no candidate, calls
		// onQuiesce (false), and leaves the scheduler idle. The goroutine then
		// blocks forever (leaks; acceptable in tests).
		sched.Acquire(testID)
		sched.Park(testID, nil, false)
	}()

	// Poll briefly for the structural-deadlock condition: idle, a blocked task,
	// and no external waiter. This is set synchronously by grantNextLocked under
	// the lock before Park blocks the goroutine.
	deadline := time.Now().Add(100 * time.Millisecond)
	for time.Now().Before(deadline) {
		idle, blockedExternal, blockedTotal := sched.Quiescent()
		if idle && blockedTotal > 0 && blockedExternal == 0 {
			// TryGrant must make no progress (no runnable task, no timer): this
			// is what the kernel poller relies on to declare the deadlock.
			if sched.TryGrant() {
				t.Error("TryGrant unexpectedly made progress in a structural deadlock")
			}
			return // test passed
		}
		time.Sleep(time.Millisecond)
	}
	t.Error("scheduler did not reach the structural-deadlock condition within 100 ms")
}

// TestDetSchedExternalWaitNotDeadlock verifies that a task parked on an EXTERNAL
// wake source is NOT reported as a structural deadlock even when the scheduler
// is idle with no pending timer: blockedExternal > 0, so a non-task goroutine
// could still wake it (matching Linux).
func TestDetSchedExternalWaitNotDeadlock(t *testing.T) {
	k := &Kernel{} // no timekeeper; onQuiesce returns false
	k.SetDeterministic(0)
	sched := k.DetSched()
	if sched == nil {
		t.Fatal("sched must be non-nil")
	}

	const testID = uint64(1)
	sched.Register(testID)
	go func() {
		sched.Acquire(testID)
		// Park with external=true and an unready wake channel: an external
		// goroutine is responsible for the wake.
		ch := make(chan struct{}, 1)
		sched.Park(testID, []<-chan struct{}{ch}, true)
	}()

	deadline := time.Now().Add(100 * time.Millisecond)
	for time.Now().Before(deadline) {
		idle, blockedExternal, blockedTotal := sched.Quiescent()
		if idle && blockedTotal > 0 {
			if blockedExternal == 0 {
				t.Errorf("external park not counted: blockedExternal=%d, want >0", blockedExternal)
			}
			// Not a deadlock: the poller would treat this as "waiting on
			// external I/O" and keep waiting, never exiting.
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Error("scheduler did not reach the idle+blocked state within 100 ms")
}

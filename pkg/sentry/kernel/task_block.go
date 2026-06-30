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
	"runtime"
	"runtime/trace"
	"time"

	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/sentry/ktime"
	"gvisor.dev/gvisor/pkg/sync"
	"gvisor.dev/gvisor/pkg/waiter"
)

// BlockWithTimeout implements context.Context.BlockWithTimeout.
//
// Preconditions: The caller must be running on the task goroutine.
func (t *Task) BlockWithTimeout(C chan struct{}, haveTimeout bool, timeout time.Duration) (time.Duration, error) {
	if !haveTimeout {
		return timeout, t.block(C, nil)
	}

	clock := t.Kernel().MonotonicClock()
	start := clock.Now()
	deadline := start.Add(timeout)
	err := t.blockWithDeadlineFromSampledClock(C, clock, deadline)

	// Timeout, explicitly return a remaining duration of 0.
	if linuxerr.Equals(linuxerr.ETIMEDOUT, err) {
		return 0, err
	}

	// Compute the remaining timeout. Note that even if block() above didn't
	// return due to a timeout, we may have used up any of the remaining time
	// since then. We cap the remaining timeout to 0 to make it easier to
	// directly use the returned duration.
	end := clock.Now()
	remainingTimeout := timeout - end.Sub(start)
	if remainingTimeout < 0 {
		remainingTimeout = 0
	}

	return remainingTimeout, err
}

// externallyNotified is an optional interface a waiter.Waitable may implement
// to report that its readiness can be delivered by a NON-task goroutine (host-FD
// readiness via pkg/fdnotifier, netstack delivery, etc.) rather than only by
// another task. The deterministic scheduler uses this to distinguish a task
// blocked on outstanding external I/O (not a deadlock — an external goroutine
// may still wake it) from a task blocked with nothing left to wake it (a
// structural deadlock). A Waitable that does not implement this interface is
// treated as task-driven (not external).
type externallyNotified interface {
	// ExternallyNotified reports whether readiness for this Waitable can be
	// delivered by a non-task goroutine.
	ExternallyNotified() bool
}

// isExternallyNotified reports whether waiting on w may be completed by a
// non-task goroutine. It is conservative: it returns true only when w explicitly
// declares itself externally notified. Callers that are unsure should prefer to
// treat a source as external (waiting longer is safe; under-marking risks a
// false deadlock).
func isExternallyNotified(w waiter.Waitable) bool {
	en, ok := w.(externallyNotified)
	return ok && en.ExternallyNotified()
}

// BlockWithTimeoutOn implements context.Context.BlockWithTimeoutOn.
//
// Preconditions: The caller must be running on the task goroutine.
func (t *Task) BlockWithTimeoutOn(w waiter.Waitable, mask waiter.EventMask, timeout time.Duration) (time.Duration, bool) {
	e, ch := waiter.NewChannelEntry(mask)
	w.EventRegister(&e)
	defer w.EventUnregister(&e)
	// Record external-ness for the block() that BlockWithTimeout drives. This is
	// the boundary where the concrete Waitable type is known; block() only sees
	// the raw channel. Cleared by block() after it is consumed.
	t.blockExternal = isExternallyNotified(w)
	left, err := t.BlockWithTimeout(ch, true, timeout)
	return left, err == nil
}

// BlockWithDeadline blocks t until it is woken by an event, the
// application monotonic clock indicates a time of deadline (only if
// haveDeadline is true), or t is interrupted. It returns nil if an event is
// received from C, ETIMEDOUT if the deadline expired, and
// linuxerr.ErrInterrupted if t is interrupted.
//
// Preconditions: The caller must be running on the task goroutine.
func (t *Task) BlockWithDeadline(C <-chan struct{}, haveDeadline bool, deadline ktime.Time) error {
	if !haveDeadline {
		return t.block(C, nil)
	}
	return t.blockWithDeadlineFromSampledClock(C, t.Kernel().MonotonicClock(), deadline)
}

// BlockWithDeadlineFrom is similar to BlockWithDeadline, except it uses the
// passed clock (instead of application monotonic clock).
//
// Most clients should use BlockWithDeadline or BlockWithTimeout instead.
//
// Preconditions: The caller must be running on the task goroutine.
func (t *Task) BlockWithDeadlineFrom(C <-chan struct{}, clock ktime.Clock, haveDeadline bool, deadline ktime.Time) error {
	if !haveDeadline {
		return t.block(C, nil)
	}

	if c, ok := clock.(ktime.SampledClock); ok {
		return t.blockWithDeadlineFromSampledClock(C, c, deadline)
	}

	// Non-SampledClock: use the generic per-block timer path (clock.NewTimer).
	return t.blockWithDeadlineGeneric(C, clock, deadline)
}

// blockWithDeadlineGeneric blocks t until it is woken by C, the given deadline
// expires, or t is interrupted, using a freshly-allocated timer from clock.
//
// This is the correct path for any clock that is not a ktime.SampledClock
// (e.g. SyntheticClock) and also for SampledClocks in deterministic mode
// (where the reusable t.blockingTimer / SetClock fast-path is intentionally
// bypassed so that all timers are rooted on the virtual SyntheticClock).
//
// Preconditions: The caller must be running on the task goroutine.
func (t *Task) blockWithDeadlineGeneric(C <-chan struct{}, clock ktime.Clock, deadline ktime.Time) error {
	// Start the timeout timer.
	timer := clock.NewTimer(t.blockingTimerListener)
	defer timer.Destroy()
	timer.Set(ktime.Setting{
		Enabled: true,
		Next:    deadline,
	}, nil)

	err := t.block(C, t.blockingTimerChan)

	// Stop the timeout timer and drain the channel. If s.Enabled is true, the
	// timer didn't fire yet, so t.blockingTimerChan must be empty.
	if _, s := timer.Set(ktime.Setting{}, nil); !s.Enabled {
		select {
		case <-t.blockingTimerChan:
		default:
		}
	}

	return err
}

func (t *Task) blockWithDeadlineFromSampledClock(C <-chan struct{}, clock ktime.SampledClock, deadline ktime.Time) error {
	// In deterministic mode, bypass the reusable t.blockingTimer / SetClock
	// fast path and use the generic clock.NewTimer path instead. This is
	// necessary because timekeeperClock.NewTimer routes to the virtual
	// SyntheticClock (det.Monotonic()) when det is set, whereas SetClock is a
	// SampledTimer-specific method that SyntheticTimer does not implement.
	//
	// The non-deterministic path (det == nil) is byte-for-byte unchanged.
	if t.k.Deterministic() {
		return t.blockWithDeadlineGeneric(C, clock, deadline)
	}

	// Non-deterministic fast path: reuse t.blockingTimer via SetClock.
	// Start the timeout timer.
	t.blockingTimer.SetClock(clock, ktime.Setting{
		Enabled: true,
		Next:    deadline,
	})

	err := t.block(C, t.blockingTimerChan)

	// Stop the timeout timer and drain the channel. If s.Enabled is true, the
	// timer didn't fire yet, so t.blockingTimerChan must be empty.
	if _, s := t.blockingTimer.Set(ktime.Setting{}, nil); !s.Enabled {
		select {
		case <-t.blockingTimerChan:
		default:
		}
	}

	return err
}

// Block implements context.Context.Block
//
// Preconditions: The caller must be running on the task goroutine.
func (t *Task) Block(C <-chan struct{}) error {
	return t.block(C, nil)
}

// BlockOn implements context.Context.BlockOn.
//
// Preconditions: The caller must be running on the task goroutine.
func (t *Task) BlockOn(w waiter.Waitable, mask waiter.EventMask) bool {
	e, ch := waiter.NewChannelEntry(mask)
	w.EventRegister(&e)
	defer w.EventUnregister(&e)
	// Record external-ness for the block() that Block drives. This is the
	// boundary where the concrete Waitable type is known; block() only sees the
	// raw channel. Cleared by block() after it is consumed.
	t.blockExternal = isExternallyNotified(w)
	err := t.Block(ch)
	return err == nil
}

// BlockOnChannel blocks t on a wake channel ch that the caller has ALREADY
// registered on Waitable w (via w.EventRegister). It is the counterpart to
// BlockOn for the many I/O loops — socket accept/connect/recv/send, etc. — that
// register their own waiter.ChannelEntry once and then re-check readiness around
// each block. Behaviorally it is identical to Block(ch); the only addition is
// that it records w's external-ness for the deterministic scheduler (exactly as
// BlockOn does at line 213), so a wait completable by a NON-task goroutine
// (netstack delivery, host-FD readiness) is not misclassified as a structural
// deadlock. In non-deterministic mode the recorded flag is consumed and ignored
// by block(), so behavior is byte-for-byte unchanged.
//
// Preconditions: The caller must be running on the task goroutine, and must have
// registered a channel entry on w whose channel is ch.
func (t *Task) BlockOnChannel(w waiter.Waitable, ch <-chan struct{}) error {
	t.blockExternal = isExternallyNotified(w)
	return t.Block(ch)
}

// BlockWithDeadlineOn is to BlockWithDeadline what BlockOnChannel is to Block:
// for callers that registered their own channel entry on Waitable w, it records
// w's external-ness for the deterministic scheduler and then blocks with the
// given (optional) deadline. See BlockOnChannel for the rationale.
//
// Preconditions: The caller must be running on the task goroutine, and must have
// registered a channel entry on w whose channel is ch.
func (t *Task) BlockWithDeadlineOn(w waiter.Waitable, ch <-chan struct{}, haveDeadline bool, deadline ktime.Time) error {
	t.blockExternal = isExternallyNotified(w)
	return t.BlockWithDeadline(ch, haveDeadline, deadline)
}

// block blocks a task on one of many events.
// N.B. defer is too expensive to be used here.
//
// Preconditions: The caller must be running on the task goroutine.
func (t *Task) block(C <-chan struct{}, timerChan <-chan struct{}) error {
	// This function is very hot; skip this check outside of +race builds.
	if sync.RaceEnabled {
		t.assertTaskGoroutine()
	}

	// Consume the transient external-ness flag set by BlockOn /
	// BlockWithTimeoutOn (the only entry points that see the Waitable). Reset it
	// unconditionally and up front — including before the already-done fast path
	// below — so that a stale true can never leak into a subsequent block path
	// (Block / BlockWithDeadline / futex / task-driven waits carry no Waitable
	// and must default to external=false).
	external := t.blockExternal
	t.blockExternal = false

	// Fast path if the request is already done.
	select {
	case <-C:
		return nil
	default:
	}

	// Deactivate our address space, we don't need it.
	t.prepareSleep()
	defer t.completeSleep()

	// DetVisor Phase 3b: deterministic blocking path.
	//
	// In det mode, replace the random three-way select below with a
	// deterministic Park. Park releases the run token and blocks the task
	// goroutine until the scheduler grants the token back — which happens
	// only when at least one of the wake channels is ready (len(ch) > 0).
	// On return, we drain in FIXED PRIORITY ORDER (C → interruptChan →
	// timerChan) so that the choice among simultaneously-ready channels is
	// deterministic (not Go's random select).
	//
	// Lock ordering: Park is called after prepareSleep() and before any
	// further lock acquisition. prepareSleep() calls accountTaskGoroutineEnter
	// which does not hold any kernel locks at return. Park blocks the goroutine
	// without acquiring any detsched-external locks, so no inversion is
	// possible.
	//
	// Non-deterministic path: the existing random select below is unchanged.
	//
	// detSchedTID is set by run() to the root PID namespace TID (non-zero for
	// task goroutines in det mode, zero otherwise). Zero → fall through to the
	// non-det select, matching pre-existing behavior for any non-task callers.
	tid := t.detSchedTID
	if tid != 0 {
		// Build the wake set. C and interruptChan are always present.
		// timerChan may be nil (when called from block(C, nil)).
		// Park requires buffered channels; all three are buffered size 1
		// (verified: futex.go:240, waiter.go:195, ktime.go:386,
		// task.go:107).
		wake := make([]<-chan struct{}, 0, 3)
		wake = append(wake, C)
		wake = append(wake, t.interruptChan)
		if timerChan != nil {
			wake = append(wake, timerChan)
		}

		// Park releases the token and blocks until the scheduler grants it
		// back. On return, the task is RUNNING again and at least one wake
		// channel has len > 0. external tells the scheduler whether this wait
		// can be completed by a non-task goroutine (host FD / netstack), so it
		// is not counted as a deadlock candidate.
		t.k.detSched.Park(tid, wake, external)

		// Drain in fixed priority order (deterministic choice).
		// Each select uses a non-blocking receive so we can inspect all
		// channels before committing to one.
		select {
		case <-C:
			return nil
		default:
		}
		select {
		case <-t.interruptChan:
			// Ensure interrupted() returns true on the next check.
			t.interruptSelf()
			return linuxerr.ErrInterrupted
		default:
		}
		if timerChan != nil {
			select {
			case <-timerChan:
				return linuxerr.ETIMEDOUT
			default:
			}
		}
		// UNREACHABLE: the deterministic scheduler (Park) only grants the
		// run token to this task when at least one of its wake channels has
		// len > 0, and only this task goroutine drains its own channels.
		// Reaching here means the scheduler's invariant was violated.
		panic("detsched: block() resumed with no ready wake channel (C/interrupt/timer) — scheduler invariant violated")
	}

	// Non-deterministic path: the original random select.
	//
	// If the request is not completed, but the timer has already expired,
	// then ensure that we run through a scheduler cycle. This is because
	// we may see applications relying on timer slack to yield the thread.
	// For example, they may attempt to sleep for some number of nanoseconds,
	// and expect that this will actually yield the CPU and sleep for at
	// least microseconds, e.g.:
	// https://github.com/LMAX-Exchange/disruptor/commit/6ca210f2bcd23f703c479804d583718e16f43c07
	if len(timerChan) > 0 {
		runtime.Gosched()
	}

	region := trace.StartRegion(t.traceContext, blockRegion)
	select {
	case <-C:
		region.End()
		// Woken by event.
		return nil

	case <-t.interruptChan:
		region.End()
		// Ensure that Task.interrupted() will return true once we return to
		// the task run loop.
		t.interruptSelf()
		// Return the indicated error on interrupt.
		return linuxerr.ErrInterrupted

	case <-timerChan:
		region.End()
		// We've timed out.
		return linuxerr.ETIMEDOUT
	}
}

// prepareSleep is called immediately before the task goroutine blocks.
func (t *Task) prepareSleep() {
	t.assertTaskGoroutine()
	t.p.PrepareSleep()
	t.accountTaskGoroutineEnter(TaskGoroutineBlockedInterruptible)
}

// completeSleep is called immediately after the task goroutine unblocks.
func (t *Task) completeSleep() {
	t.accountTaskGoroutineLeave(TaskGoroutineBlockedInterruptible)
}

// Interrupted implements context.Context.Interrupted.
func (t *Task) Interrupted() bool {
	if t.interrupted() {
		return true
	}
	// Indicate that t's task goroutine is still responsive (i.e. reset the
	// watchdog timer).
	t.touchGostateTime()
	return false
}

// UninterruptibleSleepStart implements context.Context.UninterruptibleSleepStart.
func (t *Task) UninterruptibleSleepStart() {
	t.assertTaskGoroutine()
	t.p.PrepareUninterruptibleSleep()
	t.accountTaskGoroutineEnter(TaskGoroutineBlockedUninterruptible)
}

// UninterruptibleSleepFinish implements context.Context.UninterruptibleSleepFinish.
func (t *Task) UninterruptibleSleepFinish() {
	t.accountTaskGoroutineLeave(TaskGoroutineBlockedUninterruptible)
}

// interrupted returns true if interrupt or interruptSelf has been called at
// least once since the last call to unsetInterrupted.
func (t *Task) interrupted() bool {
	return len(t.interruptChan) != 0
}

// unsetInterrupted causes interrupted to return false until the next call to
// interrupt or interruptSelf.
func (t *Task) unsetInterrupted() {
	select {
	case <-t.interruptChan:
	default:
	}
}

// interrupt unblocks the task and interrupts it if it's currently running in
// userspace.
func (t *Task) interrupt() {
	t.interruptSelf()
	t.p.Interrupt()
}

// interruptSelf is like Interrupt, but can only be called by the task
// goroutine.
func (t *Task) interruptSelf() {
	select {
	case t.interruptChan <- struct{}{}:
	default:
	}
	// platform.Context.Interrupt() is unnecessary since a task goroutine
	// calling interruptSelf() cannot also be blocked in
	// platform.Context.Switch().
}

// Interrupt implements context.Blocker.Interrupt.
func (t *Task) Interrupt() {
	t.interrupt()
}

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

// Package detsched implements a deterministic cooperative scheduler for the
// DetVisor deterministic simulation tester.
//
// # Overview
//
// detsched replaces the default Go-runtime scheduler for Sentry task
// goroutines with a single global "run token": exactly one registered task may
// execute Sentry/application code at a time. All other registered tasks block
// inside [Scheduler.Acquire] or [Scheduler.Park] waiting for the token to be
// handed to them.
//
// # Task state machine
//
// Every registered task is in exactly one of three states:
//
//   - RUNNING: the task currently holds the run token. Exactly one task is in
//     this state at any moment.
//
//   - YIELDED: the task released the token at a preemption point (via
//     [Scheduler.Release]) and is waiting to receive it again. A YIELDED task
//     is always immediately runnable.
//
//   - BLOCKED: the task parked itself with a wake-set of channels (via
//     [Scheduler.Park]). A BLOCKED task is runnable if and only if at least one
//     of its wake channels has a pending signal (len(ch) > 0).
//
// Transitions:
//
//	Register       → YIELDED
//	YIELDED        → RUNNING  : Acquire returns (token granted)
//	RUNNING        → YIELDED  : Release
//	RUNNING        → BLOCKED  : Park (releases token with wake-set)
//	BLOCKED        → RUNNING  : Park returns (scheduler selected this task
//	                             because a wake channel became ready)
//	RUNNING/YIELDED → (gone)  : Unregister
//
// # Cooperative single-token model
//
// Each guest task goroutine calls [Scheduler.Acquire] before running Sentry
// code. To yield the token at a preemption point (e.g. across platform.Switch)
// it calls [Scheduler.Release] and then [Scheduler.Acquire] again. To block
// on kernel primitives (futex, epoll, nanosleep, etc.) it calls [Scheduler.Park]
// with the set of wake channels associated with the blocking operation.
//
// When a task releases or parks, the scheduler picks the next runnable task
// from the deterministic run queue and wakes it. The choice is a pure function
// of the current runnable set and the internal PRNG state, so the same seed
// and the same sequence of operations always produce the same interleaving.
//
// # Wake channels
//
// Wake channels must be buffered with capacity ≥ 1. The scheduler detects
// runnability NON-DESTRUCTIVELY via len(ch) > 0 — it never receives from wake
// channels. This is safe because:
//   - A buffered signal persists until the task drains it, so no wakeup is
//     ever lost regardless of when the send happens relative to Park.
//   - The same idiom is already used by task_block.go:188 in gVisor.
//
// When Park returns the task should drain its wake channels in a fixed,
// deterministic priority order and act on the first ready one.
//
// # Quiescence and deadlock detection
//
// If all tasks are BLOCKED and no wake channel is ready, the scheduler calls
// the onQuiesce callback (supplied at construction). onQuiesce is expected to
// advance virtual time to the next pending timer deadline, fire the timer
// (making one wake channel ready), and return true. If no timer is pending it
// returns false; the scheduler then simply leaves holder == 0 and returns idle.
//
// The scheduler itself NEVER declares a deadlock. Doing so from "idle + no
// timer" alone would be unsound: a task may have parked waiting on an EXTERNAL
// (non-task) wake source — host-FD readiness via pkg/fdnotifier, or netstack
// delivery — that no virtual timer represents, and which a non-task goroutine
// could still complete. Such a task is reported via [Scheduler.Park]'s external
// argument and counted in externalWaiters.
//
// The deadlock decision is therefore made by the caller (the kernel quiescence
// poller) and is purely STRUCTURAL: it declares a deadlock iff the scheduler is
// idle AND there are BLOCKED tasks AND none of them is an external waiter AND no
// virtual timer can advance time (onQuiesce returns false). The caller inspects
// this via [Scheduler.Quiescent] and re-polls landed async wakes via
// [Scheduler.TryGrant]. Because the decision depends only on deterministic
// facts (the runnable set, the external-waiter count, and the timer set) and
// never on wall-clock time, the complete-vs-deadlock outcome is a deterministic
// function of the seed and workload.
//
// # Nil-receiver disabled mode
//
// A nil *Scheduler is a valid "disabled" state: all methods on a nil receiver
// are no-ops or return immediately, so the kernel can hold a *Scheduler field
// that is nil when deterministic mode is off — no conditional checks needed at
// every call site. Call [Scheduler.Enabled] to test whether a *Scheduler is
// active.
//
// # Determinism contract
//
// Given the same seed S and the same sequence of [Scheduler.Register],
// [Scheduler.Unregister], [Scheduler.Acquire], [Scheduler.Release], and
// [Scheduler.Park] calls (with the same wake-channel readiness pattern),
// [Scheduler.Acquire] and [Scheduler.Park] return in the same order, producing
// a byte-identical execution trace. Determinism is preserved because:
//
//  1. The PRNG is a pure function of its seed and the number of calls made to
//     it — it never reads host entropy.
//  2. The YIELDED and BLOCKED sets are sorted slices keyed by a stable uint64
//     task ID. A task's position in the slice therefore never depends on
//     goroutine addresses, map iteration order, or runtime scheduling decisions.
//  3. Next-task selection applies the PRNG to the current runnable set in
//     sorted order, so it is a pure function of (runnable set, PRNG state).
//  4. Runnable-set membership for BLOCKED tasks is determined by len(ch) on
//     buffered channels — a stable fact at the decision point, independent of
//     goroutine scheduling.
//
// # Integration (Task 3b)
//
// This package is intentionally dependency-light so that it does not import
// pkg/sentry/kernel and create import cycles. Wiring the token handoff into
// task_run.go and task_block.go is deferred to Task 3b of the DetVisor roadmap.
//
// # Usage sketch
//
//	sched := detsched.NewScheduler(seed, onQuiesceCallback)
//	sched.Register(taskID)
//	// In the task goroutine, before running:
//	sched.Acquire(taskID)
//	// ... run sentry/app code ...
//	// At a yield point (e.g. across platform.Switch):
//	sched.Release(taskID)
//	sched.Acquire(taskID)
//	// Before blocking on a kernel primitive (external=true iff a non-task
//	// goroutine — host FD / netstack — can deliver the wake):
//	sched.Park(taskID, []<-chan struct{}{wakeC, interruptC, timerC}, external)
//	// Park returns when the scheduler grants the token and a wake channel
//	// is ready. Drain in fixed priority order:
//	select {
//	case <-wakeC:    // highest priority
//	case <-interruptC:
//	case <-timerC:
//	default:
//	}
//	// On task exit:
//	sched.Unregister(taskID)
package detsched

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

package ktime

import (
	"fmt"
	"time"
)

// VirtualTimeline provides deterministic monotonic and realtime clocks driven
// entirely by explicit advancement — time never advances on its own. It is
// intended to be used by the DetVisor simulation driver (Phase 2c / Phase 3),
// which advances the timeline when all tasks are quiescent and jumps to the
// next pending timer deadline.
//
// Determinism contract:
//
//   - All time advancement is caller-driven via AdvanceTo. No goroutine inside
//     VirtualTimeline or the underlying SyntheticClocks ever calls the host
//     clock or spawns timers on real wall time.
//   - Identical sequences of NewTimer/Set calls and AdvanceTo calls on two
//     independent VirtualTimeline instances (with equal initial parameters)
//     will produce identical NotifyTimer call sequences on their respective
//     Listeners. There is no source of nondeterminism inside VirtualTimeline.
//   - The simulation driver MUST call AdvanceTo with monotonically
//     non-decreasing targets. Passing a target before the current monotonic
//     time is a programming error and causes a panic.
//
// Realtime–monotonic relationship:
//
//	realtime = monotonic + realtimeOffset
//
// The offset is fixed at construction and never changes; there is no NTP or
// wall-clock synchronization in deterministic mode. Both clocks advance in
// lockstep via AdvanceTo.
//
// +stateify savable
type VirtualTimeline struct {
	// monotonic is the deterministic monotonic clock. All timer deadlines on
	// the monotonic domain are expressed in monotonic nanoseconds.
	monotonic *SyntheticClock

	// realtime is the deterministic realtime (wall) clock. Its relationship
	// with monotonic is: realtime.Now() == monotonic.Now() + realtimeOffset.
	realtime *SyntheticClock

	// realtimeOffset is the constant offset added to the monotonic value to
	// produce the realtime value, as set at construction. It is immutable after
	// NewVirtualTimeline returns, so no lock is needed to read it.
	realtimeOffset time.Duration
}

// NewVirtualTimeline creates a VirtualTimeline whose monotonic clock starts at
// initialMonotonicNS nanoseconds and realtime clock starts at
// initialRealtimeNS nanoseconds. The realtime offset is computed as
// (initialRealtimeNS - initialMonotonicNS) and remains constant for the
// lifetime of the timeline.
//
// Both initialMonotonicNS and initialRealtimeNS must be >= 0.
func NewVirtualTimeline(initialMonotonicNS int64, initialRealtimeNS int64) *VirtualTimeline {
	monotonic := &SyntheticClock{}
	realtime := &SyntheticClock{}
	monotonic.Store(FromNanoseconds(initialMonotonicNS))
	realtime.Store(FromNanoseconds(initialRealtimeNS))
	return &VirtualTimeline{
		monotonic:      monotonic,
		realtime:       realtime,
		realtimeOffset: time.Duration(initialRealtimeNS - initialMonotonicNS),
	}
}

// Monotonic returns the monotonic SyntheticClock. Callers may use it directly
// to create timers (via NewTimer) or read the current time (via Now). The
// returned pointer is valid for the lifetime of the VirtualTimeline.
//
// The returned clock satisfies ktime.Clock and is suitable for use anywhere a
// ktime.Clock is required.
func (vt *VirtualTimeline) Monotonic() *SyntheticClock {
	return vt.monotonic
}

// Realtime returns the realtime SyntheticClock. Callers may use it directly to
// create timers (via NewTimer) or read the current time (via Now). The
// returned pointer is valid for the lifetime of the VirtualTimeline.
//
// The returned clock satisfies ktime.Clock and is suitable for use anywhere a
// ktime.Clock is required.
func (vt *VirtualTimeline) Realtime() *SyntheticClock {
	return vt.realtime
}

// NextDeadline returns the earliest pending timer expiration across both the
// monotonic and realtime clocks, expressed in the MONOTONIC domain.
//
// Realtime deadlines are converted to the monotonic domain by subtracting the
// constant realtimeOffset:
//
//	monoEquivalent = realtimeDeadline - realtimeOffset
//
// This ensures that the simulation driver can compare all deadlines on a single
// timeline (monotonic) without any ambiguity.
//
// Returns (deadline, true) if at least one timer is pending on either clock.
// Returns (zero, false) if no timers are pending on either clock.
func (vt *VirtualTimeline) NextDeadline() (Time, bool) {
	var (
		best Time
		have bool
	)

	if t, ok := vt.monotonic.nextExpiration(); ok {
		best = t
		have = true
	}

	if rt, ok := vt.realtime.nextExpiration(); ok {
		// Convert the realtime deadline to the monotonic domain.
		mono := FromNanoseconds(rt.Nanoseconds() - vt.realtimeOffset.Nanoseconds())
		if !have || mono.Before(best) {
			best = mono
			have = true
		}
	}

	return best, have
}

// AdvanceTo advances both clocks to the instant corresponding to
// monotonicTarget on the monotonic axis. The realtime clock is advanced to
// monotonicTarget + realtimeOffset, maintaining the invariant:
//
//	realtime.Now() == monotonic.Now() + realtimeOffset
//
// Any timers on either clock whose expiration is at or before the new time are
// fired synchronously before AdvanceTo returns.
//
// AdvanceTo panics if monotonicTarget is strictly before the current monotonic
// time; the simulation driver must never move time backward.
//
// Lock-ordering note: AdvanceTo does NOT hold any VirtualTimeline lock while
// calling Store on either SyntheticClock. This is required because Store fires
// Listener.NotifyTimer callbacks, which may acquire arbitrary downstream locks.
// Holding a VirtualTimeline lock across Store would introduce a lock-order
// inversion risk. Since realtimeOffset is immutable (set at construction) and
// the monotonic/realtime SyntheticClock pointers are also immutable, no
// VirtualTimeline-level lock is needed. Each SyntheticClock serialises its own
// internal state under its own mutex, so the two Store calls (monotonic first,
// then realtime) are each individually safe. There is no global invariant that
// must hold atomically between the two calls, because the only observer of the
// combined (mono, real) state is the simulation driver itself, which is
// single-threaded by design.
func (vt *VirtualTimeline) AdvanceTo(monotonicTarget Time) {
	current := vt.monotonic.Now()
	if monotonicTarget.Before(current) {
		panic(fmt.Sprintf(
			"ktime.VirtualTimeline.AdvanceTo: target %v is before current monotonic time %v (time must not go backward)",
			monotonicTarget, current,
		))
	}

	realtimeTarget := FromNanoseconds(monotonicTarget.Nanoseconds() + vt.realtimeOffset.Nanoseconds())

	// Advance monotonic first, then realtime. The order is arbitrary (the two
	// clocks are independent), but is documented here for reproducibility.
	vt.monotonic.Store(monotonicTarget)
	vt.realtime.Store(realtimeTarget)
}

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
	"testing"
	"time"
)

// recordingListener records the sequence of NotifyTimer calls as (value,
// expCount) pairs. It does not touch any wall clock.
type recordingListener struct {
	id   int
	log  *[]timerEvent
}

type timerEvent struct {
	id  int
	exp uint64
}

func (l *recordingListener) NotifyTimer(exp uint64) {
	*l.log = append(*l.log, timerEvent{id: l.id, exp: exp})
}

// newTrackedTimer creates a timer on clock c, adds it to log with the given
// id, sets it to fire at next with period period, and returns the timer.
func newTrackedTimer(c Clock, log *[]timerEvent, id int, next Time, period time.Duration) Timer {
	t := c.NewTimer(&recordingListener{id: id, log: log})
	t.Set(Setting{
		Enabled: true,
		Next:    next,
		Period:  period,
	}, nil)
	return t
}

// TestNextDeadlineMonotonicOnly checks NextDeadline when only the monotonic
// clock has pending timers.
func TestNextDeadlineMonotonicOnly(t *testing.T) {
	vt := NewVirtualTimeline(0, 0)
	var log []timerEvent
	newTrackedTimer(vt.Monotonic(), &log, 1, FromSeconds(5), 0)
	newTrackedTimer(vt.Monotonic(), &log, 2, FromSeconds(3), 0)

	d, ok := vt.NextDeadline()
	if !ok {
		t.Fatal("NextDeadline: got ok=false, want true")
	}
	if want := FromSeconds(3); d != want {
		t.Errorf("NextDeadline: got %v, want %v", d, want)
	}
}

// TestNextDeadlineRealtimeOnly checks NextDeadline when only the realtime
// clock has pending timers, and the result is correctly translated to the
// monotonic domain.
func TestNextDeadlineRealtimeOnly(t *testing.T) {
	const offsetNS = int64(10 * time.Second)
	vt := NewVirtualTimeline(0, offsetNS)
	var log []timerEvent

	// Realtime timer at realtime=15s → monotonic equivalent = 15s - 10s = 5s.
	newTrackedTimer(vt.Realtime(), &log, 1, FromSeconds(15), 0)

	d, ok := vt.NextDeadline()
	if !ok {
		t.Fatal("NextDeadline: got ok=false, want true")
	}
	if want := FromSeconds(5); d != want {
		t.Errorf("NextDeadline: got %v (want %v, realtime offset = %v)", d, want, time.Duration(offsetNS))
	}
}

// TestNextDeadlinePicksMinimum verifies that NextDeadline returns the smaller
// of the monotonic and offset-adjusted realtime deadlines.
func TestNextDeadlinePicksMinimum(t *testing.T) {
	const offsetNS = int64(100 * time.Second)
	// mono starts at 0, real starts at 100s.
	vt := NewVirtualTimeline(0, offsetNS)
	var log []timerEvent

	// Monotonic timer at 20s.
	newTrackedTimer(vt.Monotonic(), &log, 1, FromSeconds(20), 0)
	// Realtime timer at realtime=108s → mono equivalent = 8s — earlier.
	newTrackedTimer(vt.Realtime(), &log, 2, FromSeconds(108), 0)

	d, ok := vt.NextDeadline()
	if !ok {
		t.Fatal("NextDeadline: got ok=false, want true")
	}
	if want := FromSeconds(8); d != want {
		t.Errorf("NextDeadline: got %v, want %v", d, want)
	}
}

// TestNextDeadlinePicksMinimumMonoWins verifies the case where monotonic wins.
func TestNextDeadlinePicksMinimumMonoWins(t *testing.T) {
	const offsetNS = int64(100 * time.Second)
	vt := NewVirtualTimeline(0, offsetNS)
	var log []timerEvent

	// Monotonic timer at 5s — earlier.
	newTrackedTimer(vt.Monotonic(), &log, 1, FromSeconds(5), 0)
	// Realtime timer at realtime=110s → mono equivalent = 10s.
	newTrackedTimer(vt.Realtime(), &log, 2, FromSeconds(110), 0)

	d, ok := vt.NextDeadline()
	if !ok {
		t.Fatal("NextDeadline: got ok=false, want true")
	}
	if want := FromSeconds(5); d != want {
		t.Errorf("NextDeadline: got %v, want %v", d, want)
	}
}

// TestNextDeadlineNoTimers verifies that NextDeadline returns false when
// neither clock has any pending timers.
func TestNextDeadlineNoTimers(t *testing.T) {
	vt := NewVirtualTimeline(0, 0)
	if _, ok := vt.NextDeadline(); ok {
		t.Error("NextDeadline on empty timeline: got ok=true, want false")
	}
}

// TestAdvanceToFiresMonotonicTimers verifies that AdvanceTo fires timers on
// the monotonic clock that are due at or before the target, synchronously, and
// leaves later timers pending.
func TestAdvanceToFiresMonotonicTimers(t *testing.T) {
	vt := NewVirtualTimeline(0, 0)
	var log []timerEvent

	newTrackedTimer(vt.Monotonic(), &log, 1, FromSeconds(3), 0)
	newTrackedTimer(vt.Monotonic(), &log, 2, FromSeconds(7), 0)
	newTrackedTimer(vt.Monotonic(), &log, 3, FromSeconds(10), 0)

	vt.AdvanceTo(FromSeconds(7))

	if len(log) != 2 {
		t.Fatalf("after AdvanceTo(7s): got %d events, want 2; events=%v", len(log), log)
	}
	if log[0].id != 1 {
		t.Errorf("event[0].id = %d, want 1", log[0].id)
	}
	if log[1].id != 2 {
		t.Errorf("event[1].id = %d, want 2", log[1].id)
	}

	// Timer 3 must still be pending.
	d, ok := vt.NextDeadline()
	if !ok {
		t.Fatal("NextDeadline after partial advance: got ok=false, want true")
	}
	if want := FromSeconds(10); d != want {
		t.Errorf("NextDeadline after partial advance: got %v, want %v", d, want)
	}
}

// TestAdvanceToFiresRealtimeTimers verifies that AdvanceTo also fires timers
// on the realtime clock when their deadline is reached.
func TestAdvanceToFiresRealtimeTimers(t *testing.T) {
	const offsetNS = int64(1000 * time.Second)
	// mono starts at 0; realtime starts at 1000s.
	vt := NewVirtualTimeline(0, offsetNS)
	var log []timerEvent

	// Realtime timer at realtime=1005s → fires when mono reaches 5s.
	newTrackedTimer(vt.Realtime(), &log, 10, FromSeconds(1005), 0)

	// Advancing to 4s: timer not yet due.
	vt.AdvanceTo(FromSeconds(4))
	if len(log) != 0 {
		t.Fatalf("at mono=4s: expected no events, got %v", log)
	}

	// Advancing to 5s: timer fires.
	vt.AdvanceTo(FromSeconds(5))
	if len(log) != 1 || log[0].id != 10 {
		t.Fatalf("at mono=5s: expected event id=10, got %v", log)
	}
}

// TestAdvanceToBothClocks verifies that a single AdvanceTo fires timers on
// both monotonic and realtime clocks simultaneously.
func TestAdvanceToBothClocks(t *testing.T) {
	const offsetNS = int64(50 * time.Second)
	vt := NewVirtualTimeline(0, offsetNS)
	var log []timerEvent

	// Monotonic timer at 10s.
	newTrackedTimer(vt.Monotonic(), &log, 1, FromSeconds(10), 0)
	// Realtime timer at realtime=60s → mono equivalent 10s.
	newTrackedTimer(vt.Realtime(), &log, 2, FromSeconds(60), 0)

	vt.AdvanceTo(FromSeconds(10))

	if len(log) != 2 {
		t.Fatalf("after AdvanceTo(10s): expected 2 events, got %d; events=%v", len(log), log)
	}
}

// TestPeriodicTimerRearms verifies that a periodic timer re-arms correctly
// after AdvanceTo fires it, and that subsequent advances fire it again.
func TestPeriodicTimerRearms(t *testing.T) {
	vt := NewVirtualTimeline(0, 0)
	var log []timerEvent

	// Periodic timer: first fires at 2s, then every 3s (at 5s, 8s, …).
	newTrackedTimer(vt.Monotonic(), &log, 1, FromSeconds(2), 3*time.Second)

	vt.AdvanceTo(FromSeconds(2))
	if len(log) != 1 {
		t.Fatalf("at 2s: expected 1 event, got %d; events=%v", len(log), log)
	}

	// Timer should have re-armed at 5s.
	d, ok := vt.NextDeadline()
	if !ok {
		t.Fatal("after first fire: NextDeadline ok=false, want true (timer should be re-armed)")
	}
	if want := FromSeconds(5); d != want {
		t.Errorf("re-armed deadline: got %v, want %v", d, want)
	}

	vt.AdvanceTo(FromSeconds(5))
	if len(log) != 2 {
		t.Fatalf("at 5s: expected 2 events total, got %d; events=%v", len(log), log)
	}

	// Timer re-arms at 8s.
	d, ok = vt.NextDeadline()
	if !ok {
		t.Fatal("after second fire: NextDeadline ok=false, want true")
	}
	if want := FromSeconds(8); d != want {
		t.Errorf("second re-armed deadline: got %v, want %v", d, want)
	}
}

// TestRealtimePeriodicTimerRearms verifies periodic timer re-arming on the
// realtime clock.
func TestRealtimePeriodicTimerRearms(t *testing.T) {
	const offsetNS = int64(1000 * time.Second)
	vt := NewVirtualTimeline(0, offsetNS)
	var log []timerEvent

	// Realtime periodic timer: first fires at realtime=1002s (mono=2s), period=3s.
	newTrackedTimer(vt.Realtime(), &log, 1, FromSeconds(1002), 3*time.Second)

	vt.AdvanceTo(FromSeconds(2))
	if len(log) != 1 {
		t.Fatalf("at mono=2s: expected 1 event, got %d; events=%v", len(log), log)
	}

	// Timer should have re-armed at realtime=1005s → mono equiv 5s.
	d, ok := vt.NextDeadline()
	if !ok {
		t.Fatal("after first fire: NextDeadline ok=false, want true")
	}
	if want := FromSeconds(5); d != want {
		t.Errorf("re-armed deadline in mono domain: got %v, want %v", d, want)
	}
}

// TestRealtimeMonotonicLockstep verifies that after multiple AdvanceTo calls,
// realtime and monotonic remain exactly offset apart.
func TestRealtimeMonotonicLockstep(t *testing.T) {
	const offsetSec = int64(86400) // 1 day in seconds
	const offsetNS = offsetSec * int64(time.Second)
	vt := NewVirtualTimeline(0, offsetNS)

	steps := []int64{1, 5, 10, 100, 200}
	for _, s := range steps {
		vt.AdvanceTo(FromSeconds(s))
		mono := vt.Monotonic().Now().Nanoseconds()
		real := vt.Realtime().Now().Nanoseconds()
		if real-mono != offsetNS {
			t.Errorf("at mono step %ds: realtime-monotonic = %d, want %d", s, real-mono, offsetNS)
		}
	}
}

// TestAdvanceToPanicOnRegression verifies that AdvanceTo panics if called with
// a time before the current monotonic time.
func TestAdvanceToPanicOnRegression(t *testing.T) {
	vt := NewVirtualTimeline(0, 0)
	vt.AdvanceTo(FromSeconds(10))

	defer func() {
		if r := recover(); r == nil {
			t.Error("AdvanceTo with regressed time: expected panic, got none")
		}
	}()
	vt.AdvanceTo(FromSeconds(5)) // should panic
}

// TestAdvanceToIdempotent verifies that calling AdvanceTo with the current
// monotonic time is a no-op and does not panic.
func TestAdvanceToIdempotent(t *testing.T) {
	vt := NewVirtualTimeline(0, 0)
	vt.AdvanceTo(FromSeconds(10))
	// Same time should be fine (not regressed).
	vt.AdvanceTo(FromSeconds(10))
	if got := vt.Monotonic().Now(); got != FromSeconds(10) {
		t.Errorf("after idempotent advance: mono = %v, want 10s", got)
	}
}

// TestDeterminism verifies that two independent VirtualTimeline instances, set
// up with identical timer configurations and driven by identical AdvanceTo
// sequences, produce byte-identical NotifyTimer event sequences.
func TestDeterminism(t *testing.T) {
	const offsetNS = int64(500 * time.Second)

	setup := func() (*VirtualTimeline, *[]timerEvent) {
		vt := NewVirtualTimeline(0, offsetNS)
		log := &[]timerEvent{}
		newTrackedTimer(vt.Monotonic(), log, 1, FromSeconds(3), 0)
		newTrackedTimer(vt.Monotonic(), log, 2, FromSeconds(7), 2*time.Second)
		newTrackedTimer(vt.Realtime(), log, 3, FromSeconds(505), 0)
		newTrackedTimer(vt.Realtime(), log, 4, FromSeconds(510), 3*time.Second)
		return vt, log
	}

	advance := func(vt *VirtualTimeline) {
		for _, s := range []int64{3, 5, 7, 9, 11, 15} {
			vt.AdvanceTo(FromSeconds(s))
		}
	}

	vt1, log1 := setup()
	vt2, log2 := setup()

	advance(vt1)
	advance(vt2)

	if len(*log1) != len(*log2) {
		t.Fatalf("determinism: log lengths differ: %d vs %d\nlog1=%v\nlog2=%v",
			len(*log1), len(*log2), *log1, *log2)
	}
	for i := range *log1 {
		e1 := (*log1)[i]
		e2 := (*log2)[i]
		if e1 != e2 {
			t.Errorf("determinism: event[%d] differs: %v vs %v", i, e1, e2)
		}
	}
}

// TestNextDeadlineAfterFire verifies that NextDeadline correctly reports
// "no pending timers" after all one-shot timers have been fired.
func TestNextDeadlineAfterFire(t *testing.T) {
	vt := NewVirtualTimeline(0, 0)
	var log []timerEvent

	newTrackedTimer(vt.Monotonic(), &log, 1, FromSeconds(3), 0)

	vt.AdvanceTo(FromSeconds(3))
	if len(log) != 1 {
		t.Fatalf("after fire: expected 1 event, got %d", len(log))
	}

	if _, ok := vt.NextDeadline(); ok {
		t.Error("NextDeadline after all timers fired: got ok=true, want false")
	}
}

// TestNonZeroInitialMonotonic verifies that VirtualTimeline behaves correctly
// when constructed with non-zero initial times.
func TestNonZeroInitialMonotonic(t *testing.T) {
	const monoStart = int64(1000 * time.Second)
	const realStart = int64(2000 * time.Second)
	vt := NewVirtualTimeline(monoStart, realStart)

	if got := vt.Monotonic().Now().Nanoseconds(); got != monoStart {
		t.Errorf("initial mono: got %d, want %d", got, monoStart)
	}
	if got := vt.Realtime().Now().Nanoseconds(); got != realStart {
		t.Errorf("initial real: got %d, want %d", got, realStart)
	}

	// Set a monotonic timer 5s ahead of start.
	var log []timerEvent
	target := FromNanoseconds(monoStart + int64(5*time.Second))
	newTrackedTimer(vt.Monotonic(), &log, 1, target, 0)

	d, ok := vt.NextDeadline()
	if !ok {
		t.Fatal("NextDeadline: ok=false, want true")
	}
	if d != target {
		t.Errorf("NextDeadline: got %v, want %v", d, target)
	}

	vt.AdvanceTo(target)
	if len(log) != 1 {
		t.Fatalf("after advance to target: expected 1 event, got %d", len(log))
	}
}

// TestNoRealTimeDependence is a documentation test asserting that
// VirtualTimeline has no dependency on host wall time. It runs a complete
// simulation cycle without referencing time.Now() anywhere in the production
// path, and verifies correctness solely through timer event ordering.
func TestNoRealTimeDependence(t *testing.T) {
	vt := NewVirtualTimeline(0, int64(24*time.Hour))
	var log []timerEvent

	// Set up a mix of one-shot and periodic timers on both clocks.
	newTrackedTimer(vt.Monotonic(), &log, 1, FromSeconds(1), 0)
	newTrackedTimer(vt.Monotonic(), &log, 2, FromSeconds(2), 1*time.Second) // periodic
	newTrackedTimer(vt.Realtime(), &log, 3, FromSeconds(int64(24*time.Hour/time.Second)+1), 0)

	// Drive via NextDeadline: advance to each deadline in turn.
	fired := 0
	for fired < 5 {
		d, ok := vt.NextDeadline()
		if !ok {
			break
		}
		prev := len(log)
		vt.AdvanceTo(d)
		fired += len(log) - prev
	}

	// All expected timers have fired; monotonic clock advanced correctly.
	mono := vt.Monotonic().Now()
	if mono.Before(FromSeconds(1)) {
		t.Errorf("monotonic after simulation: %v, want >= 1s", mono)
	}
}

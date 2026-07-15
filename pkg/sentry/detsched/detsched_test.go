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

package detsched

import (
	"testing"
	"time"
)

// noQuiesce is a convenience onQuiesce callback for tests that do not need
// quiescence simulation. It always returns false (no pending timer).
func noQuiesce() bool { return false }

// newSchedNoQ creates a Scheduler with a no-op quiescence callback.
func newSchedNoQ(seed uint64) *Scheduler {
	return NewScheduler(seed, noQuiesce)
}

// mustNotTimeout runs f and fails the test if it does not complete within d.
// Use for any test involving real goroutines blocked in the scheduler so that
// a deadlock becomes a timed test failure rather than a hung binary.
func mustNotTimeout(t *testing.T, d time.Duration, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		f()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("did not complete within %v", d)
	}
}

// makeBufCh returns a buffered chan struct{} (capacity 1) as both its
// send-end (chan struct{}) and receive-end (<-chan struct{}), so callers can
// send to it while passing only the read-only view to the scheduler.
func makeBufCh() (chan struct{}, <-chan struct{}) {
	ch := make(chan struct{}, 1)
	return ch, ch
}

// --- PRNG tests ---------------------------------------------------------------

// TestPRNGDeterminism verifies that two prngs seeded identically produce an
// identical sequence, and that a differently-seeded prng produces a different
// sequence.
func TestPRNGDeterminism(t *testing.T) {
	const seed1 uint64 = 0xdeadbeefcafebabe
	const seed2 uint64 = 0x0102030405060708
	const n = 64

	p1a := newPRNG(seed1)
	p1b := newPRNG(seed1)
	p2 := newPRNG(seed2)

	seq1a := make([]uint64, n)
	seq1b := make([]uint64, n)
	seq2 := make([]uint64, n)

	for i := range n {
		seq1a[i] = p1a.Uint64()
		seq1b[i] = p1b.Uint64()
		seq2[i] = p2.Uint64()
	}

	// Same seed → identical sequence.
	for i := range n {
		if seq1a[i] != seq1b[i] {
			t.Errorf("prng: seed1 mismatch at index %d: got %016x and %016x", i, seq1a[i], seq1b[i])
		}
	}

	// Different seed → different sequence.
	allEqual := true
	for i := range n {
		if seq1a[i] != seq2[i] {
			allEqual = false
			break
		}
	}
	if allEqual {
		t.Error("prng: different seeds produced identical sequences")
	}
}

// TestPRNGIntnDistribution verifies that Intn covers the entire range [0, n)
// over many draws.
func TestPRNGIntnDistribution(t *testing.T) {
	const n = 7
	const draws = 10000
	p := newPRNG(42)
	seen := make([]int, n)
	for range draws {
		v := p.Intn(n)
		if v < 0 || v >= n {
			t.Fatalf("prng.Intn(%d) returned out-of-range value %d", n, v)
		}
		seen[v]++
	}
	for i, count := range seen {
		if count == 0 {
			t.Errorf("prng.Intn(%d) never returned %d in %d draws", n, i, draws)
		}
	}
}

// TestPRNGIntnPanic verifies that Intn panics on non-positive input.
func TestPRNGIntnPanic(t *testing.T) {
	defer func() {
		if r := recover(); r == nil {
			t.Error("expected panic from Intn(0), got none")
		}
	}()
	p := newPRNG(1)
	p.Intn(0)
}

// --- Run-queue and blocked-IDs ordering tests ---------------------------------

// TestRunQueueOrdering verifies that insertRunQueue and removeRunQueue maintain
// sorted order regardless of insertion sequence.
func TestRunQueueOrdering(t *testing.T) {
	s := newSchedNoQ(0)

	ids := []uint64{5, 1, 9, 3, 7, 2, 8, 4, 6}
	for _, id := range ids {
		s.insertRunQueue(id)
	}

	snap := s.RunQueueSnapshot()
	for i := 1; i < len(snap); i++ {
		if snap[i] <= snap[i-1] {
			t.Errorf("runQueue not sorted at index %d: %v", i, snap)
		}
	}
	if len(snap) != len(ids) {
		t.Errorf("runQueue length: want %d, got %d", len(ids), len(snap))
	}

	// Remove the middle element and verify sort is maintained.
	s.removeRunQueue(5)
	snap = s.RunQueueSnapshot()
	for i := 1; i < len(snap); i++ {
		if snap[i] <= snap[i-1] {
			t.Errorf("runQueue not sorted after remove at index %d: %v", i, snap)
		}
	}
	for _, id := range snap {
		if id == 5 {
			t.Error("runQueue still contains removed id 5")
		}
	}
}

// TestRunQueueRemoveAbsent verifies that removing a non-existent ID is a no-op.
func TestRunQueueRemoveAbsent(t *testing.T) {
	s := newSchedNoQ(0)
	s.insertRunQueue(1)
	s.insertRunQueue(2)
	s.removeRunQueue(99)
	snap := s.RunQueueSnapshot()
	if len(snap) != 2 {
		t.Errorf("runQueue length after removing absent id: want 2, got %d", len(snap))
	}
}

// TestBlockedIDsOrdering verifies that insertBlockedIDs / removeBlockedIDs
// maintain sorted order.
func TestBlockedIDsOrdering(t *testing.T) {
	s := newSchedNoQ(0)
	for _, id := range []uint64{9, 3, 7, 1, 5} {
		s.insertBlockedIDs(id)
	}
	snap := s.BlockedSnapshot()
	for i := 1; i < len(snap); i++ {
		if snap[i] <= snap[i-1] {
			t.Errorf("blockedIDs not sorted at index %d: %v", i, snap)
		}
	}
	s.removeBlockedIDs(7)
	snap = s.BlockedSnapshot()
	for _, id := range snap {
		if id == 7 {
			t.Error("blockedIDs still contains removed id 7")
		}
	}
}

// --- Scheduler state-machine tests (under the lock; no goroutines) -----------

// scriptedEvent is a single event in a deterministic scheduling script.
// The scheduler's internal state is manipulated directly so that tests do not
// depend on real goroutines or timing.
type scriptedEvent struct {
	op   string          // "register", "unregister", "park", "ready", "grant"
	id   uint64          // target task ID
	wake []chan struct{}  // used by "park"; bidirectional so "ready" can send
}

// replayScript drives a scripted sequence of events and returns the ordered
// list of task IDs chosen by grantNextLocked.
//
//   - "register": insert a YIELDED task.
//   - "unregister": remove a task.
//   - "park": transition a task to BLOCKED with the given wake channels (not yet signalled).
//   - "ready": send a signal on the first wake channel of the event's id task.
//   - "grant": clear holder and invoke grantNextLocked; append the winner.
func replayScript(seed uint64, events []scriptedEvent) []uint64 {
	s := NewScheduler(seed, noQuiesce)
	var grants []uint64

	// wakes maps task ID → its wake channels (bidirectional, for "ready").
	wakes := make(map[uint64][]chan struct{})

	for _, ev := range events {
		switch ev.op {
		case "register":
			s.mu.Lock()
			if _, exists := s.tasks[ev.id]; !exists {
				s.tasks[ev.id] = &taskState{id: ev.id, status: statusYielded}
				s.insertRunQueue(ev.id)
			}
			s.mu.Unlock()

		case "unregister":
			s.mu.Lock()
			if st, exists := s.tasks[ev.id]; exists {
				delete(s.tasks, ev.id)
				switch st.status {
				case statusYielded:
					s.removeRunQueue(ev.id)
				case statusBlocked:
					s.removeBlockedIDs(ev.id)
				case statusRunning:
					s.holder = 0
				}
			}
			delete(wakes, ev.id)
			s.mu.Unlock()

		case "park":
			// Transition task to BLOCKED with the supplied (unready) channels.
			s.mu.Lock()
			if st, exists := s.tasks[ev.id]; exists {
				switch st.status {
				case statusYielded:
					s.removeRunQueue(ev.id)
				case statusRunning:
					s.holder = 0
				}
				rchans := make([]<-chan struct{}, len(ev.wake))
				for i, ch := range ev.wake {
					rchans[i] = ch
				}
				st.status = statusBlocked
				st.wakeChans = rchans
				s.insertBlockedIDs(ev.id)
				wakes[ev.id] = ev.wake
			}
			s.mu.Unlock()

		case "ready":
			// Signal the first wake channel of this task to make it runnable.
			if chs, ok := wakes[ev.id]; ok && len(chs) > 0 {
				select {
				case chs[0] <- struct{}{}:
				default:
				}
			}

		case "grant":
			// Explicitly pick the next holder.
			s.mu.Lock()
			s.holder = 0
			s.grantNextLocked()
			grants = append(grants, s.holder)
			s.mu.Unlock()
		}
	}
	return grants
}

// buildWakes creates n buffered channels and returns them as bidirectional and
// receive-only slices.
func buildWakes(n int) ([]chan struct{}, []<-chan struct{}) {
	bi := make([]chan struct{}, n)
	ro := make([]<-chan struct{}, n)
	for i := range n {
		ch := make(chan struct{}, 1)
		bi[i] = ch
		ro[i] = ch
	}
	return bi, ro
}

// --- Scheduler determinism tests (scripted) -----------------------------------

// TestSchedulerDeterminism verifies that the same seed + same scripted sequence
// produces identical grant orders, while a different seed can differ.
func TestSchedulerDeterminism(t *testing.T) {
	buildScript := func() []scriptedEvent {
		w1, _ := buildWakes(1)
		w2, _ := buildWakes(1)
		w3, _ := buildWakes(1)
		return []scriptedEvent{
			{op: "register", id: 1},
			{op: "register", id: 2},
			{op: "register", id: 3},
			{op: "register", id: 4},
			{op: "register", id: 5},
			{op: "grant"},
			{op: "grant"},
			// Park task 2; its channel is not yet ready.
			{op: "park", id: 2, wake: w1},
			{op: "grant"},
			{op: "grant"},
			// Make task 2 runnable.
			{op: "ready", id: 2},
			{op: "grant"},
			// Park tasks 1 and 3.
			{op: "park", id: 1, wake: w2},
			{op: "park", id: 3, wake: w3},
			{op: "grant"},
			{op: "grant"},
			// Wake task 1.
			{op: "ready", id: 1},
			{op: "grant"},
			{op: "unregister", id: 5},
			{op: "grant"},
			{op: "grant"},
			{op: "grant"},
		}
	}

	const seedA uint64 = 0xfeedface11223344
	const seedB uint64 = 0xabad1deabeeffeed

	grantsA1 := replayScript(seedA, buildScript())
	grantsA2 := replayScript(seedA, buildScript())
	grantsB := replayScript(seedB, buildScript())

	if len(grantsA1) == 0 {
		t.Fatal("no grants produced by script")
	}
	if len(grantsA1) != len(grantsA2) {
		t.Fatalf("same seed produced sequences of different length: %d vs %d", len(grantsA1), len(grantsA2))
	}
	for i := range grantsA1 {
		if grantsA1[i] != grantsA2[i] {
			t.Errorf("same seed: grant[%d] mismatch: %d vs %d", i, grantsA1[i], grantsA2[i])
		}
	}

	if len(grantsB) > 0 && len(grantsA1) == len(grantsB) {
		allSame := true
		for i := range grantsA1 {
			if grantsA1[i] != grantsB[i] {
				allSame = false
				break
			}
		}
		if allSame {
			t.Error("different seeds produced identical grant sequences")
		}
	}
}

// TestSchedulerGrantsAllRunnable verifies that over many grants with a fixed
// YIELDED set, every task eventually receives the token.
func TestSchedulerGrantsAllRunnable(t *testing.T) {
	const numTasks = 8
	const numGrants = 400

	script := make([]scriptedEvent, 0, numTasks+numGrants)
	for i := uint64(1); i <= numTasks; i++ {
		script = append(script, scriptedEvent{op: "register", id: i})
	}
	for range numGrants {
		script = append(script, scriptedEvent{op: "grant"})
	}

	grants := replayScript(0xc0ffee, script)
	seen := make(map[uint64]int)
	for _, id := range grants {
		seen[id]++
	}
	for i := uint64(1); i <= numTasks; i++ {
		if seen[i] == 0 {
			t.Errorf("task %d was never granted in %d grants", i, numGrants)
		}
	}
}

// --- Nil-receiver / disabled mode tests ---------------------------------------

func TestNilSchedulerEnabled(t *testing.T) {
	var s *Scheduler
	if s.Enabled() {
		t.Error("nil Scheduler.Enabled() returned true")
	}
	if got := s.Holder(); got != 0 {
		t.Errorf("nil Scheduler.Holder() = %d, want 0", got)
	}
	if snap := s.RunQueueSnapshot(); snap != nil {
		t.Errorf("nil Scheduler.RunQueueSnapshot() = %v, want nil", snap)
	}
	if snap := s.BlockedSnapshot(); snap != nil {
		t.Errorf("nil Scheduler.BlockedSnapshot() = %v, want nil", snap)
	}
	if idle, ext, tot := s.Quiescent(); idle || ext != 0 || tot != 0 {
		t.Errorf("nil Scheduler.Quiescent() = (%v, %d, %d), want (false, 0, 0)", idle, ext, tot)
	}
	if s.TryGrant() {
		t.Error("nil Scheduler.TryGrant() returned true")
	}
}

func TestNilSchedulerNoPanic(t *testing.T) {
	var s *Scheduler
	s.Register(1)
	s.Acquire(1)
	s.Release(1)
	ch, _ := makeBufCh()
	s.Park(1, []<-chan struct{}{ch}, false)
	s.Unregister(1)
}

// --- Register/Unregister lifecycle tests -------------------------------------

func TestRegisterZeroPanic(t *testing.T) {
	defer func() {
		if r := recover(); r == nil {
			t.Error("expected panic from Register(0), got none")
		}
	}()
	s := newSchedNoQ(0)
	s.Register(0)
}

func TestRegisterDuplicatePanic(t *testing.T) {
	defer func() {
		if r := recover(); r == nil {
			t.Error("expected panic from duplicate Register, got none")
		}
	}()
	s := newSchedNoQ(0)
	s.Register(1)
	s.Register(1)
}

// TestRegisterGrantsHolder verifies that after registration the initial holder
// is set deterministically by the PRNG (not by goroutine race).
func TestRegisterGrantsHolder(t *testing.T) {
	s := newSchedNoQ(42)
	s.Register(1)
	if s.Holder() != 1 {
		t.Errorf("after first Register: Holder() = %d, want 1", s.Holder())
	}
	s.Register(2)
	// holder should still be whoever was pre-granted; task 1 was the only
	// candidate at first Register so it was chosen.
	if s.Holder() != 1 {
		t.Errorf("after second Register: Holder() = %d, want 1 (pre-granted from first register)", s.Holder())
	}
}

// --- Token acquire/release tests (single-goroutine, no concurrency) -----------

func TestAcquireReleaseSingleTask(t *testing.T) {
	s := newSchedNoQ(1)
	s.Register(1)
	s.Acquire(1)
	if s.Holder() != 1 {
		t.Errorf("after Acquire: Holder() = %d, want 1", s.Holder())
	}
	s.Release(1)
	// Sole task is YIELDED again and gets re-granted.
	if s.Holder() != 1 {
		t.Errorf("after Release (sole task): Holder() = %d, want 1", s.Holder())
	}
}

// TestAcquireReleaseTwoTasks: after one task parks with an unready channel,
// the other must hold the token.
func TestAcquireReleaseTwoTasks(t *testing.T) {
	// Seed chosen so task 1 is the initial holder.
	s := newSchedNoQ(1)
	s.Register(1)
	// After Register(1): holder = 1, runQueue = [].
	s.Register(2)
	// After Register(2): task 2 goes to YIELDED/runQueue, holder stays 1.
	if s.Holder() != 1 {
		t.Skipf("seed 1 chose task %d as initial holder; test assumes 1", s.Holder())
	}

	// Park task 1 with an unready channel; only task 2 remains YIELDED.
	emptyWake := make(chan struct{}, 1) // not signalled
	s.mu.Lock()
	st1 := s.tasks[1]
	st1.status = statusBlocked
	st1.wakeChans = []<-chan struct{}{emptyWake}
	s.holder = 0
	s.insertBlockedIDs(1)
	s.grantNextLocked()
	winner := s.holder
	s.mu.Unlock()

	if winner != 2 {
		t.Errorf("after parking task 1: Holder() = %d, want 2", winner)
	}
}

// --- Park/wake tests ----------------------------------------------------------

// TestParkBlockedNotSelected: BLOCKED tasks with no ready channels are excluded
// from selection; the scheduler stays idle (holder == 0) but does NOT latch any
// terminal state — the structural deadlock decision is made by the kernel poller
// via Quiescent, not by the scheduler.
func TestParkBlockedNotSelected(t *testing.T) {
	s := newSchedNoQ(0)

	ch1 := make(chan struct{}, 1) // empty
	ch2 := make(chan struct{}, 1) // empty

	s.mu.Lock()
	s.tasks[1] = &taskState{id: 1, status: statusBlocked, wakeChans: []<-chan struct{}{ch1}}
	s.tasks[2] = &taskState{id: 2, status: statusBlocked, wakeChans: []<-chan struct{}{ch2}}
	s.insertBlockedIDs(1)
	s.insertBlockedIDs(2)
	s.holder = 0
	s.grantNextLocked()
	winner := s.holder
	s.mu.Unlock()

	if winner != 0 {
		t.Errorf("selected task %d despite no ready wake channels; want 0", winner)
	}

	// Quiescent reports the structural state for the poller: idle, two blocked
	// tasks, no external waiter.
	idle, ext, tot := s.Quiescent()
	if !idle {
		t.Error("Quiescent: expected idle (holder == 0)")
	}
	if tot != 2 {
		t.Errorf("Quiescent: blockedTotal = %d, want 2", tot)
	}
	if ext != 0 {
		t.Errorf("Quiescent: blockedExternal = %d, want 0", ext)
	}

	// The scheduler is NOT latched: if a wake channel becomes ready, a later
	// TryGrant must still be able to grant the token.
	ch1 <- struct{}{}
	if !s.TryGrant() {
		t.Error("TryGrant made no progress after a wake channel became ready (scheduler wrongly latched)")
	}
}

// TestParkImmediatelyRunnable: a BLOCKED task whose channel is pre-signalled
// is immediately included in the runnable set.
func TestParkImmediatelyRunnable(t *testing.T) {
	s := newSchedNoQ(0)

	ch1 := make(chan struct{}, 1)
	ch1 <- struct{}{} // pre-signal: task 1 is immediately runnable

	s.mu.Lock()
	s.tasks[1] = &taskState{id: 1, status: statusBlocked, wakeChans: []<-chan struct{}{ch1}}
	s.insertBlockedIDs(1)
	s.holder = 0
	s.grantNextLocked()
	winner := s.holder
	s.mu.Unlock()

	if winner != 1 {
		t.Errorf("expected task 1 (pre-signalled) to be granted, got %d", winner)
	}
}

// TestParkWakeAfterBlock: a wake signal sent after Park marks the task BLOCKED
// is not lost — the scheduler sees it at the next grant.
func TestParkWakeAfterBlock(t *testing.T) {
	s := newSchedNoQ(0)

	ch1 := make(chan struct{}, 1) // empty at first
	ch2 := make(chan struct{}, 1) // empty at first

	s.mu.Lock()
	s.tasks[1] = &taskState{id: 1, status: statusBlocked, wakeChans: []<-chan struct{}{ch1}}
	s.tasks[2] = &taskState{id: 2, status: statusBlocked, wakeChans: []<-chan struct{}{ch2}}
	s.insertBlockedIDs(1)
	s.insertBlockedIDs(2)
	s.holder = 0
	s.mu.Unlock()

	// Signal task 2's channel AFTER parking (simulates a timer or futex wake).
	ch2 <- struct{}{}

	// Now grant — task 2 is the only runnable task.
	s.mu.Lock()
	s.grantNextLocked()
	winner := s.holder
	s.mu.Unlock()

	if winner != 2 {
		t.Errorf("expected task 2 (signalled after park), got %d", winner)
	}
}

// TestYieldedAndBlockedMerge: when both YIELDED and BLOCKED-ready tasks exist,
// grantNextLocked's candidate list includes both; the PRNG picks from the union.
func TestYieldedAndBlockedMerge(t *testing.T) {
	// Run many grants and verify that both YIELDED and BLOCKED-ready tasks are
	// selected (i.e., neither is systematically excluded).
	const rounds = 200
	seen := make(map[uint64]int)

	ch3 := make(chan struct{}, 1)
	ch3 <- struct{}{} // task 3 is BLOCKED-ready

	for round := range rounds {
		seed := uint64(round) * 0x9e3779b97f4a7c15
		s := NewScheduler(seed, noQuiesce)
		s.mu.Lock()
		// Task 1: YIELDED.
		s.tasks[1] = &taskState{id: 1, status: statusYielded}
		s.insertRunQueue(1)
		// Task 2: YIELDED.
		s.tasks[2] = &taskState{id: 2, status: statusYielded}
		s.insertRunQueue(2)
		// Task 3: BLOCKED with pre-signalled channel.
		s.tasks[3] = &taskState{id: 3, status: statusBlocked, wakeChans: []<-chan struct{}{ch3}}
		s.insertBlockedIDs(3)
		s.holder = 0
		s.grantNextLocked()
		seen[s.holder]++
		s.mu.Unlock()
	}

	for _, id := range []uint64{1, 2, 3} {
		if seen[id] == 0 {
			t.Errorf("task %d was never selected in %d rounds", id, rounds)
		}
	}
}

// TestParkDeterminism: same seed + same wake-readiness pattern → same grant order.
func TestParkDeterminism(t *testing.T) {
	buildAndRun := func(seed uint64) []uint64 {
		s := NewScheduler(seed, noQuiesce)

		// Three tasks: 1 is YIELDED; 2 and 3 are BLOCKED with pre-signalled channels.
		ch2 := make(chan struct{}, 1)
		ch3 := make(chan struct{}, 1)
		ch2 <- struct{}{}
		ch3 <- struct{}{}

		s.mu.Lock()
		s.tasks[1] = &taskState{id: 1, status: statusYielded}
		s.insertRunQueue(1)
		s.tasks[2] = &taskState{id: 2, status: statusBlocked, wakeChans: []<-chan struct{}{ch2}}
		s.insertBlockedIDs(2)
		s.tasks[3] = &taskState{id: 3, status: statusBlocked, wakeChans: []<-chan struct{}{ch3}}
		s.insertBlockedIDs(3)
		s.holder = 0

		var grants []uint64
		for range 6 {
			s.grantNextLocked()
			grants = append(grants, s.holder)
			// Re-queue the winner as YIELDED for the next round.
			if s.holder != 0 {
				winner := s.holder
				st := s.tasks[winner]
				st.status = statusYielded
				st.wakeChans = nil
				s.removeBlockedIDs(winner) // no-op if not in blocked
				s.insertRunQueue(winner)
				s.holder = 0
			}
		}
		s.mu.Unlock()
		return grants
	}

	const seedA uint64 = 0xaaaa000011110000
	const seedB uint64 = 0xbbbb000022220000

	g1 := buildAndRun(seedA)
	g2 := buildAndRun(seedA)
	gB := buildAndRun(seedB)

	if len(g1) == 0 {
		t.Fatal("no grants produced")
	}
	for i := range g1 {
		if g1[i] != g2[i] {
			t.Errorf("same-seed grant[%d] mismatch: %d vs %d", i, g1[i], g2[i])
		}
	}
	_ = gB // different seed; we just verify it compiles/runs
}

// --- Quiescence tests ---------------------------------------------------------

// TestQuiescenceCallbackInvoked: onQuiesce fires when all tasks are BLOCKED
// with empty channels; after it signals a channel the right task is granted.
func TestQuiescenceCallbackInvoked(t *testing.T) {
	ch1 := make(chan struct{}, 1) // task 1's channel; onQuiesce will signal it
	ch2 := make(chan struct{}, 1) // task 2's channel; stays empty

	invoked := 0
	onQ := func() bool {
		invoked++
		select {
		case ch1 <- struct{}{}:
		default:
		}
		return true
	}

	s := NewScheduler(0, onQ)
	s.mu.Lock()
	s.tasks[1] = &taskState{id: 1, status: statusBlocked, wakeChans: []<-chan struct{}{ch1}}
	s.tasks[2] = &taskState{id: 2, status: statusBlocked, wakeChans: []<-chan struct{}{ch2}}
	s.insertBlockedIDs(1)
	s.insertBlockedIDs(2)
	s.holder = 0
	s.grantNextLocked()
	winner := s.holder
	s.mu.Unlock()

	if invoked == 0 {
		t.Error("onQuiesce was not called when all tasks were blocked with empty channels")
	}
	if winner != 1 {
		t.Errorf("expected task 1 (whose channel onQuiesce signalled), got %d", winner)
	}
}

// TestQuiescenceFalseDeadlock: when onQuiesce returns false the scheduler stays
// idle (holder == 0) and does not hang. It does NOT latch a terminal state; the
// structural-deadlock condition is reported through Quiescent for the poller.
func TestQuiescenceFalseDeadlock(t *testing.T) {
	invoked := 0
	onQ := func() bool {
		invoked++
		return false
	}

	s := NewScheduler(0, onQ)
	ch := make(chan struct{}, 1)

	s.mu.Lock()
	s.tasks[1] = &taskState{id: 1, status: statusBlocked, wakeChans: []<-chan struct{}{ch}}
	s.insertBlockedIDs(1)
	s.holder = 0
	s.grantNextLocked()
	winner := s.holder
	s.mu.Unlock()

	if invoked == 0 {
		t.Error("onQuiesce was not called")
	}
	if winner != 0 {
		t.Errorf("holder should be 0 when no task is runnable, got %d", winner)
	}
	// Structural-deadlock condition reported (idle, one blocked task, no
	// external waiter), but the scheduler is not latched.
	idle, ext, tot := s.Quiescent()
	if !idle || tot != 1 || ext != 0 {
		t.Errorf("Quiescent() = (%v, %d, %d), want (true, 0, 1)", idle, ext, tot)
	}
}

// TestQuiescenceNilOnQuiesce: a nil onQuiesce is treated as "always return
// false"; the scheduler stays idle without panicking.
func TestQuiescenceNilOnQuiesce(t *testing.T) {
	s := NewScheduler(0, nil)
	ch := make(chan struct{}, 1)

	s.mu.Lock()
	s.tasks[1] = &taskState{id: 1, status: statusBlocked, wakeChans: []<-chan struct{}{ch}}
	s.insertBlockedIDs(1)
	s.holder = 0
	s.grantNextLocked() // must not panic
	winner := s.holder
	s.mu.Unlock()

	if winner != 0 {
		t.Errorf("holder should be 0 with nil onQuiesce and no ready channels, got %d", winner)
	}
}

// TestNotLatchedAfterIdle: after the scheduler goes idle with all tasks blocked
// and no ready channel (the old "terminal deadlock"), it must NOT latch — once a
// wake channel becomes ready, TryGrant grants the token. This is the core
// behavioral change from the removed terminal-deadlock latch.
func TestNotLatchedAfterIdle(t *testing.T) {
	s := newSchedNoQ(0)
	ch := make(chan struct{}, 1)

	s.mu.Lock()
	s.tasks[1] = &taskState{id: 1, status: statusBlocked, wakeChans: []<-chan struct{}{ch}}
	s.insertBlockedIDs(1)
	s.holder = 0
	s.grantNextLocked() // goes idle: no runnable task, onQuiesce false
	if s.holder != 0 {
		s.mu.Unlock()
		t.Fatalf("expected idle (holder == 0) after grantNextLocked, got %d", s.holder)
	}
	s.mu.Unlock()

	// An async wake lands. A later TryGrant (as the kernel poller would issue)
	// must pick it up and grant the token — proving no terminal latch.
	ch <- struct{}{}
	if !s.TryGrant() {
		t.Fatal("TryGrant made no progress after the wake channel became ready")
	}
	if s.Holder() != 1 {
		t.Errorf("after TryGrant: Holder() = %d, want 1", s.Holder())
	}
}

// --- External-waiter accounting + TryGrant / Quiescent tests ------------------

// TestExternalWaiterAccountingPark verifies that Park(external=true) increments
// externalWaiters and that being granted the token (BLOCKED → RUNNING)
// decrements it back to zero.
func TestExternalWaiterAccountingPark(t *testing.T) {
	const timeout = 2 * time.Second
	s := newSchedNoQ(0)
	s.Register(1)
	s.Register(2)

	// Pre-signal the wake channel so Park's grantNextLocked sees it ready and
	// immediately re-grants task 2 (BLOCKED → RUNNING), exercising the decrement.
	wakeC, rWakeC := makeBufCh()
	wakeC <- struct{}{}

	parkDone := make(chan struct{})
	go func() {
		s.Acquire(2)
		// While task 2 is RUNNING, no external waiter yet.
		if _, ext, _ := s.Quiescent(); ext != 0 {
			panic("externalWaiters non-zero before any external park")
		}
		s.Park(2, []<-chan struct{}{rWakeC}, true)
		close(parkDone)
	}()
	go func() {
		s.Acquire(1)
		s.Unregister(1)
	}()

	select {
	case <-parkDone:
	case <-time.After(timeout):
		t.Fatalf("Park did not return within %v", timeout)
	}

	// Task 2 was granted (RUNNING) again, so the external-waiter count must be
	// balanced back to zero.
	if _, ext, _ := s.Quiescent(); ext != 0 {
		t.Errorf("externalWaiters = %d after external waiter was granted, want 0", ext)
	}
}

// TestExternalWaiterAccountingUnregister verifies that unregistering a task that
// is BLOCKED as an external waiter decrements externalWaiters.
func TestExternalWaiterAccountingUnregister(t *testing.T) {
	s := newSchedNoQ(0)

	ch := make(chan struct{}, 1) // empty: task stays blocked
	s.mu.Lock()
	s.tasks[1] = &taskState{id: 1, status: statusBlocked, wakeChans: []<-chan struct{}{ch}, external: true}
	s.insertBlockedIDs(1)
	s.externalWaiters = 1
	s.holder = 0
	s.mu.Unlock()

	if _, ext, _ := s.Quiescent(); ext != 1 {
		t.Fatalf("setup: externalWaiters = %d, want 1", ext)
	}

	s.Unregister(1)

	if _, ext, tot := s.Quiescent(); ext != 0 || tot != 0 {
		t.Errorf("after Unregister of external waiter: (ext, tot) = (%d, %d), want (0, 0)", ext, tot)
	}
}

// TestQuiescentExternalVsInternal verifies that Quiescent distinguishes external
// from internal (task-driven) blocked tasks: an external park is reported in
// blockedExternal, an internal one is not.
func TestQuiescentExternalVsInternal(t *testing.T) {
	s := newSchedNoQ(0)

	chA := make(chan struct{}, 1) // internal waiter, empty
	chB := make(chan struct{}, 1) // external waiter, empty
	s.mu.Lock()
	s.tasks[1] = &taskState{id: 1, status: statusBlocked, wakeChans: []<-chan struct{}{chA}, external: false}
	s.tasks[2] = &taskState{id: 2, status: statusBlocked, wakeChans: []<-chan struct{}{chB}, external: true}
	s.insertBlockedIDs(1)
	s.insertBlockedIDs(2)
	s.externalWaiters = 1
	s.holder = 0
	s.mu.Unlock()

	idle, ext, tot := s.Quiescent()
	if !idle {
		t.Error("Quiescent: expected idle")
	}
	if tot != 2 {
		t.Errorf("Quiescent: blockedTotal = %d, want 2", tot)
	}
	if ext != 1 {
		t.Errorf("Quiescent: blockedExternal = %d, want 1", ext)
	}
}

// TestTryGrantGrantsAfterWake verifies that TryGrant makes no progress while all
// blocked tasks' channels are empty, then grants the token once a wake channel
// becomes ready (the kernel poller's async-wake resume path).
func TestTryGrantGrantsAfterWake(t *testing.T) {
	s := newSchedNoQ(0)

	ch := make(chan struct{}, 1) // empty
	s.mu.Lock()
	s.tasks[1] = &taskState{id: 1, status: statusBlocked, wakeChans: []<-chan struct{}{ch}}
	s.insertBlockedIDs(1)
	s.holder = 0
	s.mu.Unlock()

	// No ready channel: TryGrant must not grant.
	if s.TryGrant() {
		t.Fatal("TryGrant granted the token with no ready wake channel")
	}
	if s.Holder() != 0 {
		t.Errorf("Holder() = %d after failed TryGrant, want 0", s.Holder())
	}

	// Wake lands asynchronously.
	ch <- struct{}{}

	// Now TryGrant must grant task 1.
	if !s.TryGrant() {
		t.Fatal("TryGrant made no progress after the wake channel became ready")
	}
	if s.Holder() != 1 {
		t.Errorf("after TryGrant: Holder() = %d, want 1", s.Holder())
	}
}

// TestTryGrantNoOpWhenHeld verifies that TryGrant is a no-op (returns false)
// when a task already holds the token — the poller must stay out of the way
// while the system is making progress.
func TestTryGrantNoOpWhenHeld(t *testing.T) {
	s := newSchedNoQ(1)
	s.Register(1)
	s.Acquire(1)
	if s.Holder() != 1 {
		t.Fatalf("setup: Holder() = %d, want 1", s.Holder())
	}
	if s.TryGrant() {
		t.Error("TryGrant returned true while a task held the token")
	}
	if s.Holder() != 1 {
		t.Errorf("TryGrant changed the holder: got %d, want 1", s.Holder())
	}
}

// --- Concurrency / real-goroutine tests ---------------------------------------

// TestConcurrentAcquireRelease: two goroutines repeatedly acquire and release
// the token; verify mutual exclusion and that both make progress.
func TestConcurrentAcquireRelease(t *testing.T) {
	const iterations = 50
	const timeout = 5 * time.Second

	s := newSchedNoQ(0xc0ffee)
	s.Register(1)
	s.Register(2)

	done1 := make(chan struct{})
	done2 := make(chan struct{})

	runTask := func(id uint64, done chan struct{}) {
		for range iterations {
			s.Acquire(id)
			// Holder must be this task.
			if h := s.Holder(); h != id {
				// We cannot call t.Errorf from a non-test goroutine after t has
				// potentially returned; use a panic to surface the failure.
				panic("concurrent holder violation")
			}
			s.Release(id)
		}
		// A finished task MUST Unregister so the scheduler stops treating its
		// ID as runnable; otherwise grantNextLocked could grant the token to a
		// task whose goroutine has exited, stranding the other task. (The kernel
		// honors this contract via Unregister in Task.run's exit path.)
		s.Unregister(id)
		close(done)
	}

	mustNotTimeout(t, timeout, func() {
		go runTask(1, done1)
		go runTask(2, done2)
		<-done1
		<-done2
	})
}

// TestParkRealGoroutine: a goroutine calls Park; the scheduler grants it the
// token once the wake channel becomes ready.
//
// Design:
//   - Two tasks. Task 1 acquires then unregisters (giving up the token), so
//     task 2 becomes the sole holder.
//   - We pre-signal wakeC BEFORE task 2 calls Park so that when Park's
//     grantNextLocked fires it sees len(wakeC) > 0 and immediately selects
//     task 2 — no timing race.
//   - This also validates the "already-ready wake channel" fast path.
func TestParkRealGoroutine(t *testing.T) {
	const timeout = 2 * time.Second

	s := newSchedNoQ(0)
	s.Register(1)
	s.Register(2)

	// Pre-signal the wake channel so Park's grantNextLocked will see it ready.
	wakeC, rWakeC := makeBufCh()
	wakeC <- struct{}{}

	parkDone := make(chan struct{})

	// Task 2 goroutine: wait for the token (task 1 will release it), then park.
	go func() {
		s.Acquire(2)
		s.Park(2, []<-chan struct{}{rWakeC}, false)
		close(parkDone)
	}()

	// Task 1 goroutine: acquire (task 1 may or may not be the initial holder),
	// then unregister to transfer the token to task 2.
	go func() {
		s.Acquire(1)
		s.Unregister(1)
	}()

	select {
	case <-parkDone:
		// Park returned — task 2 has the token.
	case <-time.After(timeout):
		t.Fatalf("Park did not return within %v", timeout)
	}

	if s.Holder() != 2 {
		t.Errorf("after Park returned: Holder() = %d, want 2", s.Holder())
	}
}

// --- Regression tests ---------------------------------------------------------

// TestPreGrantNoDeadlock: grantNextLocked may set holder=id before the task
// calls Acquire. The task must detect this via the fast path (holder==id) and
// return without blocking.
func TestPreGrantNoDeadlock(t *testing.T) {
	const timeout = 2 * time.Second

	s := newSchedNoQ(42)
	s.Register(1)
	s.Register(2)

	// Bring both tasks to YIELDED, clear holder (quiescent state).
	s.mu.Lock()
	for _, st := range s.tasks {
		st.status = statusYielded
		st.resume = nil
	}
	s.runQueue = []uint64{1, 2}
	s.blockedIDs = s.blockedIDs[:0]
	s.holder = 0
	// Pre-grant: sets holder=X, waiting==nil.
	s.grantNextLocked()
	preGranted := s.holder
	s.mu.Unlock()

	if preGranted == 0 {
		t.Fatal("grantNextLocked with two YIELDED tasks produced no holder")
	}

	done := make(chan struct{})
	go func() {
		s.Acquire(preGranted) // must return immediately via fast path
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(timeout):
		t.Fatalf("Acquire deadlocked: did not return within %v (pre-grant regression)", timeout)
	}

	if s.Holder() != preGranted {
		t.Errorf("after Acquire: Holder() = %d, want %d", s.Holder(), preGranted)
	}
}

// TestBootstrapDeterminism: two schedulers with the same seed and registration
// order must produce the same initial holder.
func TestBootstrapDeterminism(t *testing.T) {
	const seedA uint64 = 0xdeadbeef01234567
	const seedB uint64 = 0xfeedface89abcdef

	ids := []uint64{10, 20, 30, 40, 50}
	newWithIDs := func(seed uint64) *Scheduler {
		s := NewScheduler(seed, noQuiesce)
		for _, id := range ids {
			s.Register(id)
		}
		return s
	}

	sA1 := newWithIDs(seedA)
	sA2 := newWithIDs(seedA)
	_ = newWithIDs(seedB)

	h1 := sA1.Holder()
	h2 := sA2.Holder()

	if h1 != h2 {
		t.Errorf("same seed: holder mismatch: %d vs %d", h1, h2)
	}
	found := false
	for _, id := range ids {
		if h1 == id {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("initial holder %d not in registered IDs %v", h1, ids)
	}
}

// TestScriptedDeterminism: a fixed park/ready/grant script with same seed must
// produce identical grant sequences.
func TestScriptedDeterminism(t *testing.T) {
	buildScript := func() []scriptedEvent {
		w1, _ := buildWakes(1)
		w2, _ := buildWakes(1)
		w3, _ := buildWakes(1)
		return []scriptedEvent{
			{op: "register", id: 100},
			{op: "register", id: 200},
			{op: "register", id: 300},
			{op: "grant"},
			{op: "grant"},
			{op: "grant"},
			{op: "park", id: 200, wake: w1},
			{op: "grant"},
			{op: "grant"},
			{op: "ready", id: 200},
			{op: "grant"},
			{op: "grant"},
			{op: "grant"},
			{op: "park", id: 100, wake: w2},
			{op: "park", id: 300, wake: w3},
			{op: "ready", id: 300},
			{op: "grant"},
			{op: "grant"},
		}
	}

	const seedX uint64 = 0x1111111122222222
	const seedY uint64 = 0x3333333344444444

	gX1 := replayScript(seedX, buildScript())
	gX2 := replayScript(seedX, buildScript())
	gY := replayScript(seedY, buildScript())

	if len(gX1) == 0 {
		t.Fatal("no grants produced by script")
	}
	if len(gX1) != len(gX2) {
		t.Fatalf("same seed: length mismatch: %d vs %d", len(gX1), len(gX2))
	}
	for i := range gX1 {
		if gX1[i] != gX2[i] {
			t.Errorf("same seed: grant[%d] mismatch: %d vs %d", i, gX1[i], gX2[i])
		}
	}
	if len(gY) > 0 && len(gX1) == len(gY) {
		allSame := true
		for i := range gX1 {
			if gX1[i] != gY[i] {
				allSame = false
				break
			}
		}
		if allSame {
			t.Error("different seeds produced identical grant sequences")
		}
	}
}

// TestEnabledNonNil verifies that Enabled returns true for a non-nil Scheduler.
func TestEnabledNonNil(t *testing.T) {
	s := newSchedNoQ(0)
	if !s.Enabled() {
		t.Error("non-nil Scheduler.Enabled() returned false")
	}
}

// --- DecisionDigest tests -----------------------------------------------------

// TestDecisionDigestNilScheduler verifies that DecisionDigest on a nil
// *Scheduler returns (0, 0) without panicking.
func TestDecisionDigestNilScheduler(t *testing.T) {
	var s *Scheduler
	digest, steps := s.DecisionDigest()
	if digest != 0 || steps != 0 {
		t.Errorf("nil Scheduler.DecisionDigest() = (%d, %d), want (0, 0)", digest, steps)
	}
}

// TestDecisionDigestZeroBeforeGrants verifies that a fresh Scheduler has
// digest=0 and steps=0 before any grants are made.
func TestDecisionDigestZeroBeforeGrants(t *testing.T) {
	s := newSchedNoQ(42)
	digest, steps := s.DecisionDigest()
	if digest != 0 || steps != 0 {
		t.Errorf("fresh Scheduler.DecisionDigest() = (%d, %d), want (0, 0)", digest, steps)
	}
}

// TestDecisionDigestAdvancesWithGrants verifies that the digest and step count
// advance exactly once per grant.
func TestDecisionDigestAdvancesWithGrants(t *testing.T) {
	const numGrants = 5

	// Drive the scheduler directly under the lock so we can read digest/steps
	// after each individual grantNextLocked call.
	s := newSchedNoQ(0x1234)
	s.mu.Lock()
	for _, id := range []uint64{1, 2, 3} {
		s.tasks[id] = &taskState{id: id, status: statusYielded}
		s.insertRunQueue(id)
	}
	var prevDigest uint64
	var prevSteps uint64
	for i := range numGrants {
		s.holder = 0
		s.grantNextLocked()
		d, st := s.digest, s.steps
		if st != uint64(i+1) {
			t.Errorf("after grant %d: steps=%d, want %d", i+1, st, i+1)
		}
		if i > 0 && d == prevDigest {
			// The digest must change with each grant (with overwhelming probability
			// for distinct task IDs and the FNV-1a mix). A collision here would
			// require nextID == 0 XOR prevDigest, which cannot happen because task
			// IDs are 1, 2, 3.
			t.Errorf("digest did not change at grant %d: still 0x%x", i+1, d)
		}
		// Re-queue the winner so subsequent grants have a candidate.
		if s.holder != 0 {
			winner := s.holder
			st2 := s.tasks[winner]
			st2.status = statusYielded
			s.insertRunQueue(winner)
			s.holder = 0
		}
		prevDigest = d
		prevSteps = st
	}
	_ = prevSteps
	s.mu.Unlock()
}

// TestDecisionDigestSameSeedSameDigest is the core oracle test: two Schedulers
// with the same seed and the same scripted grant sequence must produce an
// identical (digest, steps) pair. A different seed or different sequence must
// produce a different digest (with overwhelming probability).
func TestDecisionDigestSameSeedSameDigest(t *testing.T) {
	// buildAndDigest runs a scripted sequence and returns the final digest.
	buildAndDigest := func(seed uint64, events []scriptedEvent) (uint64, uint64) {
		s := NewScheduler(seed, noQuiesce)
		wakes := make(map[uint64][]chan struct{})

		s.mu.Lock()
		for _, ev := range events {
			switch ev.op {
			case "register":
				if _, exists := s.tasks[ev.id]; !exists {
					s.tasks[ev.id] = &taskState{id: ev.id, status: statusYielded}
					s.insertRunQueue(ev.id)
				}
			case "park":
				if st, exists := s.tasks[ev.id]; exists {
					switch st.status {
					case statusYielded:
						s.removeRunQueue(ev.id)
					case statusRunning:
						s.holder = 0
					}
					rchans := make([]<-chan struct{}, len(ev.wake))
					for i, ch := range ev.wake {
						rchans[i] = ch
					}
					st.status = statusBlocked
					st.wakeChans = rchans
					s.insertBlockedIDs(ev.id)
					wakes[ev.id] = ev.wake
				}
			case "ready":
				if chs, ok := wakes[ev.id]; ok && len(chs) > 0 {
					select {
					case chs[0] <- struct{}{}:
					default:
					}
				}
			case "grant":
				s.holder = 0
				s.grantNextLocked()
				// Re-queue the winner as YIELDED so subsequent grants have candidates.
				if s.holder != 0 {
					winner := s.holder
					wst := s.tasks[winner]
					wst.status = statusYielded
					s.removeBlockedIDs(winner) // no-op if not blocked
					s.insertRunQueue(winner)
					s.holder = 0
				}
			}
		}
		d, st := s.digest, s.steps
		s.mu.Unlock()
		return d, st
	}

	buildScript := func() []scriptedEvent {
		w1, _ := buildWakes(1)
		w2, _ := buildWakes(1)
		return []scriptedEvent{
			{op: "register", id: 10},
			{op: "register", id: 20},
			{op: "register", id: 30},
			{op: "grant"},
			{op: "grant"},
			{op: "park", id: 20, wake: w1},
			{op: "grant"},
			{op: "ready", id: 20},
			{op: "grant"},
			{op: "grant"},
			{op: "park", id: 10, wake: w2},
			{op: "ready", id: 10},
			{op: "grant"},
			{op: "grant"},
			{op: "grant"},
		}
	}

	const seedA uint64 = 0xaabbccdd11223344
	const seedB uint64 = 0x9988776655443322

	// Same seed, same script → identical digest and steps.
	d1, st1 := buildAndDigest(seedA, buildScript())
	d2, st2 := buildAndDigest(seedA, buildScript())
	if st1 == 0 {
		t.Fatal("no grants were recorded (steps == 0)")
	}
	if d1 != d2 {
		t.Errorf("same seed: digest mismatch: 0x%x vs 0x%x", d1, d2)
	}
	if st1 != st2 {
		t.Errorf("same seed: steps mismatch: %d vs %d", st1, st2)
	}

	// Different seed → different digest (with overwhelming probability).
	dB, stB := buildAndDigest(seedB, buildScript())
	if stB == 0 {
		t.Fatal("no grants recorded for seed B")
	}
	if dB == d1 {
		// A collision here is astronomically unlikely (~2^{-64}) for distinct
		// grant sequences; treat it as a test failure.
		t.Errorf("different seeds produced the same digest 0x%x — collision or bug", dB)
	}

	// Different sequence (fewer grants) → different steps, almost certainly
	// different digest.
	shortScript := buildScript()[:6] // truncate: only first 6 events
	dShort, stShort := buildAndDigest(seedA, shortScript)
	if stShort >= st1 {
		t.Errorf("short script should have fewer steps (%d) than full script (%d)", stShort, st1)
	}
	_ = dShort // digest value itself is secondary; step count already differs
}

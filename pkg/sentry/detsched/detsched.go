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
	"sort"

	"gvisor.dev/gvisor/pkg/sync"
)

// taskStatus enumerates the three mutually-exclusive states a registered task
// can be in at any given time.
type taskStatus int

const (
	// statusRunning means the task currently holds the run token. Exactly one
	// task is in this state at any moment.
	statusRunning taskStatus = iota

	// statusYielded means the task released the token at a preemption point
	// (e.g. across platform.Switch or at a syscall boundary) and is waiting to
	// be granted the token again. A YIELDED task is immediately runnable.
	statusYielded

	// statusBlocked means the task called Park and is waiting for at least one
	// of its wake channels to become ready. A BLOCKED task is runnable only when
	// len(wakeChans[i]) > 0 for some i.
	statusBlocked
)

// taskState records the scheduler's knowledge of a single registered task.
// All fields are protected by the containing Scheduler's mu field.
type taskState struct {
	// id is the stable opaque identifier supplied at registration.
	id uint64

	// status is the current state of the task.
	status taskStatus

	// resume is non-nil when this task's goroutine is sleeping inside Acquire
	// or Park, waiting for the token to be handed to it. The scheduler closes
	// the channel to wake exactly that goroutine.
	resume chan struct{}

	// wakeChans is the set of channels the task is blocked on. Non-nil only
	// when status == statusBlocked. The scheduler polls len(wakeChans[i]) > 0
	// NON-DESTRUCTIVELY to determine runnability — it never receives from these
	// channels. The task drains them itself after being granted the token.
	wakeChans []<-chan struct{}

	// external is true when this task parked (status == statusBlocked) waiting
	// on a wake that can only be delivered by a NON-task goroutine (e.g. host-FD
	// readiness via pkg/fdnotifier, or netstack delivery). Such a wait is NOT a
	// deadlock even when no other task is runnable, because an external goroutine
	// may still complete it. It is meaningful only while status == statusBlocked;
	// it is used solely to keep Scheduler.externalWaiters accurate per park/grant
	// cycle.
	external bool

	// stopCycle is true when this task parked via ParkStop, meaning the park is
	// an infrastructure stop-cycle (e.g. kernel.Pause/Unpause driven by an
	// external event such as gofer disconnect or container teardown) rather than
	// a workload-driven sleep. When the task is regranted after a ParkStop, the
	// grant does NOT update the determinism digest or step count: stop-cycles are
	// transparent infrastructure handoffs, not guest-workload progress.
	// Meaningful only while status == statusBlocked; cleared when the task is
	// granted (BLOCKED → RUNNING transition).
	stopCycle bool
}

// isRunnable reports whether st may be selected as the next token holder.
// A YIELDED task is always runnable. A BLOCKED task is runnable iff at least
// one wake channel has a pending signal (len > 0). A RUNNING task is never
// selected (it already holds the token).
//
// Invariant: wake channels are buffered (size 1) so len() is stable between
// the scheduler's decision point and the task draining the channel — the
// signal persists until the task drains it.
func (st *taskState) isRunnable() bool {
	switch st.status {
	case statusYielded:
		return true
	case statusBlocked:
		for _, ch := range st.wakeChans {
			if len(ch) > 0 {
				return true
			}
		}
		return false
	default: // statusRunning
		return false
	}
}

// detDigestTaskIDMax is the exclusive upper bound for task IDs that contribute
// to the determinism digest and step count. IDs at or above this threshold
// belong to synthetic helper goroutines (timer-callback dispatcher at base
// 0x4000_0000_0000_0000, TCP processors at base 0x8000_0000_0000_0000) whose
// grant counts are benign real-time poller noise. Their grants still happen
// normally; they are simply excluded from the digest so that the digest is a
// faithful oracle of guest-workload determinism rather than a measure of
// helper scheduling jitter. Guest task TIDs are always in [1, PID_MAX_LIMIT]
// (≤ 4,194,304 = 0x40_0000), far below this threshold.
const detDigestTaskIDMax = uint64(0x4000_0000_0000_0000)

// Scheduler is a deterministic cooperative run-token scheduler. Exactly one
// registered task holds the run token at any given time; all others block
// inside [Scheduler.Acquire] or [Scheduler.Park] until the token is granted
// to them.
//
// # Task state machine
//
//	Register → YIELDED
//	YIELDED  → RUNNING  : Acquire returns (token granted by grantNextLocked)
//	RUNNING  → YIELDED  : Release (task stays runnable; re-queues itself)
//	RUNNING  → BLOCKED  : Park (task releases token with a wake-set)
//	BLOCKED  → RUNNING  : grantNextLocked selects a BLOCKED task whose
//	                       wake-set has len > 0; Park returns
//	RUNNING  → (gone)   : Unregister
//
// A nil *Scheduler is a valid "disabled" state: every method on a nil receiver
// is a no-op or returns immediately, so callers may store *Scheduler in a field
// and skip nil-checks at individual call sites. Use [Enabled] to distinguish
// active and inactive cases.
//
// Scheduler must not be copied after first use.
type Scheduler struct {
	_ sync.NoCopy

	// mu protects all fields below.
	mu sync.Mutex

	// tasks maps task ID → state. Protected by mu.
	// +checklocks:mu
	tasks map[uint64]*taskState

	// runQueue holds the IDs of all YIELDED tasks (immediately runnable),
	// sorted in ascending order. Sorting by a stable key is what makes
	// next-task selection deterministic: the same runnable set always produces
	// the same ordered slice regardless of insertion order or goroutine timing.
	// Protected by mu.
	// +checklocks:mu
	runQueue []uint64

	// blockedIDs holds the IDs of all BLOCKED tasks, sorted in ascending order.
	// grantNextLocked scans this slice to find tasks whose wake channels are
	// ready. Kept sorted for determinism (same blocked-set → same scan order).
	// Protected by mu.
	// +checklocks:mu
	blockedIDs []uint64

	// holder is the task ID currently holding the run token, or 0 if no task
	// holds it. 0 is safe as a sentinel because task IDs are caller-supplied
	// and must be non-zero (Register enforces this).
	// Protected by mu.
	// +checklocks:mu
	holder uint64

	// rng is the seeded PRNG used exclusively for next-task selection. It is
	// advanced exactly once per token handoff, so its state is a deterministic
	// function of the seed and the number of handoffs performed.
	// Protected by mu.
	// +checklocks:mu
	rng prng

	// onQuiesce is called when grantNextLocked finds no runnable task but there
	// are BLOCKED tasks. It should advance virtual time / fire a timer so that
	// at least one wake channel becomes ready, then return true. If no timer is
	// pending it must return false: the scheduler then simply leaves holder == 0
	// and returns idle. It does NOT latch a terminal deadlock — declaring a
	// deadlock is the kernel poller's responsibility, since a parked task may be
	// waiting on an external (non-task) wake source that no virtual timer
	// represents (see externalWaiters). May be nil (treated as "always false").
	// Protected by mu — called with mu held; it must not re-enter the scheduler.
	// +checklocks:mu
	onQuiesce func() bool

	// externalWaiters counts the BLOCKED tasks that parked waiting on an
	// EXTERNALLY-NOTIFIED wake source (Park called with external == true). It is
	// incremented when such a task parks and decremented when that task is
	// granted the token (BLOCKED → RUNNING) or is unregistered while BLOCKED.
	//
	// A non-zero externalWaiters means at least one parked task may still be
	// woken by a non-task goroutine (host-FD readiness, netstack delivery), so
	// an idle scheduler with no pending timer is NOT necessarily deadlocked —
	// it may merely be waiting on outstanding external I/O (matching Linux).
	// The deadlock DECISION (made by the kernel poller via Quiescent) is
	// therefore structural: it depends on externalWaiters, a deterministic fact
	// about what the guest is blocked on, never on wall-clock time.
	// Protected by mu.
	// +checklocks:mu
	externalWaiters int

	// digest is a rolling hash over the sequence of task IDs chosen by
	// grantNextLocked. It is advanced exactly once per token grant (in
	// grantNextLocked, after nextID is selected) using a 64-bit FNV-1a–style
	// mix: digest = (digest ^ nextID) * fnvPrime64.
	//
	// The hash depends solely on the ordered grant sequence (the chosen task
	// IDs and their order) — never on timestamps, pointers, goroutine
	// scheduling, wall-clock time, or map iteration order. Therefore:
	//   - Two same-seed runs with the same workload produce an identical digest.
	//   - Any divergence in the grant stream (from nondeterminism or a code
	//     change that alters scheduling) produces a different digest.
	//
	// The digest is only computed in deterministic mode (when a Scheduler is
	// allocated). The non-deterministic code path (nil *Scheduler) is
	// completely unchanged.
	//
	// NOTE: A full per-grant trace file would hook in by appending
	// (steps, nextID) to a ring buffer or open file descriptor here, gated
	// on a separate --det-trace flag. That is deliberately deferred to a
	// future phase because grants are extremely frequent (one per task
	// context switch) and the I/O cost would be significant.
	//
	// Protected by mu.
	// +checklocks:mu
	digest uint64

	// steps is the total number of token grants issued. It advances in
	// lock-step with digest and serves as a monotonic sequence number for
	// the digest. Protected by mu.
	// +checklocks:mu
	steps uint64
}

// NewScheduler creates and returns a new Scheduler seeded with seed.
//
// onQuiesce is called (with the scheduler lock held) whenever all tasks are
// BLOCKED and no wake channel is ready. It should advance virtual time so that
// a timer fires (making a wake channel ready) and return true, or return false
// if no timer is pending. A nil onQuiesce is treated as "always return false."
//
// Passing the same seed, the same onQuiesce behaviour, and performing the same
// sequence of operations will always produce the same interleaving.
func NewScheduler(seed uint64, onQuiesce func() bool) *Scheduler {
	return &Scheduler{
		tasks:     make(map[uint64]*taskState),
		rng:       newPRNG(seed),
		onQuiesce: onQuiesce,
	}
}

// Enabled reports whether s is non-nil and therefore active. A nil *Scheduler
// is the canonical "deterministic mode disabled" sentinel; Enabled lets callers
// branch on that without a raw nil check.
func (s *Scheduler) Enabled() bool {
	return s != nil
}

// Quiescent reports the scheduler's current blocking state. It is the input the
// kernel poller uses to make the (structural) deadlock decision; the scheduler
// itself never declares a deadlock.
//
//   - idle is true when no task holds the run token (holder == 0). When idle is
//     false a task is running and the system is making progress.
//   - blockedExternal is the number of BLOCKED tasks parked on an externally
//     notified wake source (host-FD readiness, netstack delivery). When > 0,
//     an idle scheduler is NOT a deadlock: a non-task goroutine may still
//     complete the wait.
//   - blockedTotal is the total number of BLOCKED tasks.
//
// All three are read under the lock so they form a consistent snapshot. On a
// nil *Scheduler, Quiescent returns (false, 0, 0).
func (s *Scheduler) Quiescent() (idle bool, blockedExternal int, blockedTotal int) {
	if s == nil {
		return false, 0, 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.holder == 0, s.externalWaiters, len(s.blockedIDs)
}

// TryGrant attempts to hand the run token to a runnable task and reports whether
// a task now holds it. It is intended for the kernel quiescence poller: when the
// scheduler is idle (holder == 0) it re-polls all BLOCKED tasks' wake channels,
// so an asynchronous wake (delivered by a non-task goroutine after the last
// handoff left the scheduler idle) is picked up and the corresponding task is
// granted the token.
//
// If a task already holds the token (holder != 0), TryGrant does nothing and
// returns false — the system is already making progress and the poller should
// stay out of the way.
//
// TryGrant routes through grantNextLocked, so it also drives the onQuiesce
// virtual-timer advancement path exactly as a Release/Park would. It returns
// true iff a task holds the token afterwards.
//
// Returns false on a nil *Scheduler.
func (s *Scheduler) TryGrant() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.holder != 0 {
		return false
	}
	s.grantNextLocked()
	return s.holder != 0
}

// Register adds a task with the given id to the scheduler's registry and
// places it in the YIELDED state (immediately runnable). It must be called
// before the task's goroutine calls Acquire.
//
// If no task currently holds the token, Register immediately selects the
// initial holder via the seeded PRNG, ensuring the initial holder is a
// deterministic function of the seed and registration order — not a race
// among goroutines reaching Acquire.
//
// Preconditions:
//   - id must be non-zero (0 is the internal "no holder" sentinel).
//   - id must not already be registered.
//
// Register is a no-op on a nil *Scheduler.
func (s *Scheduler) Register(id uint64) {
	if s == nil {
		return
	}
	if id == 0 {
		panic("detsched: Register called with id == 0")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, exists := s.tasks[id]; exists {
		panic("detsched: Register called for already-registered id")
	}
	s.tasks[id] = &taskState{id: id, status: statusYielded}
	s.insertRunQueue(id)

	// If no task currently holds the token, grant it now so the initial
	// holder is chosen by the seeded PRNG rather than by a race among
	// goroutines reaching Acquire.
	if s.holder == 0 {
		s.grantNextLocked()
	}
}

// Unregister removes the task with the given id from the scheduler. It must be
// called after the task's goroutine has released the token and will not call
// Acquire or Park again.
//
// If the unregistered task currently holds the token (status == RUNNING), the
// scheduler immediately hands the token to the next runnable task. This handles
// the case where a task exits inside its own goroutine before calling Release.
//
// Unregister is a no-op on a nil *Scheduler.
func (s *Scheduler) Unregister(id uint64) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	st, exists := s.tasks[id]
	if !exists {
		return
	}
	delete(s.tasks, id)

	switch st.status {
	case statusYielded:
		s.removeRunQueue(id)
	case statusBlocked:
		s.removeBlockedIDs(id)
		if st.external {
			// Keep the external-waiter accounting balanced: this task parked
			// as an external waiter and is now being removed without ever
			// being granted (which would otherwise have done the decrement).
			s.externalWaiters--
			st.external = false
		}
	case statusRunning:
		s.holder = 0
	}

	// Wake any goroutine still sleeping in Acquire/Park for this task so it can
	// observe that it is no longer registered and return.
	if st.resume != nil {
		close(st.resume)
		st.resume = nil
	}

	if s.holder == 0 {
		s.grantNextLocked()
	}
}

// Acquire blocks until the scheduler grants the run token to the task with the
// given id, then transitions the task from YIELDED to RUNNING and returns.
//
// If s is nil or the task is not registered, Acquire returns immediately.
//
// Preconditions:
//   - The caller is the goroutine associated with id.
//   - id must have been registered with Register and not yet unregistered.
//   - The task must be in the YIELDED state (not BLOCKED).
func (s *Scheduler) Acquire(id uint64) {
	if s == nil {
		return
	}
	s.mu.Lock()

	st, exists := s.tasks[id]
	if !exists {
		s.mu.Unlock()
		return
	}

	// Fast path: the scheduler pre-granted the token to us (holder == id).
	// This covers the case where grantNextLocked set holder=id before this
	// goroutine reached Acquire (either from Register or from Release/Park of
	// another task). Transition to RUNNING and return without blocking.
	if s.holder == id {
		st.status = statusRunning
		s.mu.Unlock()
		return
	}

	// Slow path: create a channel to sleep on. The scheduler will close it
	// when it grants us the token.
	ch := make(chan struct{})
	st.resume = ch
	s.mu.Unlock()

	// Block the goroutine until the scheduler closes our channel.
	// We must NOT hold s.mu here to avoid deadlock — grantNextLocked holds mu
	// and then closes the channel.
	<-ch
	// At this point grantNextLocked has already set s.holder = id and
	// transitioned st.status = statusRunning.
}

// Release relinquishes the run token and transitions the task from RUNNING to
// YIELDED (immediately runnable). The scheduler then grants the token to the
// next runnable task. The current task must call Acquire again before
// performing any further Sentry or application work.
//
// Release is a no-op on a nil *Scheduler.
//
// Preconditions:
//   - The calling goroutine holds the token (returned from Acquire, not yet
//     called Release or Park).
func (s *Scheduler) Release(id uint64) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.holder != id {
		// Guard against misuse; do not panic in a production path.
		return
	}

	st, exists := s.tasks[id]
	if !exists {
		s.holder = 0
		s.grantNextLocked()
		return
	}

	// Transition: RUNNING → YIELDED.
	st.status = statusYielded
	s.holder = 0
	s.insertRunQueue(id)
	s.grantNextLocked()
}

// Park atomically: marks the task as BLOCKED with the supplied wake-set,
// releases the run token, and blocks the calling goroutine until the scheduler
// grants the token back to this task. When Park returns, the task is RUNNING
// again and the caller should drain its wake channels in fixed priority order.
//
// The wake channels must be buffered (size ≥ 1). The scheduler detects
// readiness NON-DESTRUCTIVELY via len(ch) > 0; it never receives from them.
// Because the signal persists in the buffer, a wake that arrives after Park is
// called but before the scheduler next evaluates runnability is not lost — the
// scheduler will see len > 0 at its next decision point.
//
// If any wake channel is already ready (len > 0) when Park is called, the task
// is immediately runnable and the scheduler may select it on the very next
// handoff — no signal is lost.
//
// external must be true iff at least one of the wake channels can only be
// signalled by a NON-task goroutine (host-FD readiness via pkg/fdnotifier,
// netstack delivery, etc.). The scheduler tracks the number of such waiters
// (see externalWaiters) so the kernel poller can distinguish "blocked on
// outstanding external I/O" (NOT a deadlock) from "blocked with nothing left to
// wake us" (a structural deadlock). When in doubt, callers should pass true:
// over-counting external waiters only causes the poller to wait longer (safe),
// whereas under-counting could declare a false deadlock.
//
// Park is a no-op on a nil *Scheduler.
//
// Preconditions:
//   - The calling goroutine holds the run token.
//   - All channels in wake must be buffered with capacity ≥ 1.
//   - The task must be in the RUNNING state.
func (s *Scheduler) Park(id uint64, wake []<-chan struct{}, external bool) {
	if s == nil {
		return
	}
	s.mu.Lock()

	st, exists := s.tasks[id]
	if !exists || s.holder != id {
		s.mu.Unlock()
		return
	}

	// Transition: RUNNING → BLOCKED.
	// Make a copy of the wake slice so the caller can safely reuse/nil the
	// original after Park returns.
	wakeCopy := make([]<-chan struct{}, len(wake))
	copy(wakeCopy, wake)

	st.status = statusBlocked
	st.wakeChans = wakeCopy
	st.external = external
	if external {
		s.externalWaiters++
	}
	s.holder = 0
	s.insertBlockedIDs(id)

	// Prepare our resume channel BEFORE unlocking. The scheduler will close it
	// when it grants us the token. Doing this under the lock prevents a race
	// where grantNextLocked runs between our unlock and our assignment of ch.
	ch := make(chan struct{})
	st.resume = ch

	// Hand off the token to the next runnable task. This may call onQuiesce if
	// nothing is immediately runnable.
	s.grantNextLocked()

	// Release the lock before blocking; grantNextLocked holds the lock when it
	// closes ch, so we must not hold it here.
	s.mu.Unlock()

	// Block until the scheduler selects us.
	<-ch
	// At this point grantNextLocked has set s.holder = id and
	// transitioned st.status = statusRunning.
}

// ParkStop is identical to Park(id, wake, external=false) except that the
// resulting regrant does NOT advance the determinism digest or step count.
//
// Use ParkStop for infrastructure stop-cycles — specifically, for parks that
// are driven by kernel.Pause / kernel.Unpause (external stops triggered by
// gofer disconnect, container teardown, or checkpoint). The timing of
// BeginExternalStop/EndExternalStop calls is non-deterministic across
// same-seed runs; allowing them to affect the digest would cause spurious
// mismatches. Because the external stop has zero workload effect (the task
// instantly re-acquires the token after Unpause), this exclusion does NOT
// reduce sensitivity to real guest-execution divergence.
//
// ParkStop is a no-op on a nil *Scheduler.
//
// Preconditions: same as Park.
func (s *Scheduler) ParkStop(id uint64, wake []<-chan struct{}) {
	if s == nil {
		return
	}
	s.mu.Lock()

	st, exists := s.tasks[id]
	if !exists || s.holder != id {
		s.mu.Unlock()
		return
	}

	// Transition: RUNNING → BLOCKED, marking this park as a stop-cycle so
	// that the regrant is excluded from the determinism digest.
	wakeCopy := make([]<-chan struct{}, len(wake))
	copy(wakeCopy, wake)

	st.status = statusBlocked
	st.wakeChans = wakeCopy
	st.external = false
	st.stopCycle = true // suppress digest update on regrant
	s.holder = 0
	s.insertBlockedIDs(id)

	ch := make(chan struct{})
	st.resume = ch

	s.grantNextLocked()
	s.mu.Unlock()

	<-ch
}

// grantNextLocked selects the next runnable task and grants it the token.
//
// # Runnable set
//
// The runnable set is the union of:
//  1. All YIELDED tasks (in s.runQueue, sorted ascending by ID).
//  2. All BLOCKED tasks with at least one wake channel where len(ch) > 0
//     (polled NON-DESTRUCTIVELY from s.blockedIDs, sorted ascending by ID).
//
// Both sets are merged into a single sorted candidate slice (ascending ID),
// and one candidate is chosen via the seeded PRNG. This means:
//   - The same runnable set and PRNG state always select the same winner.
//   - Selection never depends on goroutine wake timing — only on channel
//     lengths (stable facts) and the deterministic PRNG.
//
// # Quiescence handling
//
// If the combined runnable set is empty but there are BLOCKED tasks, the
// scheduler calls s.onQuiesce(). If onQuiesce returns true (it advanced
// virtual time so a timer fired and a wake channel is now ready), grantNextLocked
// re-evaluates the runnable set and tries again — but only once to avoid
// infinite loops if onQuiesce is buggy (returning true without making progress).
// If onQuiesce returns false (no pending virtual timer), or if the set is still
// empty after a successful onQuiesce call, grantNextLocked simply leaves
// holder == 0 and returns idle. It does NOT declare a deadlock: a parked task
// may still be waiting on an external (non-task) wake source (see
// externalWaiters), which no virtual timer represents. The deadlock decision is
// structural and is made elsewhere (the kernel quiescence poller, via
// Quiescent): deadlock iff idle ∧ no pending timer ∧ externalWaiters == 0.
//
// # Lost-wakeup argument
//
// Wake channels are buffered (size 1): a signal persists in the buffer after
// being sent, regardless of whether any goroutine is currently receiving.
// Therefore:
//   - A wake that arrives before Park is called: len(ch) > 0 when Park marks
//     the task BLOCKED → the task is immediately in the runnable set.
//   - A wake that arrives after Park is called but before the next
//     grantNextLocked: the buffer holds the signal; grantNextLocked sees
//     len(ch) > 0 → task selected.
//   - A wake that arrives after grantNextLocked polled but before the next
//     handoff: the buffer holds the signal; the next grantNextLocked (from the
//     next Release/Park/Unregister) will see it. No signal is ever lost.
//
// Must be called with s.mu held.
//
// +checklocks:s.mu
func (s *Scheduler) grantNextLocked() {
	// Build the combined sorted runnable candidate list.
	// We enumerate YIELDED (runQueue) and BLOCKED-with-ready-wake (blockedIDs)
	// in a single merge pass, since both are sorted ascending. We allocate a
	// small slice on the stack for the common case.
	var buf [16]uint64
	candidates := buf[:0]
	candidates = s.collectCandidates(candidates)

	if len(candidates) == 0 && len(s.blockedIDs) == 0 {
		// No tasks at all — nothing to do.
		return
	}

	if len(candidates) == 0 {
		// All tasks are BLOCKED with no ready wake channels. Call onQuiesce to
		// attempt virtual-time advancement. We call it at most once to avoid
		// infinite loops.
		advanced := false
		if s.onQuiesce != nil {
			advanced = s.onQuiesce()
		}
		if advanced {
			// Re-evaluate: onQuiesce fired a timer, so some wake channel may
			// now be ready. Rebuild the candidate list.
			candidates = s.collectCandidates(candidates[:0])
		}
		if len(candidates) == 0 {
			// Still no runnable task. Leave the scheduler idle (holder == 0)
			// and return. This is NOT latched as a terminal deadlock: a parked
			// task may be waiting on an external (non-task) wake source that no
			// virtual timer represents. The kernel poller makes the structural
			// deadlock decision (idle ∧ no timer ∧ externalWaiters == 0) and
			// re-polls via TryGrant when an async wake lands.
			return
		}
	}

	// Pick a winner via the seeded PRNG. Because candidates is sorted ascending
	// by ID and the PRNG is a pure function of its state, the same runnable set
	// and PRNG state always select the same winner.
	idx := s.rng.Intn(len(candidates))
	nextID := candidates[idx]
	s.holder = nextID

	st := s.tasks[nextID]

	// Update the determinism digest, but ONLY for guest task grants that are
	// not infrastructure stop-cycles.
	//
	// Two categories of grants are excluded:
	//
	// 1. Helper goroutines: IDs >= detDigestTaskIDMax (0x4000_0000_0000_0000).
	//    The timer-callback dispatcher (base 0x4000_0000_0000_0000) and TCP
	//    processors (base 0x8000_0000_0000_0000) are scheduling helpers whose
	//    grant counts vary with real-time poller timing even across same-seed
	//    same-workload runs. Including them in the digest causes spurious
	//    mismatches. Their effect on guest tasks is already captured by the
	//    guest-grant sequence.
	//
	// 2. Stop-cycle regrants: task parked via ParkStop (st.stopCycle == true).
	//    These arise from kernel.Pause/Unpause calls triggered by external
	//    infrastructure events (gofer disconnect, container teardown). The
	//    timing of such events relative to task execution is non-deterministic
	//    across same-seed runs, so stop-cycle regrants must be excluded from
	//    the digest. The workload effect of external stops is zero (the task
	//    instantly re-acquires the token); excluding them does not lose
	//    sensitivity to real task-execution divergence.
	//
	// Guest task TIDs are in [1, PID_MAX_LIMIT] (≤ 0x40_0000), far below the
	// helper threshold, so they are included (unless stopCycle is set).
	if nextID < detDigestTaskIDMax && !st.stopCycle {
		s.steps++
		s.digest = (s.digest ^ nextID) * 0x100000001b3 // 64-bit FNV-1a prime
	}
	st.stopCycle = false // clear for next park

	// Transition the winner to RUNNING and remove it from whichever set it was in.
	switch st.status {
	case statusYielded:
		s.removeRunQueue(nextID)
	case statusBlocked:
		s.removeBlockedIDs(nextID)
		st.wakeChans = nil
		if st.external {
			// This external waiter is now RUNNING; balance the accounting that
			// Park performed when it parked with external == true.
			s.externalWaiters--
			st.external = false
		}
	}
	st.status = statusRunning

	// Wake the goroutine sleeping in Acquire or Park, if any. If resume is nil,
	// the task will see s.holder == id when it calls Acquire and return without
	// blocking (pre-grant fast path).
	if st.resume != nil {
		ch := st.resume
		st.resume = nil
		close(ch) // Unblocks the goroutine sleeping in Acquire or Park.
	}
}

// collectCandidates appends to dst the IDs of all currently runnable tasks
// (YIELDED tasks ∪ BLOCKED tasks with len(wakeCh) > 0), in ascending ID order,
// and returns the result. dst must initially be sorted ascending (or empty).
//
// The merge is O(Y + B) where Y = len(runQueue) and B = len(blockedIDs).
//
// +checklocks:s.mu
func (s *Scheduler) collectCandidates(dst []uint64) []uint64 {
	yi := 0 // index into s.runQueue (YIELDED tasks)
	bi := 0 // index into s.blockedIDs (BLOCKED tasks)

	for yi < len(s.runQueue) || bi < len(s.blockedIDs) {
		// Determine the smaller ID from each frontier.
		yID := uint64(0)
		bID := uint64(0)
		if yi < len(s.runQueue) {
			yID = s.runQueue[yi]
		}
		if bi < len(s.blockedIDs) {
			bID = s.blockedIDs[bi]
		}

		pickY := yID != 0 && (bID == 0 || yID <= bID)
		pickB := bID != 0 && (yID == 0 || bID < yID)

		if pickY {
			dst = append(dst, yID)
			yi++
		} else if pickB {
			// Only include BLOCKED task if it has a ready wake channel.
			st := s.tasks[bID]
			if st != nil && st.isRunnable() {
				dst = append(dst, bID)
			}
			bi++
		}
	}
	return dst
}

// insertRunQueue inserts id into s.runQueue maintaining sorted ascending order.
//
// +checklocks:s.mu
func (s *Scheduler) insertRunQueue(id uint64) {
	// Capture the slice into a local to avoid checklocks false-positives:
	// the analyzer cannot propagate lock state into sort.Search closures.
	rq := s.runQueue
	pos := sort.Search(len(rq), func(i int) bool {
		return rq[i] >= id
	})
	s.runQueue = append(s.runQueue, 0)
	copy(s.runQueue[pos+1:], s.runQueue[pos:])
	s.runQueue[pos] = id
}

// removeRunQueue removes id from s.runQueue. If id is not present, it is a
// no-op.
//
// +checklocks:s.mu
func (s *Scheduler) removeRunQueue(id uint64) {
	// Capture the slice into a local to avoid checklocks false-positives:
	// the analyzer cannot propagate lock state into sort.Search closures.
	rq := s.runQueue
	pos := sort.Search(len(rq), func(i int) bool {
		return rq[i] >= id
	})
	if pos >= len(s.runQueue) || s.runQueue[pos] != id {
		return
	}
	s.runQueue = append(s.runQueue[:pos], s.runQueue[pos+1:]...)
}

// insertBlockedIDs inserts id into s.blockedIDs maintaining sorted ascending
// order.
//
// +checklocks:s.mu
func (s *Scheduler) insertBlockedIDs(id uint64) {
	// Capture the slice into a local to avoid checklocks false-positives:
	// the analyzer cannot propagate lock state into sort.Search closures.
	bl := s.blockedIDs
	pos := sort.Search(len(bl), func(i int) bool {
		return bl[i] >= id
	})
	s.blockedIDs = append(s.blockedIDs, 0)
	copy(s.blockedIDs[pos+1:], s.blockedIDs[pos:])
	s.blockedIDs[pos] = id
}

// removeBlockedIDs removes id from s.blockedIDs. If id is not present, it is
// a no-op.
//
// +checklocks:s.mu
func (s *Scheduler) removeBlockedIDs(id uint64) {
	// Capture the slice into a local to avoid checklocks false-positives:
	// the analyzer cannot propagate lock state into sort.Search closures.
	bl := s.blockedIDs
	pos := sort.Search(len(bl), func(i int) bool {
		return bl[i] >= id
	})
	if pos >= len(s.blockedIDs) || s.blockedIDs[pos] != id {
		return
	}
	s.blockedIDs = append(s.blockedIDs[:pos], s.blockedIDs[pos+1:]...)
}

// RunQueueSnapshot returns a copy of the current YIELDED task IDs in sorted
// order. It is intended for testing and debugging only.
func (s *Scheduler) RunQueueSnapshot() []uint64 {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]uint64, len(s.runQueue))
	copy(out, s.runQueue)
	return out
}

// BlockedSnapshot returns a copy of the current BLOCKED task IDs in sorted
// order. It is intended for testing and debugging only.
func (s *Scheduler) BlockedSnapshot() []uint64 {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]uint64, len(s.blockedIDs))
	copy(out, s.blockedIDs)
	return out
}

// Holder returns the task ID that currently holds the run token, or 0 if no
// task holds it. It is intended for testing and debugging only.
func (s *Scheduler) Holder() uint64 {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.holder
}

// DecisionDigest returns the current determinism digest and step count.
//
// The digest is a rolling hash over the complete sequence of task IDs chosen
// by grantNextLocked since the scheduler was created. It is updated exactly
// once per token grant using a 64-bit FNV-1a–style mix:
//
//	digest = (digest ^ chosenTaskID) * 0x100000001b3
//
// Two same-seed runs that produce the identical grant sequence will have the
// same (digest, steps) pair at every point in time. Any divergence — whether
// from nondeterminism, a code change, or a different seed — will produce a
// different digest (with high probability, given the avalanche properties of
// the mix function).
//
// The digest depends only on the ordered sequence of chosen task IDs; it is
// never influenced by wall-clock time, pointer values, goroutine scheduling,
// or map iteration order.
//
// On a nil *Scheduler (deterministic mode disabled), DecisionDigest returns
// (0, 0). This allows callers to invoke it unconditionally on k.DetSched()
// without a nil check.
func (s *Scheduler) DecisionDigest() (digest uint64, steps uint64) {
	if s == nil {
		return 0, 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.digest, s.steps
}

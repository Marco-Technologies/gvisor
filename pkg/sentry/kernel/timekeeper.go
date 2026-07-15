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
	"fmt"
	"time"

	"gvisor.dev/gvisor/pkg/atomicbitops"
	"gvisor.dev/gvisor/pkg/log"
	"gvisor.dev/gvisor/pkg/sentry/ktime"
	sentrytime "gvisor.dev/gvisor/pkg/sentry/time"
	"gvisor.dev/gvisor/pkg/sync"
	"gvisor.dev/gvisor/pkg/tcpip"
)

// Timekeeper manages all of the kernel clocks.
//
// +stateify savable
type Timekeeper struct {
	// clocks are the clock sources.
	//
	// These are not saved directly, as the new machine's clock may behave
	// differently.
	//
	// It is set only once, by SetClocks.
	clocks sentrytime.Clocks `state:"nosave"`

	// det is the deterministic virtual timeline used in DetVisor mode.
	// When non-nil, GetTime returns virtual nanoseconds from det instead of
	// sampling the host clock, and NewTimer/AfterFunc route to the matching
	// SyntheticClock on det so that all timers are driven by explicit
	// AdvanceTo calls rather than real wall time.
	//
	// det is nil in normal (non-deterministic) mode; all existing host-clock
	// paths are byte-for-byte unchanged when det == nil.
	//
	// Save/restore note: det is tagged nosave because VirtualTimeline
	// contains SyntheticClock fields (including a sync.Mutex) that are
	// themselves nosave, and because the deterministic simulation driver
	// reconstructs the timeline from scratch on restore — the same way
	// SetClocks reconstructs monotonicOffset. A restored Sentry in det mode
	// must call SetDeterministicTimeline again after load (analogous to the
	// existing SetClocks-after-load requirement).
	det *ktime.VirtualTimeline `state:"nosave"`

	// detCBMu protects detCBQueue. It is a plain sync.Mutex (not the
	// generated locking-checker variant) because it is taken from
	// NotifyTimer, which runs under the scheduler lock — adding a
	// locking-checker annotation here would require threading the checker
	// through the ktime package.
	detCBMu sync.Mutex `state:"nosave"`

	// detCBQueue is the pending timer-callback queue drained by the det
	// timer-callback dispatcher goroutine. Non-nil only in deterministic
	// mode. Protected by detCBMu.
	detCBQueue []func() `state:"nosave"`

	// detCBWake is the buffered (size 1) wake channel for the det
	// timer-callback dispatcher. A non-blocking send signals the dispatcher
	// that at least one callback is queued. Non-nil only in deterministic
	// mode; set by SetDetCallbackDispatcher before any timer fires.
	detCBWake chan struct{} `state:"nosave"`

	// realtimeClock is a ktime.Clock based on timekeeper's Realtime.
	realtimeClock *timekeeperClock

	// monotonicClock is a ktime.Clock based on timekeeper's Monotonic.
	monotonicClock *timekeeperClock

	// bootTime is the realtime when the system "booted". i.e., when
	// SetClocks was called in the initial (not restored) run.
	bootTime ktime.Time

	// monotonicOffset is the offset to apply to the monotonic clock output
	// from clocks.
	//
	// It is set only once, by SetClocks.
	monotonicOffset int64 `state:"nosave"`

	// monotonicLowerBound is the lowerBound for monotonic time.
	monotonicLowerBound atomicbitops.Int64 `state:"nosave"`

	// restored, if non-nil, indicates that this Timekeeper was restored
	// from a state file. The clocks are not set until restored is closed.
	restored chan struct{} `state:"nosave"`

	// saveMonotonic is the (offset) value of the monotonic clock at the
	// time of save.
	//
	// It is only valid if restored is non-nil.
	//
	// It is only used in SetClocks after restore to compute the new
	// monotonicOffset.
	saveMonotonic int64

	// saveRealtime is the value of the realtime clock at the time of save.
	//
	// It is only valid if restored is non-nil.
	//
	// It is only used in SetClocks after restore to compute the new
	// monotonicOffset.
	saveRealtime int64

	// mu protects destruction with stop and wg.
	mu sync.Mutex `state:"nosave"`

	// stop is used to tell the update goroutine to exit.
	stop chan struct{} `state:"nosave"`

	// wg is used to indicate that the update goroutine has exited.
	wg sync.WaitGroup `state:"nosave"`
}

// NewTimekeeper returns a Timekeeper that is automatically kept up-to-date.
// NewTimekeeper does not take ownership of paramPage.
//
// SetClocks must be called on the returned Timekeeper before it is usable.
func NewTimekeeper() *Timekeeper {
	t := Timekeeper{}
	t.realtimeClock = &timekeeperClock{tk: &t, c: sentrytime.Realtime}
	t.monotonicClock = &timekeeperClock{tk: &t, c: sentrytime.Monotonic}
	return &t
}

// SetClocks the backing clock source.
//
// SetClocks must be called before the Timekeeper is used, and it may not be
// called more than once, as changing the clock source without extra correction
// could cause time discontinuities.
//
// It must also be called after Load.
func (t *Timekeeper) SetClocks(c sentrytime.Clocks, params *VDSOParamPage) {
	// Update the params, marking them "not ready", as we may need to
	// restart calibration on this new machine.
	if t.restored != nil {
		if err := params.Write(func() vdsoParams {
			return vdsoParams{}
		}); err != nil {
			panic("unable to reset VDSO params: " + err.Error())
		}
	}

	if t.clocks != nil {
		panic("SetClocks called on previously-initialized Timekeeper")
	}

	t.clocks = c

	// Compute the offset of the monotonic clock from the base Clocks.
	//
	// In a fresh (not restored) sentry, monotonic time starts at zero.
	//
	// In a restored sentry, monotonic time jumps forward by approximately
	// the same amount as real time. There are no guarantees here, we are
	// just making a best-effort attempt to make it appear that the app
	// was simply not scheduled for a long period, rather than that the
	// real time clock was changed.
	//
	// If real time went backwards, it remains the same.
	wantMonotonic := int64(0)

	nowMonotonic, err := t.clocks.GetTime(sentrytime.Monotonic)
	if err != nil {
		panic("Unable to get current monotonic time: " + err.Error())
	}

	nowRealtime, err := t.clocks.GetTime(sentrytime.Realtime)
	if err != nil {
		panic("Unable to get current realtime: " + err.Error())
	}

	if t.restored != nil {
		wantMonotonic = t.saveMonotonic
		elapsed := nowRealtime - t.saveRealtime
		if elapsed > 0 {
			wantMonotonic += elapsed
		}
	}

	t.monotonicOffset = wantMonotonic - nowMonotonic

	if t.restored == nil {
		// Hold on to the initial "boot" time.
		t.bootTime = ktime.FromNanoseconds(nowRealtime)
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	t.startUpdater(params)

	if t.restored != nil {
		close(t.restored)
	}
}

// SetDeterministicTimeline installs a VirtualTimeline as the time source for
// this Timekeeper, enabling DetVisor deterministic-simulation mode.
//
// When vt is non-nil:
//   - GetTime returns virtual nanoseconds directly from vt.Monotonic() /
//     vt.Realtime(), bypassing host clock sampling and the monotonicOffset /
//     monotonicLowerBound logic entirely.
//   - timekeeperClock.NewTimer routes to the matching SyntheticClock so that
//     all task timers are driven by explicit AdvanceTo calls (Phase 2c/3).
//   - AfterFunc (used by netstack) routes to vt.Monotonic().
//   - The periodic host-sampling VDSO updater goroutine is NOT started; the
//     VDSO param page is written once with both clocks marked not-ready
//     (monotonicReady=0, realtimeReady=0), causing the guest libc VDSO fast
//     path to fall back to the clock_gettime syscall, which is intercepted by
//     the Sentry and routed to GetTime → virtual time.
//
// SetDeterministicTimeline must be called after SetClocks, since SetClocks
// calls startUpdater and initialises internal state. The caller must pass the
// same *VDSOParamPage that was passed to SetClocks so that the not-ready write
// overwrites the host-sampled params written by startUpdater.
//
// Passing vt == nil is a no-op (no-op on repeated calls is intentional for
// save/restore symmetry; the caller simply does not call this method on a
// non-deterministic restore).
func (t *Timekeeper) SetDeterministicTimeline(vt *ktime.VirtualTimeline, params *VDSOParamPage) {
	if vt == nil {
		return
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	// Stop the host-sampling updater goroutine started by SetClocks. The
	// deterministic clock never needs host-time samples.
	t.stopUpdater()

	t.det = vt

	// Reset bootTime into the virtual realtime domain. SetClocks captured
	// bootTime from the host realtime clock (before det was installed), but
	// realtime now comes from the virtual timeline. /proc/uptime, /proc/stat
	// btime, and task start times are all computed as realtime.Sub(bootTime),
	// so a host-domain bootTime against a virtual-domain realtime yields a
	// nonsensical (negative, non-deterministic) result. Anchoring bootTime to
	// the virtual realtime epoch makes uptime start at 0 and advance only with
	// virtual time.
	t.bootTime = vt.Realtime().Now()

	// Write the VDSO param page with both clocks marked not-ready (all fields
	// zero). This matches the initial "not ready" state set in SetClocks when
	// restoring (params.Write(func() vdsoParams { return vdsoParams{} })).
	//
	// With monotonicReady=0 and realtimeReady=0, the guest VDSO implementation
	// (vdso/vdso_time.cc) treats both clocks as unavailable and falls back to
	// the clock_gettime syscall. The syscall is intercepted by the Sentry and
	// routed through GetTime, which (with det != nil) returns virtual
	// nanoseconds from the VirtualTimeline — giving fully deterministic time
	// to guest applications without any RDTSC-based interpolation.
	//
	// RDTSC-direct reads (raw rdtsc instruction, not via VDSO) still reflect
	// host TSC and are a documented v1 limitation; full fidelity requires KVM
	// TSC trapping (v2+).
	if err := params.Write(func() vdsoParams {
		return vdsoParams{} // monotonicReady=0, realtimeReady=0
	}); err != nil {
		log.Warningf("Timekeeper.SetDeterministicTimeline: unable to mark VDSO params not-ready: %v", err)
	}
}

// SetDetCallbackDispatcher installs the channel pair used by the det
// timer-callback dispatcher goroutine (see Kernel.runDetTimerCallbackDispatcher).
// It must be called before any detTcpipTimer fires, i.e. from
// Kernel.SetDeterministic after the VirtualTimeline is installed.
//
// wake must be a buffered channel of size 1. cbMu is not exposed externally;
// the dispatcher reads the queue under the same lock and swaps it to avoid
// holding the lock across callbacks.
func (t *Timekeeper) SetDetCallbackDispatcher(wake chan struct{}) {
	t.detCBWake = wake
}

// startUpdater starts an update goroutine that keeps the clocks updated.
//
// mu must be held.
func (t *Timekeeper) startUpdater(params *VDSOParamPage) {
	if t.det != nil {
		// DetVisor deterministic mode: never run the host-sampling updater.
		// SetDeterministicTimeline stopped it and marked the VDSO params
		// not-ready; leaving them not-ready forces the guest VDSO to fall back
		// to the clock_gettime syscall, which GetTime services from the virtual
		// timeline. resumeTimeLocked (Kernel.Start / unpause) calls ResumeUpdates
		// → startUpdater on the normal run path, so without this guard the host
		// updater would restart and overwrite the params with live host time.
		return
	}
	if t.stop != nil {
		// Timekeeper already started
		return
	}
	t.stop = make(chan struct{})

	// Keep the clocks up to date.
	//
	// Note that the Go runtime uses host CLOCK_MONOTONIC to service the
	// timer, so it may run at a *slightly* different rate from the
	// application CLOCK_MONOTONIC. That is fine, as we only need to update
	// at approximately this rate.
	timer := time.NewTicker(sentrytime.ApproxUpdateInterval)
	t.wg.Add(1)
	go func() { // S/R-SAFE: stopped during save.
		defer t.wg.Done()
		for {
			// Start with an update immediately, so the clocks are
			// ready ASAP.

			// Call Update within a Write block to prevent the VDSO
			// from using the old params between Update and
			// Write.
			if err := params.Write(func() vdsoParams {
				monotonicParams, monotonicOk, realtimeParams, realtimeOk := t.clocks.Update()

				var p vdsoParams
				if monotonicOk {
					p.monotonicReady = 1
					p.monotonicBaseCycles = int64(monotonicParams.BaseCycles)
					p.monotonicBaseRef = int64(monotonicParams.BaseRef) + t.monotonicOffset
					p.monotonicFrequency = monotonicParams.Frequency
				}
				if realtimeOk {
					p.realtimeReady = 1
					p.realtimeBaseCycles = int64(realtimeParams.BaseCycles)
					p.realtimeBaseRef = int64(realtimeParams.BaseRef)
					p.realtimeFrequency = realtimeParams.Frequency
				}
				return p
			}); err != nil {
				log.Warningf("Unable to update VDSO parameter page: %v", err)
			}

			select {
			case <-timer.C:
			case <-t.stop:
				return
			}
		}
	}()
}

// stopUpdater stops the update goroutine, blocking until it exits.
//
// mu must be held.
func (t *Timekeeper) stopUpdater() {
	if t.stop == nil {
		// Updater not running.
		return
	}

	close(t.stop)
	t.wg.Wait()
	t.stop = nil
}

// Destroy destroys the Timekeeper, freeing all associated resources.
func (t *Timekeeper) Destroy() {
	t.mu.Lock()
	defer t.mu.Unlock()

	t.stopUpdater()
}

// PauseUpdates stops clock parameter updates. This should only be used when
// Tasks are not running and thus cannot access the clock.
func (t *Timekeeper) PauseUpdates() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.stopUpdater()
}

// ResumeUpdates restarts clock parameter updates stopped by PauseUpdates.
func (t *Timekeeper) ResumeUpdates(params *VDSOParamPage) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.startUpdater(params)
}

// GetTime returns the current time in nanoseconds.
func (t *Timekeeper) GetTime(c sentrytime.ClockID) (int64, error) {
	// Deterministic mode: bypass host clock sampling entirely.
	// det is set once by SetDeterministicTimeline and never cleared, so a
	// non-nil load here is safe without any lock. The monotonicOffset /
	// monotonicLowerBound logic is intentionally skipped — virtual time is
	// always exact and never needs bounding or offset adjustment.
	if t.det != nil {
		switch c {
		case sentrytime.Monotonic:
			return t.det.Monotonic().Now().Nanoseconds(), nil
		case sentrytime.Realtime:
			return t.det.Realtime().Now().Nanoseconds(), nil
		default:
			return 0, fmt.Errorf("Timekeeper.GetTime: unsupported clock ID %v", c)
		}
	}

	// Normal (non-deterministic) host-clock path — byte-for-byte unchanged.
	if t.clocks == nil {
		if t.restored == nil {
			panic("Timekeeper used before initialized with SetClocks")
		}
		<-t.restored
	}
	now, err := t.clocks.GetTime(c)
	if err == nil && c == sentrytime.Monotonic {
		now += t.monotonicOffset
		for {
			// It's possible that the clock is shaky. This may be due to
			// platform issues, e.g. the KVM platform relies on the guest
			// TSC and host TSC, which may not be perfectly in sync. To
			// work around this issue, ensure that the monotonic time is
			// always bounded by the last time read.
			oldLowerBound := t.monotonicLowerBound.Load()
			if now < oldLowerBound {
				now = oldLowerBound
				break
			}
			if t.monotonicLowerBound.CompareAndSwap(oldLowerBound, now) {
				break
			}
		}
	}
	return now, err
}

// BootTime returns the system boot real time.
func (t *Timekeeper) BootTime() ktime.Time {
	return t.bootTime
}

// timekeeperClock is a ktime.SampledClock that reads time from a
// kernel.Timekeeper-managed clock.
//
// +stateify savable
type timekeeperClock struct {
	tk *Timekeeper
	c  sentrytime.ClockID

	// Implements ktime.SampledClock.WallTimeUntil.
	ktime.WallRateClock `state:"nosave"`

	// Implements waiter.Waitable. (We have no ability to detect
	// discontinuities from external changes to CLOCK_REALTIME).
	ktime.NoClockEvents `state:"nosave"`
}

// Now implements ktime.Clock.Now.
func (tc *timekeeperClock) Now() ktime.Time {
	now, err := tc.tk.GetTime(tc.c)
	if err != nil {
		panic(fmt.Sprintf("timekeeperClock(ClockID=%v)).Now: %v", tc.c, err))
	}
	return ktime.FromNanoseconds(now)
}

// NewTimer implements ktime.Clock.NewTimer.
func (tc *timekeeperClock) NewTimer(l ktime.Listener) ktime.Timer {
	// In deterministic mode, delegate to the appropriate SyntheticClock so
	// that timers fire on explicit AdvanceTo calls rather than on real wall
	// time. This is the critical wiring that makes task blocking timers
	// (blockingTimer, POSIX interval timers, etc.) virtual.
	if tc.tk.det != nil {
		switch tc.c {
		case sentrytime.Monotonic:
			return tc.tk.det.Monotonic().NewTimer(l)
		case sentrytime.Realtime:
			return tc.tk.det.Realtime().NewTimer(l)
		}
	}
	return ktime.NewSampledTimer(tc, l)
}

var _ tcpip.Clock = (*Timekeeper)(nil)

// Now implements tcpip.Clock.
func (t *Timekeeper) Now() time.Time {
	nsec, err := t.GetTime(sentrytime.Realtime)
	if err != nil {
		panic("timekeeper.GetTime(sentrytime.Realtime): " + err.Error())
	}
	return time.Unix(0, nsec)
}

// NowMonotonic implements tcpip.Clock.
func (t *Timekeeper) NowMonotonic() tcpip.MonotonicTime {
	nsec, err := t.GetTime(sentrytime.Monotonic)
	if err != nil {
		panic("timekeeper.GetTime(sentrytime.Monotonic): " + err.Error())
	}
	var mt tcpip.MonotonicTime
	return mt.Add(time.Duration(nsec) * time.Nanosecond)
}

// AfterFunc implements tcpip.Clock.
func (t *Timekeeper) AfterFunc(d time.Duration, f func()) tcpip.Timer {
	// In deterministic mode, source the timer from det.Monotonic() so that
	// netstack timers (TCP retransmit, keepalive, etc.) are driven by virtual
	// time rather than real wall time. The monotonicClock.Now() call in
	// detTcpipTimer.Reset is correct here: since det != nil, monotonicClock.Now()
	// calls GetTime(Monotonic) → det.Monotonic().Now(), giving virtual time.
	if t.det != nil {
		timer := &detTcpipTimer{
			detClock: t.det.Monotonic(),
			monoNow:  t.monotonicClock,
			fn:       f,
			// tkRef provides access to the Timekeeper's callback queue/wake so
			// that NotifyTimer can enqueue deterministically instead of spawning
			// an uncontrolled goroutine.
			tkRef: t,
		}
		timer.Reset(d)
		return timer
	}
	timer := &timekeeperTcpipTimer{
		clock: t.monotonicClock,
		fn:    f,
	}
	timer.Reset(d)
	return timer
}

// timekeeperTcpipTimer implements tcpip.Timer by wrapping a ktime.SampledTimer.
// tcpip.Timer does not define a Destroy method, so each timer expiration and
// each call to Timer.Stop() must release all resources by calling
// ktime.SampledTimer.Destroy().
type timekeeperTcpipTimer struct {
	// immutable
	clock *timekeeperClock
	fn    func()

	// mu protects t.
	mu timekeeperTcpipTimerMutex

	// t stores the latest running Timer. This is replaced whenever Reset is
	// called since Timer cannot be restarted once it has been Destroyed by Stop.
	//
	// This field is nil iff Stop has been called.
	t *ktime.SampledTimer

	// resets is the number of times Reset has been called. resets is written
	// with both mu and ktime.SampledTimer locks held, so it may be read with
	// either or both locks held.
	resets int
}

// Stop implements tcpip.Timer.Stop.
func (r *timekeeperTcpipTimer) Stop() bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.t == nil {
		return false
	}
	_, lastSetting := r.t.Set(ktime.Setting{}, nil)
	r.t.Destroy()
	r.t = nil
	return lastSetting.Enabled
}

// stopExpired is equivalent to Stop, but is called when the timer expires.
func (r *timekeeperTcpipTimer) stopExpired(reset int) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.t == nil || r.resets != reset {
		return
	}
	r.t.Destroy()
	r.t = nil
}

// Reset implements tcpip.Timer.Reset.
func (r *timekeeperTcpipTimer) Reset(d time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.t == nil {
		r.t = ktime.NewSampledTimer(r.clock, r)
	}
	r.t.Set(ktime.Setting{
		Enabled: true,
		Next:    r.clock.Now().Add(d),
	}, r.incResets)
}

func (r *timekeeperTcpipTimer) incResets() {
	r.resets++
}

// NotifyTimer implements ktime.Listener.NotifyTimer.
func (r *timekeeperTcpipTimer) NotifyTimer(exp uint64) {
	// Implementations of ktime.Listener.NotifyTimer() can't call Timer methods
	// due to lock ordering, so we must call r.t.Destroy() from another
	// goroutine. We also must call r.stopExpired() rather than r.Stop(), since
	// the latter might cancel an unrelated call to r.Reset() that happens
	// between now and when this goroutine runs.
	thisReset := r.resets
	go func() {
		r.stopExpired(thisReset)
		r.fn()
	}()
}

var _ tcpip.Timer = (*detTcpipTimer)(nil)

// detTcpipTimer implements tcpip.Timer for deterministic mode by wrapping a
// ktime.Timer sourced from a SyntheticClock (det.Monotonic()). It mirrors the
// contract of timekeeperTcpipTimer but uses the ktime.Timer interface (which
// both SampledTimer and SyntheticTimer satisfy) so it works with SyntheticTimer
// returned by SyntheticClock.NewTimer.
//
// Like timekeeperTcpipTimer, Stop/Reset after expiry is handled via a goroutine
// (Listener.NotifyTimer cannot call Timer methods due to lock ordering).
//
// In deterministic mode, NotifyTimer does NOT spawn an uncontrolled goroutine.
// Instead it enqueues the expiry closure onto tkRef's callback queue and
// signals tkRef.detCBWake (non-blocking), so the det timer-callback dispatcher
// goroutine — a detsched participant — runs the callback deterministically.
type detTcpipTimer struct {
	// detClock is det.Monotonic(); used in Reset to create new timers.
	// immutable after construction.
	detClock *ktime.SyntheticClock

	// monoNow is the timekeeperClock for monotonic; used to read Now() for
	// computing the deadline. In det mode, monotonicClock.Now() → GetTime →
	// det.Monotonic().Now(), so this is always virtual time.
	// immutable after construction.
	monoNow *timekeeperClock

	// fn is the callback to invoke on expiry.
	// immutable after construction.
	fn func()

	// tkRef is the Timekeeper that owns this timer. Used by NotifyTimer to
	// enqueue the expiry closure onto the det callback dispatcher queue.
	// Nil iff det mode is not active (i.e. t.det == nil); in that case
	// NotifyTimer falls back to the uncontrolled-goroutine path.
	// immutable after construction.
	tkRef *Timekeeper

	// mu protects t and resets.
	mu detTcpipTimerMutex

	// t is the current live timer. nil iff Stop has been called.
	// +checklocks:mu
	t ktime.Timer

	// resets counts Reset calls; used to discard stale expiry notifications.
	// resets is written with both mu and the SyntheticTimer's clock.mu held
	// (via incResets, called from Reset→SyntheticTimer.Set). It may be read
	// with either lock held. This matches the identical pattern in
	// timekeeperTcpipTimer; no +checklocks annotation is applied here.
	resets int
}

// Stop implements tcpip.Timer.Stop.
func (r *detTcpipTimer) Stop() bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.t == nil {
		return false
	}
	_, lastSetting := r.t.Set(ktime.Setting{}, nil)
	r.t.Destroy()
	r.t = nil
	return lastSetting.Enabled
}

// stopExpired is equivalent to Stop, but is called from the goroutine spawned
// in NotifyTimer to clean up the timer after expiry.
func (r *detTcpipTimer) stopExpired(reset int) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.t == nil || r.resets != reset {
		return
	}
	r.t.Destroy()
	r.t = nil
}

// Reset implements tcpip.Timer.Reset.
func (r *detTcpipTimer) Reset(d time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.t == nil {
		// Create a new SyntheticTimer from det.Monotonic().
		r.t = r.detClock.NewTimer(r)
	}
	r.t.Set(ktime.Setting{
		Enabled: true,
		Next:    r.monoNow.Now().Add(d),
	}, r.incResets)
}

func (r *detTcpipTimer) incResets() {
	r.resets++
}

// NotifyTimer implements ktime.Listener.NotifyTimer.
//
// NotifyTimer is called synchronously from SyntheticClock.setTimeLocked, which
// is itself called from VirtualTimeline.AdvanceTo, which is called from the
// scheduler's onQuiesce callback — i.e. UNDER THE DETSCHED SCHEDULER LOCK.
// Therefore NotifyTimer MUST NOT call any detsched method (no Acquire/Park).
//
// In deterministic mode (r.tkRef != nil): enqueue the expiry closure onto the
// Timekeeper's callback queue and signal the det timer-callback dispatcher
// goroutine via a non-blocking channel send. The dispatcher is a registered
// detsched participant that holds the run token before executing callbacks,
// preserving the Acquire-before-netstack-lock invariant and making timer
// callbacks part of the deterministic grant stream.
//
// In non-deterministic mode (r.tkRef == nil): keep the original uncontrolled
// goroutine pattern byte-for-byte unchanged.
func (r *detTcpipTimer) NotifyTimer(exp uint64) {
	// Cannot call Timer methods from within NotifyTimer due to lock ordering;
	// the closure captures thisReset to handle that in stopExpired.
	thisReset := r.resets

	if r.tkRef != nil {
		// Deterministic mode: enqueue onto the dispatcher's queue and signal
		// the wake channel non-blockingly. This path runs under the scheduler
		// lock — it MUST NOT call any detsched method or block.
		cb := func() {
			r.stopExpired(thisReset)
			r.fn()
		}
		r.tkRef.detCBMu.Lock()
		r.tkRef.detCBQueue = append(r.tkRef.detCBQueue, cb)
		r.tkRef.detCBMu.Unlock()
		// Non-blocking send: if the channel is already full the dispatcher
		// already knows it has work to do.
		select {
		case r.tkRef.detCBWake <- struct{}{}:
		default:
		}
		return
	}

	// Non-deterministic mode: original uncontrolled-goroutine path, unchanged.
	go func() {
		r.stopExpired(thisReset)
		r.fn()
	}()
}

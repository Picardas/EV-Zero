// SPDX-License-Identifier: MIT

package controller

import (
	"context"
	crand "crypto/rand"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Picardas/ev-zero/internal/backend"
	"github.com/Picardas/ev-zero/internal/config"
	"github.com/Picardas/ev-zero/internal/logx"
	"github.com/Picardas/ev-zero/internal/model"
	"github.com/Picardas/ev-zero/internal/state"
	"github.com/Picardas/ev-zero/internal/sysinfo"
)

// Runner errors.
var (
	ErrStopped = errors.New("controller stopped")
	ErrRunning = errors.New("controller already running")
	ErrPanic   = errors.New("controller panic")

	// ErrRebootUnavailable: no Rebooter is configured (tests, non-daemon use).
	ErrRebootUnavailable = errors.New("reboot not available")
	// ErrRebootRefused: the system has not been up for config.RebootMinUptime yet.
	ErrRebootRefused = errors.New("reboot refused")
)

// Rebooter asks the host to reboot (SPEC §8.8). Request must return at once: the reboot itself
// arrives later as SIGTERM. Cancel withdraws a request that was not acted on; it must succeed when
// there is none.
type Rebooter interface {
	Request() error
	Cancel() error
}

// shutdownBudget bounds the final duty-0 transaction: one full transaction plus margin (SPEC §8.7).
const shutdownBudget = config.Attempts*(config.ReplyTimeout+config.AttemptGap) + config.Tick

// Options configures a Runner.
type Options struct {
	Transport backend.Transport
	SysInfo   sysinfo.Info // nil: sysinfo.Host{}
	StatePath string       // "" disables persistence
	Rand      *rand.Rand   // nil: seeded from crypto/rand
	Rebooter  Rebooter     // nil: model.Reboot is rejected with ErrRebootUnavailable

	// OnStopping is called once when shutdown begins, before the duty-0 transaction; the daemon
	// sends STOPPING=1 there (SPEC §8.7 step 1).
	OnStopping func()

	// Test hooks. Zero values give the real clock, config.Tick and time.Local.
	Now          func() time.Time
	TickInterval time.Duration
	Location     *time.Location
	// Wall maps the tick time to the wall clock; nil: identity. The mock clock sets it (SPEC §13.3).
	Wall func(now time.Time) time.Time
}

type request struct {
	cmd   model.Command
	reply chan error
}

// Runner implements model.Controller. It is the only goroutine touching the Transport.
type Runner struct {
	tr        backend.Transport
	si        sysinfo.Info
	statePath string
	onStop    func()
	rebooter  Rebooter
	now       func() time.Time
	every     time.Duration
	loc       *time.Location
	wallFn    func(now time.Time) time.Time

	core      *Core
	trust     *ClockTrust
	saver     *saver // nil without a state path
	async     bool   // saves go through saver (only while Run is active)
	cmds      chan request
	done      chan struct{}
	running   atomic.Bool
	lastReset time.Time
	lastSys   time.Time
	// Reboot (SPEC §8.8): rebootArmed is set by the command and consumed after its tick;
	// rebootAt is when the request was made, zero when none is pending.
	rebootArmed bool
	rebootAt    time.Time
	// saveAtStart: entries from the last run still have to reach the half-hour log (SPEC §8.10.4).
	saveAtStart bool
	lastSweep   time.Time // the last retention sweep request (SPEC §8.10.4)
	cpu, rssi   float64
	cpuOK       bool
	rssiOK      bool

	mu     sync.Mutex
	latest model.Snapshot
	subs   map[int]chan model.Snapshot
	nextID int
	closed bool
}

var _ model.Controller = (*Runner)(nil)

// New loads state and prepares a Runner. It does not start the loop.
func New(opt Options) (*Runner, error) {
	if opt.Transport == nil {
		return nil, errors.New("controller: nil transport")
	}
	r := &Runner{
		tr:        opt.Transport,
		si:        opt.SysInfo,
		statePath: opt.StatePath,
		onStop:    opt.OnStopping,
		rebooter:  opt.Rebooter,
		now:       opt.Now,
		every:     opt.TickInterval,
		loc:       opt.Location,
		wallFn:    opt.Wall,
		cmds:      make(chan request),
		done:      make(chan struct{}),
		subs:      map[int]chan model.Snapshot{},
	}
	if r.statePath != "" {
		r.saver = newSaver(r.statePath)
	}
	if r.si == nil {
		r.si = sysinfo.Host{}
	}
	if r.now == nil {
		r.now = time.Now
	}
	if r.every <= 0 {
		r.every = config.Tick
	}
	if r.loc == nil {
		r.loc = time.Local
	}
	if r.wallFn == nil {
		r.wallFn = func(now time.Time) time.Time { return now }
	}
	rng := opt.Rand
	if rng == nil {
		var seed [32]byte
		_, _ = crand.Read(seed[:]) // never fails on Linux (Go ≥ 1.24 aborts instead)
		rng = rand.New(rand.NewChaCha8(seed))
	}

	file := state.File{Settings: model.DefaultSettings()}
	var downgraded bool
	if r.statePath != "" {
		f, warns, err := state.Load(r.statePath)
		if err != nil {
			logx.Warnf("cannot read state file %s: %v (using defaults)", r.statePath, err)
		}
		for _, w := range warns {
			logx.Warnf("%s", w)
			downgraded = downgraded || strings.Contains(w, state.PowerLossWarning)
		}
		file = f
		info, err := state.ScanBlockLog(r.saver.logPath)
		if err != nil {
			logx.Warnf("cannot read half-hour log %s: %v", r.saver.logPath, err)
		}
		if info.Skipped > 0 {
			logx.Warnf("half-hour log %s: skipped %d unreadable lines", r.saver.logPath, info.Skipped)
		}
		if info.Truncated {
			logx.Warnf("half-hour log %s: larger than %d bytes; the rest was not read", r.saver.logPath, config.BlockLogMaxBytes)
		}
		r.saver.lastLogged, r.saver.logEntries = info.LastStart, info.Entries
		file.Cost.LastStart = max(file.Cost.LastStart, info.LastStart)
		kept := file.Unlogged[:0]
		for _, e := range file.Unlogged {
			if e.Start > info.LastStart {
				kept = append(kept, e)
			}
		}
		file.Unlogged = kept
	}
	bootID, ok := r.si.BootID()
	if !ok {
		logx.Warnf("cannot read boot_id: clock trust will not survive a daemon restart")
	}
	r.trust = NewClockTrust(bootID, file.Clock)
	now := r.now()
	r.core = NewCore(file.Settings, now, rng)
	r.core.RestoreCost(file.Cost, file.Unlogged)
	r.saveAtStart = len(file.Unlogged) > 0
	if downgraded {
		r.core.MarkDirty()
	}
	r.latest = r.snapshot(now)
	return r, nil
}

// Run executes ticks until ctx is cancelled, then performs the shutdown sequence (SPEC §8.7):
// duty 0, save state. It calls onTick after every tick (the daemon sends WATCHDOG=1 there).
// A panic inside the loop is recovered: the shutdown sequence runs and Run returns ErrPanic.
func (r *Runner) Run(ctx context.Context, onTick func()) (err error) {
	if !r.running.CompareAndSwap(false, true) {
		return ErrRunning
	}
	defer close(r.done)
	if r.saver != nil {
		r.saver.start()
		r.async = true
	}
	defer func() {
		if p := recover(); p != nil {
			logx.Errorf("controller panic: %v", p)
			r.safeShutdown(ctx)
			err = fmt.Errorf("%w: %v", ErrPanic, p)
		}
	}()

	r.tick(ctx, onTick)
	t := time.NewTicker(r.every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			r.shutdown(ctx)
			return nil
		case <-t.C:
			r.tick(ctx, onTick)
		case req := <-r.cmds:
			err := r.handle(ctx, req.cmd)
			if err == nil {
				r.tick(ctx, onTick) // mode and timer changes take effect at once (SPEC §8.1)
			}
			if r.rebootArmed {
				// Only after the duty-0 tick above has been sent (SPEC §8.8 steps 3-5).
				err = r.requestReboot(ctx)
			}
			req.reply <- err
		}
	}
}

// Do implements model.Controller. It returns after the command and its immediate tick ran;
// with the board offline that tick can take up to about two seconds.
func (r *Runner) Do(ctx context.Context, cmd model.Command) error {
	req := request{cmd: cmd, reply: make(chan error, 1)}
	select {
	case r.cmds <- req:
	case <-ctx.Done():
		return ctx.Err()
	case <-r.done:
		return ErrStopped
	}
	select {
	case err := <-req.reply:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-r.done: // Run panicked while handling this command
		select {
		case err := <-req.reply:
			return err
		default:
			return ErrStopped
		}
	}
}

// Latest implements model.Controller.
func (r *Runner) Latest() model.Snapshot {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.latest
}

// Subscribe implements model.Controller. The channel holds at most one Snapshot (the newest) and
// starts with the current one. It is closed by cancel or when Run returns.
func (r *Runner) Subscribe() (<-chan model.Snapshot, func()) {
	ch := make(chan model.Snapshot, 1)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		ch <- r.latest
		close(ch)
		return ch, func() {}
	}
	id := r.nextID
	r.nextID++
	r.subs[id] = ch
	ch <- r.latest
	return ch, func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if c, ok := r.subs[id]; ok {
			delete(r.subs, id)
			close(c)
		}
	}
}

func (r *Runner) handle(ctx context.Context, cmd model.Command) error {
	switch v := cmd.(type) {
	case model.ResetBridge:
		return r.manualReset(ctx)
	case model.Reboot:
		return r.reboot(v)
	}
	changed, err := r.core.Command(cmd)
	r.flushLogs()
	if err != nil {
		return err
	}
	if changed {
		r.save(r.now()) // save immediately on any config change (SPEC §8.6)
	}
	return nil
}

func (r *Runner) manualReset(ctx context.Context) error {
	now := r.now()
	if !r.lastReset.IsZero() && now.Sub(r.lastReset) < config.ResetDebounce {
		logx.Debugf("manual bridge reset debounced")
		return nil
	}
	r.lastReset = now
	logx.Infof("manual bridge reset requested")
	runtime.LockOSThread()
	err := r.tr.Reset(ctx)
	runtime.UnlockOSThread()
	r.core.ClearAddr()
	if err != nil {
		logx.Errorf("bridge reset failed: %v", err)
		return fmt.Errorf("bridge reset: %w", err)
	}
	return nil
}

// reboot accepts or refuses a reboot request (SPEC §8.8 step 2). On acceptance it sets the hold,
// so the command's tick sends duty 0, and arms requestReboot to run after that tick.
func (r *Runner) reboot(cmd model.Reboot) error {
	from := cmd.From
	if from == "" {
		from = "an unknown client"
	}
	if r.rebooter == nil {
		logx.Warnf("reboot requested by %s, but this daemon cannot reboot the system", from)
		return ErrRebootUnavailable
	}
	if !r.rebootAt.IsZero() {
		logx.Infof("reboot already requested; ignoring repeat press from %s", from)
		return nil
	}
	if up, ok := r.si.Boottime(); ok && up < config.RebootMinUptime {
		logx.Infof("reboot refused: system booted %s ago (minimum %s)", up.Truncate(time.Second), config.RebootMinUptime)
		return fmt.Errorf("%w: system up for less than %s", ErrRebootRefused, config.RebootMinUptime)
	}
	logx.Warnf("reboot requested by %s (mode=%s, charging=%s): stopping the charge and rebooting",
		from, r.core.Settings().Mode, onOff(r.core.Snapshot(r.now()).Applied, "yes", "no"))
	r.core.SetHold(true)
	r.rebootArmed = true
	return nil
}

// requestReboot runs after the duty-0 tick: log the outcome, save, then ask the host to reboot
// (SPEC §8.8 steps 3-5). A failed request lifts the hold at once.
func (r *Runner) requestReboot(ctx context.Context) error {
	r.rebootArmed = false
	if ctx.Err() != nil {
		// Shutting down for another reason: do not turn a stop into a reboot.
		logx.Infof("reboot request dropped: already shutting down")
		return ErrStopped
	}
	if r.core.DutyZeroConfirmed() {
		logx.Infof("charge stopped for reboot (board confirmed duty 0)")
	} else {
		logx.Warnf("could not confirm duty 0 before reboot; rebooting anyway (shutdown and stop-charge repeat it)")
	}
	now := r.now()
	r.save(now)
	r.waitSaved() // the state is on disk before the host is asked to reboot (SPEC §8.8 step 4)
	if err := r.rebooter.Request(); err != nil {
		logx.Errorf("reboot request failed: %v", err)
		r.core.SetHold(false)
		return fmt.Errorf("reboot: %w", err)
	}
	r.rebootAt = now
	logx.Infof("reboot requested from the system; waiting for shutdown")
	return nil
}

// rebootTimeout withdraws a request that has not led to a shutdown within config.RebootTimeout
// and lifts the hold. It never runs once shutdown has begun, so a slow but clean reboot cannot
// resume charging.
func (r *Runner) rebootTimeout(ctx context.Context, now time.Time) {
	if r.rebootAt.IsZero() || ctx.Err() != nil || now.Sub(r.rebootAt) < config.RebootTimeout {
		return
	}
	logx.Errorf("reboot did not happen within %s; is ev-zero-reboot.path enabled? (see docs/install.md)", config.RebootTimeout)
	if err := r.rebooter.Cancel(); err != nil {
		logx.Warnf("cannot withdraw the reboot request: %v", err)
	}
	r.rebootAt = time.Time{}
	r.core.SetHold(false)
}

func (r *Runner) tick(ctx context.Context, onTick func()) {
	// Retick at most once: it exists only to send duty 0 straight after a fault halt.
	for i := 0; i < 2 && ctx.Err() == nil; i++ {
		if !r.tickOnce(ctx, onTick) {
			return
		}
	}
}

func (r *Runner) tickOnce(ctx context.Context, onTick func()) (retick bool) {
	now := r.now()
	if r.async && r.saver.takeFailed() {
		r.core.MarkDirty() // retried with the next periodic save, and at shutdown
	}
	if r.saver != nil {
		last, _ := r.saver.logState()
		r.core.MarkLogged(last)
	}
	if r.lastSys.IsZero() || now.Sub(r.lastSys) >= config.SysInfoRefresh {
		r.lastSys = now
		r.cpu, r.cpuOK = r.si.CPUTemp()
		r.rssi, r.rssiOK = r.si.RSSI()
	}
	r.rebootTimeout(ctx, now)
	lt := r.wallFn(now).In(r.loc)
	synced := r.si.ClockSynced()
	bt, btOK := r.si.Boottime()
	v := r.trust.Observe(lt, synced, bt, btOK)
	duty := r.core.Plan(Inputs{Now: now, Minute: lt.Hour()*60 + lt.Minute(), Wall: lt, ClockTrusted: v.Trusted, FailOpen: v.FailOpen})
	r.flushLogs()

	// Retention sweep of the half-hour log (SPEC §8.10.4): at the first trusted tick, every 24 h, and
	// when the core found block starts dated in the future.
	again := r.core.TakeSweep()
	if r.async && v.Trusted && (again || r.lastSweep.IsZero() || now.Sub(r.lastSweep) >= config.BlockLogSweepEvery) {
		r.lastSweep = now
		future := lt.Add(config.BlockFutureSlack).Unix()
		if again {
			// The core has just restarted recording from the current half-hour: the log keeps
			// nothing later than the half-hour before it, the same limit as the core's (SPEC §8.10.2).
			future = blockStart(lt.Unix()) - blockSeconds
		}
		r.saver.sweep(lt.AddDate(0, -config.BlockLogRetentionMonths, 0).Unix(), future)
	}

	res := r.transact(ctx, duty)
	if ctx.Err() != nil {
		return false // shutting down; the shutdown transaction follows
	}
	out := r.core.Apply(now, res)
	r.flushLogs()
	if out.ResetBridge {
		runtime.LockOSThread()
		err := r.tr.Reset(ctx)
		runtime.UnlockOSThread()
		if err != nil {
			logx.Limitedf(logx.Warn, "bridge reset failed: %v", err)
		}
	}
	if out.Save || r.trust.SaveDue() || r.saveAtStart {
		r.saveAtStart = false
		r.save(now)
	}
	r.publish(now)
	if onTick != nil {
		onTick()
	}
	return out.Retick
}

// transact runs discover (if needed) and the confirmed poll on a locked OS thread, so the
// 1 ms RX polling is not descheduled long enough to overrun the FIFO (SPEC §3.1).
func (r *Runner) transact(ctx context.Context, duty uint16) PollResult {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	addr := r.core.Addr()
	if addr == "" {
		a, err := discover(ctx, r.tr)
		if err != nil {
			logx.Debugf("discover failed: %v", err)
			return PollResult{Err: err}
		}
		addr = a
	}
	rec, err := pollConfirmed(ctx, r.tr, addr, duty)
	res := PollResult{Addr: addr, Record: rec, Err: err}
	switch {
	case errors.Is(err, ErrDutyNotConfirmed):
		res.HaveRecord = true
		logx.Limitedf(logx.Error, "%v", err)
	case err != nil:
		logx.Debugf("poll failed: %v", err)
	}
	return res
}

// save persists the settings and the clock record. While Run is active the write happens on the
// saver goroutine, so a slow SD card (seconds per fsync) never delays a tick or a command reply
// (SPEC §8.6); a failed write marks the state dirty again at the next tick.
func (r *Runner) save(now time.Time) {
	rec := r.trust.Record()
	r.trust.MarkPersisted(rec) // even if the write fails: a stale record only shortens trust
	if r.statePath == "" {
		r.core.MarkLogged(math.MaxInt64) // no state path, so no half-hour log
		r.core.MarkSaved(now)
		return
	}
	// Every save reflects what the log holds: blocks that have reached it are not written again.
	last, _ := r.saver.logState()
	r.core.MarkLogged(last)
	cs, ul := r.core.Cost()
	f := state.File{Settings: r.core.Settings(), Clock: rec, Cost: cs, Unlogged: ul}
	if r.async {
		r.saver.put(f)
		r.core.MarkSaved(now)
		return
	}
	if r.saver.writeAll(f) != nil { // writeAll has logged it
		return
	}
	r.core.MarkSaved(now)
}

// waitSaved blocks until every background save so far has been written; a failed one marks the
// state dirty again.
func (r *Runner) waitSaved() {
	if r.async && r.saver.wait() {
		r.core.MarkDirty()
	}
}

func logSaveError(path string, err error) {
	logx.Limitedf(logx.Error, "failed to save state to %s: %v", path, err)
}

// saver writes state files on its own goroutine (started by Run), one at a time and in order. Only
// the newest pending file is kept: an older one that has not been written yet is superseded.
type saver struct {
	path    string
	logPath string // the half-hour log (SPEC §8.10.4)
	mu      sync.Mutex
	cond    *sync.Cond
	// pending is the file to write next; queued counts put calls and written the last put whose
	// file has been written (or whose write failed). failed is set by a failed write.
	pending         *state.File
	queued, written uint64
	failed, closed  bool
	done            chan struct{}
	write           func(path string, f state.File) error // state.Save; a test hook
	// lastLogged is the start of the last entry known to be in the half-hour log, and logEntries the
	// number of entries in it (guarded by mu).
	lastLogged int64
	logEntries int
	appendLog  func(string, []model.LogEntry) error // state.AppendBlockLog; a test hook
	// A retention sweep is pending while sweepCutoff != 0. sweeps counts the requests and swept the
	// last one that has run.
	sweepCutoff, sweepFuture int64
	sweeps, swept            uint64
	sweepLog                 func(string, int64, int64, int64) (state.SweepResult, error) // state.SweepBlockLog; a test hook
}

func newSaver(path string) *saver {
	s := &saver{path: path, done: make(chan struct{}), write: state.Save, appendLog: state.AppendBlockLog, sweepLog: state.SweepBlockLog,
		logPath: filepath.Join(filepath.Dir(path), config.BlockLogFileName)}
	s.cond = sync.NewCond(&s.mu)
	return s
}

func (s *saver) start() { go s.loop() }

func (s *saver) put(f state.File) {
	s.mu.Lock()
	s.pending = &f
	s.queued++
	s.mu.Unlock()
	s.cond.Broadcast()
}

// writeAll writes the state file, then appends to the half-hour log the unlogged entries that are
// not in it yet (SPEC §8.10.4). It logs its own errors. Only a failed state write is returned: after
// a failed append the entries are still in the state file and are tried again with the next save, so
// it must not cause a save by itself.
func (s *saver) writeAll(f state.File) error {
	if err := s.write(s.path, f); err != nil {
		logSaveError(s.path, err)
		return err
	}
	s.mu.Lock()
	last := s.lastLogged
	s.mu.Unlock()
	var todo []model.LogEntry
	for _, e := range f.Unlogged {
		if e.Start > last {
			todo = append(todo, e)
		}
	}
	if len(todo) == 0 {
		return nil
	}
	if err := s.appendLog(s.logPath, todo); err != nil {
		logx.Limitedf(logx.Error, "failed to append to half-hour log %s: %v", s.logPath, err)
		return nil
	}
	s.mu.Lock()
	s.lastLogged, s.logEntries = todo[len(todo)-1].Start, s.logEntries+len(todo)
	s.mu.Unlock()
	return nil
}

// logState returns the start of the last entry known to be in the log, and the number of entries.
// While a sweep is waiting or running it reports 0 for the start: the sweep may remove entries, so
// no queued block is taken as logged until it has run (SPEC §8.10.4).
func (s *saver) logState() (lastLogged int64, entries int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.swept < s.sweeps {
		return 0, s.logEntries
	}
	return s.lastLogged, s.logEntries
}

// sweep asks the writer goroutine to remove from the half-hour log the entries older than cutoff
// and those starting after future (SPEC §8.10.4). It does not wait.
func (s *saver) sweep(cutoff, future int64) {
	s.mu.Lock()
	s.sweepCutoff, s.sweepFuture = cutoff, future
	s.sweeps++
	s.mu.Unlock()
	s.cond.Broadcast()
}

func (s *saver) loop() {
	defer close(s.done)
	s.mu.Lock()
	for {
		for s.pending == nil && s.sweepCutoff == 0 && !s.closed {
			s.cond.Wait()
		}
		switch {
		case s.pending != nil:
			f, seq := *s.pending, s.queued
			s.pending = nil
			s.mu.Unlock()
			err := s.writeAll(f)
			s.mu.Lock()
			s.failed = s.failed || err != nil
			s.written = seq
		case s.sweepCutoff != 0 && !s.closed:
			cutoff, future, seq := s.sweepCutoff, s.sweepFuture, s.sweeps
			s.sweepCutoff = 0
			s.mu.Unlock()
			res, err := s.sweepLog(s.logPath, cutoff, 0, future)
			switch {
			case err != nil:
				logx.Limitedf(logx.Warn, "half-hour log sweep failed: %v", err)
			case res.Expired+res.Future+res.Unreadable > 0:
				logx.Infof("half-hour log: removed %d entries older than 6 months, %d dated in the future and %d unreadable lines",
					res.Expired, res.Future, res.Unreadable)
			}
			s.mu.Lock()
			if err == nil {
				s.lastLogged, s.logEntries = res.LastStart, res.Entries
			}
			s.swept = seq
		default:
			s.mu.Unlock()
			return // closed and drained
		}
		s.cond.Broadcast()
	}
}

// waitWritten blocks until every file put so far has been written (or its write failed).
func (s *saver) waitWritten() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for s.written < s.queued {
		s.cond.Wait()
	}
}

// wait is waitWritten, then reports and clears a failure.
func (s *saver) wait() (failed bool) {
	s.waitWritten()
	return s.takeFailed()
}

// takeFailed reports and clears a failure without waiting.
func (s *saver) takeFailed() (failed bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	failed, s.failed = s.failed, false
	return failed
}

// close writes any pending file, stops the goroutine and reports a failure since the last check.
func (s *saver) close() (failed bool) {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	s.cond.Broadcast()
	<-s.done
	return s.takeFailed()
}

func (r *Runner) flushLogs() {
	for _, l := range append(r.trust.TakeLogs(), r.core.TakeLogs()...) {
		switch l.Level {
		case logx.Error:
			logx.Errorf("%s", l.Msg)
		case logx.Warn:
			logx.Warnf("%s", l.Msg)
		case logx.Info:
			logx.Infof("%s", l.Msg)
		default:
			logx.Debugf("%s", l.Msg)
		}
	}
}

func (r *Runner) snapshot(now time.Time) model.Snapshot {
	s := r.core.Snapshot(now)
	s.RS485Errors = r.tr.ErrorCount()
	s.CPUTempC, s.CPUTempOK = r.cpu, r.cpuOK
	s.RSSIdBm, s.RSSIOK = r.rssi, r.rssiOK
	s.ClockSyncAge, s.ClockSyncKnown = r.trust.LastSync()
	if r.saver != nil {
		_, s.LogEntries = r.saver.logState()
	}
	return s
}

// publish stores the Snapshot and hands it to every subscriber without blocking: a full
// channel has its stale value replaced. Only the Runner goroutine publishes.
func (r *Runner) publish(now time.Time) {
	s := r.snapshot(now)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.latest = s
	for _, ch := range r.subs {
		select {
		case ch <- s:
			continue
		default:
		}
		select {
		case <-ch:
		default:
		}
		select {
		case ch <- s:
		default:
		}
	}
}

// shutdown is SPEC §8.7 steps 1–3 for the parts the Runner owns.
func (r *Runner) shutdown(ctx context.Context) {
	logx.Infof("shutting down cleanly")
	if r.onStop != nil {
		r.onStop()
	}
	now := r.now()
	r.core.Shutdown(now)
	if addr := r.core.Addr(); addr != "" {
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownBudget)
		runtime.LockOSThread()
		rec, err := poll(sctx, r.tr, addr, 0)
		runtime.UnlockOSThread()
		cancel()
		if err == nil && rec.HubDutyLimit == 0 {
			logx.Infof("charge stopped (board confirmed duty 0)")
		} else {
			if err != nil {
				logx.Debugf("shutdown poll: %v", err)
			}
			logx.Warnf("WARNING: could not confirm duty 0 on shutdown")
		}
	}
	if r.async {
		// Finish the background writes first; the final save below is synchronous.
		r.async = false
		if r.saver.close() {
			r.core.MarkDirty()
		}
	}
	if r.core.Dirty() || r.trust.Unsaved() {
		r.save(now)
	}
	r.publish(now)
	r.mu.Lock()
	r.closed = true
	for id, ch := range r.subs {
		delete(r.subs, id)
		close(ch)
	}
	r.mu.Unlock()
}

func (r *Runner) safeShutdown(ctx context.Context) {
	defer func() {
		if p := recover(); p != nil {
			logx.Errorf("controller panic during shutdown: %v", p)
		}
	}()
	r.shutdown(ctx)
}

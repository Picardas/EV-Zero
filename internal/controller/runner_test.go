// SPDX-License-Identifier: MIT

package controller

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Picardas/ev-zero/internal/backend"
	"github.com/Picardas/ev-zero/internal/config"
	"github.com/Picardas/ev-zero/internal/eoproto"
	"github.com/Picardas/ev-zero/internal/logx"
	"github.com/Picardas/ev-zero/internal/model"
	"github.com/Picardas/ev-zero/internal/state"
)

const testAddr = "0000ABCD"

// fakeBoard is a Transport that answers like the EO board, using the eoproto encoders.
type fakeBoard struct {
	mu       sync.Mutex
	state    uint8
	p1       uint16
	recLen   int
	offline  bool
	capTo    uint16 // non-zero: echo min(duty, capTo)
	echo     *uint16
	resetErr error
	errs     uint64
	resets   int
	discover int
	duties   []uint16
	closed   bool
}

func newBoard() *fakeBoard { return &fakeBoard{state: 6, recLen: 76} }

func (b *fakeBoard) set(f func(b *fakeBoard)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	f(b)
}

func (b *fakeBoard) polls() []uint16 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]uint16(nil), b.duties...)
}

func (b *fakeBoard) lastDuty() uint16 {
	p := b.polls()
	if len(p) == 0 {
		return 0xFFFF
	}
	return p[len(p)-1]
}

func (b *fakeBoard) answer(req []byte) ([]byte, error) {
	if b.offline {
		return nil, backend.ErrTimeout
	}
	if bytes.Equal(req, eoproto.Discover()) {
		b.discover++
		return eoproto.EncodeDiscoverReply(testAddr), nil
	}
	// "+0<addr><duty %03X><CK>\r"
	n := len(req)
	if n < 7 || req[0] != '+' || req[n-1] != '\r' {
		return nil, backend.ErrBus
	}
	ck, err := strconv.ParseUint(string(req[n-3:n-1]), 16, 8)
	if err != nil || byte(ck) != eoproto.Checksum(req[:n-3]) {
		return nil, backend.ErrBus
	}
	duty64, err := strconv.ParseUint(string(req[n-6:n-3]), 16, 16)
	if err != nil || string(req[2:n-6]) != testAddr {
		return nil, backend.ErrBus
	}
	duty := uint16(duty64)
	b.duties = append(b.duties, duty)
	echo := duty
	if b.capTo != 0 && duty > b.capTo {
		echo = b.capTo
	}
	if b.echo != nil {
		echo = *b.echo
	}
	r := eoproto.Record{
		Len: b.recLen, FirmwareVersion: 0x14, SwitchSetting: 0xF, ChargeDuty: echo, LiveVoltageRaw: 852,
		FrequencyHz: 50, ChargerState: b.state, PlugState: 1, HubDutyLimit: echo, MaxCurrentRaw: 0x215,
		PersistentID: 0x12345678, WatchdogTime: 0x3C, P1x10: b.p1,
	}
	switch {
	case b.recLen < 66:
		r.MaxCurrentRaw, r.PersistentID, r.WatchdogTime, r.P1x10 = 0, 0, 0, 0
	case b.recLen < 76:
		r.P1x10 = 0
	}
	return eoproto.EncodeRecord(r)
}

func (b *fakeBoard) Exchange(ctx context.Context, op string, req []byte, accept func([]byte) error) ([]byte, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var last error
	for i := 0; i < config.Attempts; i++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		line, err := b.answer(req)
		if err == nil {
			if err = accept(line); err == nil {
				return line, nil
			}
			err = fmt.Errorf("%w: %v", backend.ErrBadReply, err)
		}
		b.errs++
		last = err
	}
	return nil, fmt.Errorf("RS-485 %s failed: %w", op, last)
}

func (b *fakeBoard) Reset(context.Context) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.resets++
	return b.resetErr
}

func (b *fakeBoard) ErrorCount() uint64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.errs
}

func (b *fakeBoard) Close() error { b.closed = true; return nil }

const testBootID = "6f1c9a3e-2b4d-4e8f-9a1b-0c2d3e4f5a6b"

// fakeHost is a sysinfo.Info with counters. Its boot ID is testBootID unless noBootID is set
// before New; its CLOCK_BOOTTIME is boottime (ns).
type fakeHost struct {
	unsynced   atomic.Bool
	panicNow   atomic.Bool
	noBoottime atomic.Bool
	boottime   atomic.Int64
	noBootID   bool
	tempCalls  atomic.Int32
}

func (h *fakeHost) Boottime() (time.Duration, bool) {
	return time.Duration(h.boottime.Load()), !h.noBoottime.Load()
}

func (h *fakeHost) BootID() (string, bool) {
	if h.noBootID {
		return "", false
	}
	return testBootID, true
}

func (h *fakeHost) advanceBoot(d time.Duration) { h.boottime.Add(int64(d)) }

func (h *fakeHost) ClockSynced() bool {
	if h.panicNow.Load() {
		panic("boom")
	}
	return !h.unsynced.Load()
}
func (h *fakeHost) CPUTemp() (float64, bool) { h.tempCalls.Add(1); return 23.4, true }
func (h *fakeHost) RSSI() (float64, bool)    { return 0, false }

// fakeClock is a settable clock; step, if set, advances it on every reading.
type fakeClock struct {
	mu   sync.Mutex
	t    time.Time
	step time.Duration
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := c.t
	c.t = c.t.Add(c.step)
	return t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// logBuf captures logx output.
type logBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func captureLogs(t *testing.T) *logBuf {
	lb := &logBuf{}
	logx.SetOutput(lb)
	logx.SetLevel(logx.Debug)
	t.Cleanup(func() { logx.SetOutput(os.Stderr); logx.SetLevel(logx.Info) })
	return lb
}

type rig struct {
	t      *testing.T
	board  *fakeBoard
	host   *fakeHost
	clock  *fakeClock
	r      *Runner
	path   string
	logs   *logBuf
	ticks  atomic.Int32
	cancel context.CancelFunc
	errc   chan error
	stops  atomic.Int32
}

type rigOpt func(*Options)

func newRig(t *testing.T, stateFile string, opts ...rigOpt) *rig {
	t.Helper()
	g := &rig{t: t, board: newBoard(), host: &fakeHost{}, clock: &fakeClock{t: t0}, logs: captureLogs(t)}
	g.path = filepath.Join(t.TempDir(), "state")
	if stateFile != "" {
		if err := os.WriteFile(g.path, []byte(stateFile), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	opt := Options{
		Transport:    g.board,
		SysInfo:      g.host,
		StatePath:    g.path,
		Rand:         rand.New(fixedSource(1)),
		OnStopping:   func() { g.stops.Add(1) },
		Now:          g.clock.Now,
		TickInterval: time.Hour, // ticks are driven by commands unless a test says otherwise
		Location:     time.UTC,
	}
	for _, o := range opts {
		o(&opt)
	}
	r, err := New(opt)
	if err != nil {
		t.Fatal(err)
	}
	g.r = r
	return g
}

func (g *rig) start() {
	ctx, cancel := context.WithCancel(context.Background())
	g.cancel = cancel
	g.errc = make(chan error, 1)
	go func() { g.errc <- g.r.Run(ctx, func() { g.ticks.Add(1) }) }()
	g.t.Cleanup(func() { g.stop() })
}

func (g *rig) stop() error {
	if g.cancel == nil {
		return nil
	}
	g.cancel()
	g.cancel = nil
	select {
	case err := <-g.errc:
		return err
	case <-time.After(10 * time.Second):
		g.t.Fatal("Run did not return")
		return nil
	}
}

// flushedPath waits for the Runner's background state writes, then returns the state path.
func (g *rig) flushedPath() string {
	g.r.saver.waitWritten()
	return g.path
}

// readState returns the state file once the background writes have finished.
func (g *rig) readState() ([]byte, error) { return os.ReadFile(g.flushedPath()) }

func (g *rig) do(cmd model.Command) {
	g.t.Helper()
	if err := g.r.Do(context.Background(), cmd); err != nil {
		g.t.Fatalf("Do(%#v): %v", cmd, err)
	}
}

var runs sync.Map

// firstRun reports whether this is the test's first run in the process. Rate-limited log lines
// (logx.Limitedf, 10 s of wall time per call site) are only checked then, so -count=N passes.
func firstRun(t *testing.T) bool {
	n, _ := runs.LoadOrStore(t.Name(), new(atomic.Int32))
	return n.(*atomic.Int32).Add(1) == 1
}

// nudge runs one tick through a no-op command.
func (g *rig) nudge() { g.do(model.SetMode{Mode: g.r.Latest().Settings.Mode}) }

func TestNewNeedsTransport(t *testing.T) {
	if _, err := New(Options{}); err == nil {
		t.Fatal("nil transport accepted")
	}
}

func TestRunnerOnModeAndShutdown(t *testing.T) {
	g := newRig(t, "")
	snaps, cancelSub := g.r.Subscribe()
	defer cancelSub()
	if s := <-snaps; s.ControllerConnected || s.Settings != model.DefaultSettings() {
		t.Fatalf("initial snapshot %+v", s)
	}
	g.start()
	g.do(model.SetMode{Mode: model.ModeOn})
	if d := g.board.lastDuty(); d != 0 {
		t.Fatalf("duty %#x during start-up hold-off", d)
	}
	if s := g.r.Latest(); !s.ControllerConnected || s.BoardAddr != testAddr || s.Applied || !s.Desired {
		t.Fatalf("snapshot %+v", s)
	}
	if !strings.Contains(g.logs.String(), "ev-zero[INF]: connected to EO board 0000ABCD (fw=0x14, len=76, wd_cur=0x000, wd_time=0x03C)") {
		t.Fatalf("logs:\n%s", g.logs)
	}
	if b, _ := g.readState(); !strings.Contains(string(b), "mode=On\n") {
		t.Fatalf("not saved immediately:\n%s", b)
	}

	g.board.set(func(b *fakeBoard) { b.state, b.p1 = 12, 312 })
	g.clock.Advance(16 * time.Second)
	g.nudge()
	if d := g.board.lastDuty(); d != 0x215 {
		t.Fatalf("duty %#x after hold-off", d)
	}
	g.clock.Advance(2 * time.Second)
	g.nudge()
	s := g.r.Latest()
	if !s.Applied || s.PilotDuty != 0x215 || !s.HasPhases || s.CurrentA != 31.2 || s.TotalKWh <= 0 ||
		s.CPUTempC != 23.4 || !s.CPUTempOK || s.RSSIOK || s.RecordLen != 76 {
		t.Fatalf("charging snapshot %+v", s)
	}
	total := s.TotalKWh

	if err := g.stop(); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if d := g.board.lastDuty(); d != 0 {
		t.Fatalf("final duty %#x", d)
	}
	logs := g.logs.String()
	for _, want := range []string{
		"ev-zero[INF]: shutting down cleanly\n",
		"ev-zero[INF]: charge stopped (board confirmed duty 0)\n",
	} {
		if !strings.Contains(logs, want) {
			t.Fatalf("missing %q in:\n%s", want, logs)
		}
	}
	if g.stops.Load() != 1 {
		t.Fatal("OnStopping not called once")
	}
	file, _, _ := state.Load(g.flushedPath())
	saved := file.Settings
	if math.Abs(saved.EnergyTotalKWh-total) > 1e-6 {
		t.Fatalf("energy not saved on shutdown: %v vs %v", saved.EnergyTotalKWh, total)
	}
	if g.r.Latest().Applied {
		t.Fatal("final snapshot still applied")
	}
	// The subscription is closed after the final snapshot.
	for range snaps {
	}
	if err := g.r.Do(context.Background(), model.SetMode{}); !errors.Is(err, ErrStopped) {
		t.Fatalf("Do after stop: %v", err)
	}
	if err := g.r.Run(context.Background(), nil); !errors.Is(err, ErrRunning) {
		t.Fatalf("second Run: %v", err)
	}
	ch, cancel := g.r.Subscribe()
	if _, ok := <-ch; !ok {
		t.Fatal("late subscriber got no snapshot")
	}
	if _, ok := <-ch; ok {
		t.Fatal("late subscription not closed")
	}
	cancel()
}

func TestRunnerShutdownUnconfirmed(t *testing.T) {
	g := newRig(t, "")
	g.start()
	g.nudge()
	g.board.set(func(b *fakeBoard) { b.offline = true })
	g.stop()
	if !strings.Contains(g.logs.String(), "ev-zero[WRN]: WARNING: could not confirm duty 0 on shutdown\n") {
		t.Fatalf("logs:\n%s", g.logs)
	}
}

func TestRunnerShutdownWithoutAddress(t *testing.T) {
	g := newRig(t, "")
	g.board.set(func(b *fakeBoard) { b.offline = true })
	g.start()
	g.nudge()
	g.stop()
	logs := g.logs.String()
	if strings.Contains(logs, "duty 0") || !strings.Contains(logs, "shutting down cleanly") {
		t.Fatalf("logs:\n%s", logs)
	}
}

func TestRunnerPowerLossDowngrade(t *testing.T) {
	g := newRig(t, "version=1\nmode=On\nt1_enabled=1\n")
	if s := g.r.Latest().Settings; s.Mode != model.ModeOff || !s.Timers[0].Enabled {
		t.Fatalf("loaded %+v", s)
	}
	if !strings.Contains(g.logs.String(), "ev-zero[WRN]: power-loss safety: downgraded persisted mode On -> Off on startup\n") {
		t.Fatalf("logs:\n%s", g.logs)
	}
	g.start()
	g.nudge()
	if g.board.lastDuty() != 0 {
		t.Fatal("charging after downgrade")
	}
	g.stop()
	if b, _ := g.readState(); !strings.Contains(string(b), "mode=Off\n") {
		t.Fatalf("downgrade not persisted:\n%s", b)
	}
}

func TestRunnerBadStateFile(t *testing.T) {
	g := newRig(t, "mode=Sometimes\n")
	if !strings.Contains(g.logs.String(), "ev-zero[WRN]: state file: invalid mode=") {
		t.Fatalf("logs:\n%s", g.logs)
	}
	dir := t.TempDir()
	r, err := New(Options{Transport: newBoard(), StatePath: dir, SysInfo: &fakeHost{}}) // a directory: unreadable
	if err != nil || r.Latest().Settings != model.DefaultSettings() {
		t.Fatalf("New: %v", err)
	}
	if !strings.Contains(g.logs.String(), "cannot read state file "+dir) {
		t.Fatalf("logs:\n%s", g.logs)
	}
}

func TestRunnerCommandValidation(t *testing.T) {
	g := newRig(t, "")
	g.start()
	g.nudge()
	before := len(g.board.polls())
	bad := []model.Command{
		model.SetTimerStart{Index: 2, Minute: 0},
		model.SetTimerEnabled{Index: -1},
		model.SetTimerEnd{Index: 0, Minute: 1440},
		model.SetVoltageCorrection{Percent: math.NaN()},
		model.SetVoltageCorrection{Percent: 151},
		model.SetMode{Mode: 9},
		nil,
	}
	for _, c := range bad {
		if err := g.r.Do(context.Background(), c); !errors.Is(err, ErrInvalid) {
			t.Errorf("Do(%#v) = %v", c, err)
		}
	}
	if n := len(g.board.polls()); n != before {
		t.Fatalf("rejected commands ticked (%d polls)", n-before)
	}
	g.do(model.SetTimerWindow{Index: 1, Start: 1380, End: 60})
	g.do(model.SetRandomStartDelay{On: false})
	g.do(model.SetVoltageCorrection{Percent: 100})
	file, _, _ := state.Load(g.flushedPath())
	s := file.Settings
	if s.Timers[1] != (model.Timer{Enabled: true, Start: 1380, End: 60}) || s.RandomStartDelay || s.VoltageCorrection != 100 {
		t.Fatalf("persisted %+v", s)
	}
	if v := g.r.Latest().VoltageV; math.Abs(v-301.23) > 0.01 {
		t.Fatalf("voltage %v", v)
	}
}

func TestRunnerDoContext(t *testing.T) {
	g := newRig(t, "")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := g.r.Do(ctx, model.SetMode{}); !errors.Is(err, context.Canceled) { // not running yet
		t.Fatalf("Do: %v", err)
	}
}

func TestRunnerCommsLossAndAutoReset(t *testing.T) {
	g := newRig(t, "")
	g.start()
	g.nudge()
	g.board.set(func(b *fakeBoard) { b.offline = true })
	for i := 1; i <= 5; i++ {
		g.clock.Advance(2 * time.Second)
		g.nudge()
		if i == 2 && g.r.Latest().ControllerConnected {
			t.Fatal("still connected after 2 failed ticks")
		}
	}
	g.board.mu.Lock()
	resets, discovers := g.board.resets, g.board.discover
	g.board.mu.Unlock()
	if resets != 1 || discovers != 1 {
		t.Fatalf("resets=%d discovers=%d", resets, discovers)
	}
	logs := g.logs.String()
	for _, want := range []string{
		"ev-zero[ERR]: lost communication with EO board (2 consecutive errors)\n",
		"ev-zero[WRN]: attempting SC16IS7xx bridge reset after 5 errors\n",
	} {
		if !strings.Contains(logs, want) {
			t.Fatalf("missing %q:\n%s", want, logs)
		}
	}
	if s := g.r.Latest(); s.RS485Errors != 15 {
		t.Fatalf("rs485 errors %d", s.RS485Errors)
	}
	g.board.set(func(b *fakeBoard) { b.offline = false })
	g.nudge()
	g.board.mu.Lock()
	discovers = g.board.discover
	g.board.mu.Unlock()
	if discovers != 2 || !g.r.Latest().ControllerConnected {
		t.Fatalf("no re-discovery after reset (%d)", discovers)
	}
	// A failing reset is logged, not fatal.
	g.board.set(func(b *fakeBoard) { b.offline = true; b.resetErr = errors.New("gpio") })
	for i := 0; i < 5; i++ {
		g.nudge()
	}
	if firstRun(t) && !strings.Contains(g.logs.String(), "bridge reset failed: gpio") {
		t.Fatalf("logs:\n%s", g.logs)
	}
}

func TestRunnerManualResetDebounce(t *testing.T) {
	g := newRig(t, "")
	g.start()
	g.nudge()
	g.do(model.ResetBridge{})
	g.do(model.ResetBridge{})
	g.clock.Advance(4 * time.Second)
	g.do(model.ResetBridge{})
	g.board.mu.Lock()
	n, disc := g.board.resets, g.board.discover
	g.board.mu.Unlock()
	if n != 1 || disc != 2 {
		t.Fatalf("resets=%d discovers=%d", n, disc)
	}
	if !strings.Contains(g.logs.String(), "ev-zero[INF]: manual bridge reset requested\n") {
		t.Fatalf("logs:\n%s", g.logs)
	}
	g.clock.Advance(time.Second)
	g.board.set(func(b *fakeBoard) { b.resetErr = errors.New("gpio") })
	if err := g.r.Do(context.Background(), model.ResetBridge{}); err == nil {
		t.Fatal("failed reset reported success")
	}
	g.board.mu.Lock()
	n = g.board.resets
	g.board.mu.Unlock()
	if n != 2 {
		t.Fatalf("resets=%d", n)
	}
}

func TestRunnerEchoChecks(t *testing.T) {
	g := newRig(t, "")
	g.start()
	g.do(model.SetMode{Mode: model.ModeOn})
	g.clock.Advance(16 * time.Second)

	// Board-side cap: accepted, logged once.
	g.board.set(func(b *fakeBoard) { b.capTo = 0x10B; b.state = 12 })
	g.nudge()
	g.nudge()
	if c := strings.Count(g.logs.String(), "ev-zero[WRN]: board capped duty to 0x10B (~16.0 A) < requested 0x215\n"); c != 1 {
		t.Fatalf("cap logged %d times:\n%s", c, g.logs)
	}
	if s := g.r.Latest(); !s.Applied || s.HubDutyLimit != 0x10B {
		t.Fatalf("cap not accepted: %+v", s)
	}

	// Echo above the request: one re-poll, then the tick fails.
	high := uint16(0x3E8)
	g.board.set(func(b *fakeBoard) { b.capTo = 0; b.echo = &high })
	before := len(g.board.polls())
	g.nudge()
	if n := len(g.board.polls()) - before; n != 2 {
		t.Fatalf("polls for unconfirmed duty: %d", n)
	}
	if firstRun(t) && !strings.Contains(g.logs.String(), "ev-zero[ERR]: duty NOT confirmed: board reports 0x3E8, sent 0x215\n") {
		t.Fatalf("logs:\n%s", g.logs)
	}
	g.nudge()
	if g.r.Latest().ControllerConnected {
		t.Fatal("two unconfirmed ticks must count as comms loss")
	}
}

func TestRunnerMainsFaultRetick(t *testing.T) {
	g := newRig(t, "")
	g.start()
	g.do(model.SetMode{Mode: model.ModeOn})
	g.clock.Advance(16 * time.Second)
	g.board.set(func(b *fakeBoard) { b.state = 12 })
	g.nudge()
	g.board.set(func(b *fakeBoard) { b.state = 4 })
	before := len(g.board.polls())
	g.nudge()
	p := g.board.polls()[before:]
	if len(p) != 2 || p[0] != 0x215 || p[1] != 0 {
		t.Fatalf("polls after fault: %#x", p)
	}
	if !strings.Contains(g.logs.String(), "ev-zero[ERR]: EO reported mains fault (state=4); halting charge\n") {
		t.Fatalf("logs:\n%s", g.logs)
	}
}

func TestRunnerTimerUsesLocalTime(t *testing.T) {
	// 23:30 UTC is 00:30 at UTC+1, inside a 00:30–01:00 window.
	g := newRig(t, "mode=Timer\nt1_enabled=1\nt1_start=30\nt1_end=60\nrandom_start_delay=0\n",
		func(o *Options) { o.Location = time.FixedZone("UTC+1", 3600) })
	g.clock.t = time.Date(2026, 11, 27, 23, 30, 0, 0, time.UTC)
	g.r.core.started = g.clock.t
	g.start()
	g.clock.Advance(16 * time.Second)
	g.nudge()
	if d := g.board.lastDuty(); d != 0x215 {
		t.Fatalf("duty %#x", d)
	}
	// Losing adjtimex sync keeps clock trust (SPEC §8.1.1), so the timer carries on.
	g.host.unsynced.Store(true)
	g.host.advanceBoot(10 * time.Hour)
	g.clock.Advance(15 * time.Second)
	g.nudge()
	if d := g.board.lastDuty(); d != 0x215 || !g.r.Latest().ClockTrusted {
		t.Fatalf("trust lost with sync: %#x", d)
	}
	// Leaving the window is a timer-driven stop.
	g.clock.Advance(30 * time.Minute)
	g.nudge()
	if d := g.board.lastDuty(); d != 0 {
		t.Fatalf("charging outside the window: %#x", d)
	}
}

// clockRecord returns the clock_sync_boottime_s value in the state file, or "".
func (g *rig) clockRecord() string {
	b, _ := g.readState()
	for line := range strings.Lines(string(b)) {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "clock_sync_boottime_s="); ok {
			if !strings.Contains(string(b), "clock_sync_boot_id="+testBootID+"\n") {
				g.t.Fatalf("boot ID missing:\n%s", b)
			}
			return v
		}
	}
	return ""
}

// timerOutside is a Timer-mode state file whose only window (10:00–11:00) is outside t0's 00:00.
const timerOutside = "mode=Timer\nt1_enabled=1\nt1_start=600\nt1_end=660\nrandom_start_delay=0\n"

func TestRunnerClockTrustSurvivesRestart(t *testing.T) {
	rec := "clock_sync_boot_id=" + testBootID + "\nclock_sync_boottime_s=1000\n"
	g := newRig(t, timerOutside+rec)
	g.host.unsynced.Store(true)
	g.host.boottime.Store(int64(1000*time.Second + 6*24*time.Hour))
	g.start()
	g.clock.Advance(16 * time.Second)
	g.nudge()
	s := g.r.Latest()
	if !s.ClockTrusted || !s.ClockSyncKnown || s.ClockSyncAge != 6*24*time.Hour || g.board.lastDuty() != 0 {
		t.Fatalf("restart within the window: trusted=%v age=%v duty=%#x", s.ClockTrusted, s.ClockSyncAge, g.board.lastDuty())
	}
	if !strings.Contains(g.logs.String(), "ev-zero[INF]: clock trusted: last NTP sync 144h0m0s ago") {
		t.Fatalf("logs:\n%s", g.logs)
	}
	// Just under 7 days still trusted; at 7 days the clock fails open, logged once.
	g.host.advanceBoot(24*time.Hour - time.Second)
	g.nudge()
	if !g.r.Latest().ClockTrusted {
		t.Fatal("trust lost before 7 days")
	}
	g.host.advanceBoot(time.Second)
	for range 3 {
		g.clock.Advance(16 * time.Second)
		g.nudge()
	}
	if s := g.r.Latest(); s.ClockTrusted || g.board.lastDuty() != 0x215 {
		t.Fatalf("after 7 days: trusted=%v duty=%#x", s.ClockTrusted, g.board.lastDuty())
	}
	if n := strings.Count(g.logs.String(), "ev-zero[WRN]: clock not trusted: trust expired, no NTP sync for 7 days (wall "); n != 1 {
		t.Fatalf("%d expiry warnings:\n%s", n, g.logs)
	}
}

func TestRunnerClockRecordFromOtherBootIgnored(t *testing.T) {
	g := newRig(t, timerOutside+"clock_sync_boot_id=00000000-0000-4000-8000-000000000000\nclock_sync_boottime_s=1000\n")
	g.host.unsynced.Store(true)
	g.host.boottime.Store(int64(2000 * time.Second))
	g.start()
	g.clock.Advance(16 * time.Second)
	g.nudge()
	if s := g.r.Latest(); s.ClockTrusted || s.ClockSyncKnown || g.board.lastDuty() != 0x215 {
		t.Fatalf("other boot's record used: trusted=%v duty=%#x", s.ClockTrusted, g.board.lastDuty())
	}
	if !strings.Contains(g.logs.String(), ", boottime 33m20s); Timer mode charges regardless of its windows\n") {
		t.Fatalf("logs:\n%s", g.logs)
	}
	g.stop()
	if b, _ := g.readState(); strings.Contains(string(b), "clock_sync") {
		t.Fatalf("stale record kept:\n%s", b)
	}
}

func TestRunnerBootGrace(t *testing.T) {
	g := newRig(t, timerOutside)
	g.host.unsynced.Store(true)
	g.host.boottime.Store(int64(20 * time.Second))
	g.start()
	g.clock.Advance(16 * time.Second)
	g.nudge()
	if g.board.lastDuty() != 0 || g.r.Latest().ClockTrusted {
		t.Fatal("charging within the boot grace")
	}
	g.host.boottime.Store(int64(config.ClockUntrustedGrace - time.Nanosecond))
	g.nudge()
	if g.board.lastDuty() != 0 {
		t.Fatal("charging just before the grace ends")
	}
	g.host.boottime.Store(int64(config.ClockUntrustedGrace))
	g.nudge()
	if g.board.lastDuty() != 0x215 {
		t.Fatal("no fail-open after the grace")
	}
	// NTP arrives: trusted again, outside the window, so the charge stops after the hold-off.
	g.host.unsynced.Store(false)
	g.clock.Advance(15 * time.Second)
	g.nudge()
	if s := g.r.Latest(); !s.ClockTrusted || g.board.lastDuty() != 0 || s.ClockSyncAge != 0 {
		t.Fatalf("trusted again: %+v duty=%#x", s, g.board.lastDuty())
	}
	logs := g.logs.String()
	for _, want := range []string{
		"ev-zero[INF]: clock not trusted: no NTP sync on this boot yet",
		"ev-zero[WRN]: clock not trusted: no NTP sync seen on this boot after 5 min of uptime",
		"ev-zero[INF]: clock trusted: last NTP sync 0s ago",
	} {
		if strings.Count(logs, want) != 1 {
			t.Fatalf("want %q once in:\n%s", want, logs)
		}
	}
}

func TestRunnerClockRecordPersistence(t *testing.T) {
	g := newRig(t, "")
	g.host.boottime.Store(int64(100 * time.Second))
	g.start()
	g.nudge()
	if got := g.clockRecord(); got != "100" {
		t.Fatalf("first sync on this boot not saved at once: %q", got)
	}
	g.host.advanceBoot(config.ClockPersistEvery - time.Second)
	g.nudge()
	if got := g.clockRecord(); got != "100" {
		t.Fatalf("rewritten within the interval: %q", got)
	}
	g.host.advanceBoot(time.Second)
	g.nudge()
	if got := g.clockRecord(); got != "3700" {
		t.Fatalf("not rewritten after the interval: %q", got)
	}
	// While unsynced the record stands still, so nothing is written.
	g.host.unsynced.Store(true)
	g.host.advanceBoot(3 * config.ClockPersistEvery)
	g.nudge()
	if got := g.clockRecord(); got != "3700" {
		t.Fatalf("written while unsynced: %q", got)
	}
	// Sync again: due at once, as the record is over an hour newer than the file.
	g.host.unsynced.Store(false)
	g.host.advanceBoot(time.Minute)
	g.nudge()
	if got := g.clockRecord(); got != "14560" {
		t.Fatalf("resync: %q", got)
	}
	g.host.advanceBoot(10 * time.Minute)
	g.nudge()
	if got := g.clockRecord(); got != "14560" {
		t.Fatalf("rewritten within the interval: %q", got)
	}
	// Any other save carries the newest record; so does shutdown.
	g.do(model.SetRandomStartDelay{On: false})
	if got := g.clockRecord(); got != "15160" {
		t.Fatalf("config save: %q", got)
	}
	g.host.advanceBoot(time.Minute)
	g.nudge()
	g.stop()
	if got := g.clockRecord(); got != "15220" {
		t.Fatalf("shutdown save: %q", got)
	}
}

func TestRunnerNoBoottime(t *testing.T) {
	g := newRig(t, timerOutside)
	g.host.unsynced.Store(true)
	g.host.noBoottime.Store(true)
	g.start()
	for range 3 {
		g.clock.Advance(16 * time.Second)
		g.nudge()
	}
	if s := g.r.Latest(); s.ClockTrusted || s.ClockSyncKnown || g.board.lastDuty() != 0 {
		t.Fatalf("without boottime: trusted=%v duty=%#x", s.ClockTrusted, g.board.lastDuty())
	}
	if n := strings.Count(g.logs.String(), "ev-zero[WRN]: CLOCK_BOOTTIME unavailable"); n != 1 {
		t.Fatalf("%d warnings:\n%s", n, g.logs)
	}
	// Trust then follows adjtimex directly.
	g.host.unsynced.Store(false)
	g.nudge()
	if !g.r.Latest().ClockTrusted {
		t.Fatal("synced but not trusted")
	}
}

func TestRunnerNoBootID(t *testing.T) {
	g := newRig(t, "", func(o *Options) { o.SysInfo.(*fakeHost).noBootID = true })
	if !strings.Contains(g.logs.String(), "ev-zero[WRN]: cannot read boot_id") {
		t.Fatalf("logs:\n%s", g.logs)
	}
	g.start()
	g.nudge()
	g.stop()
	if !g.r.Latest().ClockTrusted {
		t.Fatal("in-memory trust needs no boot ID")
	}
	if b, _ := g.readState(); strings.Contains(string(b), "clock_sync") {
		t.Fatalf("record written without a boot ID:\n%s", b)
	}
}

func TestRunnerPeriodicTicksAndSysinfo(t *testing.T) {
	g := newRig(t, "", func(o *Options) { o.TickInterval = time.Millisecond })
	g.clock.step = time.Second // each tick reads the clock once: ~1 s per tick
	g.start()
	deadline := time.Now().Add(5 * time.Second)
	for g.ticks.Load() < 50 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	g.stop()
	ticks, temps := int(g.ticks.Load()), int(g.host.tempCalls.Load())
	if ticks < 50 {
		t.Fatalf("only %d ticks", ticks)
	}
	// One sample per 10 s of clock: about one per 10 ticks.
	if temps < ticks/12 || temps > ticks/8+2 {
		t.Fatalf("%d sysinfo samples for %d ticks", temps, ticks)
	}
}

func TestRunnerSubscribeLatestValue(t *testing.T) {
	g := newRig(t, "")
	ch, cancel := g.r.Subscribe()
	g.start()
	<-ch
	g.do(model.SetTimerStart{Index: 0, Minute: 1})
	g.do(model.SetTimerStart{Index: 0, Minute: 2})
	g.do(model.SetTimerStart{Index: 0, Minute: 3})
	s := <-ch // a slow reader sees only the newest
	if s.Settings.Timers[0].Start != 3 {
		t.Fatalf("got start %d", s.Settings.Timers[0].Start)
	}
	select {
	case s := <-ch:
		t.Fatalf("stale snapshot queued: %+v", s.Settings.Timers[0])
	default:
	}
	cancel()
	cancel()
	if _, ok := <-ch; ok {
		t.Fatal("channel open after cancel")
	}
	g.nudge() // publishing with no subscribers is fine
}

func TestRunnerConcurrentClients(t *testing.T) {
	g := newRig(t, "")
	g.start()
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ch, cancel := g.r.Subscribe()
			defer cancel()
			for j := 0; j < 20; j++ {
				if err := g.r.Do(context.Background(), model.SetTimerEnd{Index: j % 2, Minute: uint16(j)}); err != nil {
					t.Error(err)
					return
				}
				_ = g.r.Latest()
				select {
				case <-ch:
				default:
				}
			}
		}()
	}
	wg.Wait()
}

func TestRunnerPanicRecovered(t *testing.T) {
	g := newRig(t, "")
	g.start()
	g.nudge()
	g.host.panicNow.Store(true)
	if err := g.r.Do(context.Background(), model.SetMode{Mode: model.ModeOn}); !errors.Is(err, ErrStopped) {
		t.Fatalf("Do during panic: %v", err)
	}
	select {
	case err := <-g.errc:
		g.cancel = nil
		if !errors.Is(err, ErrPanic) {
			t.Fatalf("Run: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after panic")
	}
	logs := g.logs.String()
	if !strings.Contains(logs, "ev-zero[ERR]: controller panic: boom") || !strings.Contains(logs, "charge stopped (board confirmed duty 0)") {
		t.Fatalf("logs:\n%s", logs)
	}
	if g.board.lastDuty() != 0 {
		t.Fatal("no duty 0 after panic")
	}
}

func TestRunnerNoPersistence(t *testing.T) {
	r, err := New(Options{Transport: newBoard(), SysInfo: &fakeHost{}, TickInterval: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error)
	go func() { done <- r.Run(ctx, nil) }()
	if err := r.Do(context.Background(), model.SetMode{Mode: model.ModeTimer}); err != nil {
		t.Fatal(err)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestProbe(t *testing.T) {
	b := newBoard()
	addr, rec, err := Probe(context.Background(), b)
	if err != nil || addr != testAddr || rec.Len != 76 || rec.HubDutyLimit != 0 || b.lastDuty() != 0 {
		t.Fatalf("Probe = %q %+v %v", addr, rec, err)
	}
	b.offline = true
	if _, _, err := Probe(context.Background(), b); !errors.Is(err, backend.ErrTimeout) {
		t.Fatalf("offline Probe: %v", err)
	}
	b.offline = false
	b.recLen = 31
	if _, rec, err := Probe(context.Background(), b); err != nil || rec.Extended() {
		t.Fatalf("short Probe: %+v %v", rec, err)
	}
}

func TestStopCharge(t *testing.T) {
	b := newBoard()
	if err := StopCharge(context.Background(), b); err != nil || b.lastDuty() != 0 {
		t.Fatalf("StopCharge: %v", err)
	}
	echo := uint16(0x215)
	b.echo = &echo
	if err := StopCharge(context.Background(), b); !errors.Is(err, ErrDutyNotConfirmed) {
		t.Fatalf("unconfirmed: %v", err)
	}
	if n := len(b.polls()); n != 3 {
		t.Fatalf("polls %d (want 1 + 1 + re-poll)", n)
	}
	b.offline = true
	if err := StopCharge(context.Background(), b); !errors.Is(err, backend.ErrTimeout) {
		t.Fatalf("offline: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	b.offline = false
	if err := StopCharge(ctx, b); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled: %v", err)
	}
}

func TestPollConfirmedCancelDuringRetry(t *testing.T) {
	b := newBoard()
	echo := uint16(0x100)
	b.echo = &echo
	ctx, cancel := context.WithTimeout(context.Background(), config.DutyConfirmRetry/5)
	defer cancel()
	if _, err := pollConfirmed(ctx, b, testAddr, 0); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v", err)
	}
	if _, err := pollConfirmed(context.Background(), b, "bad addr!", 0); !errors.Is(err, eoproto.ErrAddr) {
		t.Fatalf("bad addr: %v", err)
	}
}

func TestRunnerSaveFailureIsLogged(t *testing.T) {
	g := newRig(t, "", func(o *Options) { o.StatePath = filepath.Join(t.TempDir(), "missing", "state") })
	g.start()
	g.do(model.SetMode{Mode: model.ModeTimer}) // the command still succeeds
	if g.r.Latest().Settings.Mode != model.ModeTimer {
		t.Fatal("mode not applied")
	}
	g.r.saver.waitWritten()
	if firstRun(t) && !strings.Contains(g.logs.String(), "ev-zero[ERR]: failed to save state to ") {
		t.Fatalf("logs:\n%s", g.logs)
	}
}

// A save stuck on a slow SD card must not hold up commands or ticks (SPEC §8.6); only the newest
// pending state is written once the card catches up.
func TestRunnerSlowSaveDoesNotBlockCommands(t *testing.T) {
	g := newRig(t, "")
	release := make(chan struct{})
	var writes atomic.Int32
	g.r.saver.write = func(path string, f state.File) error {
		if writes.Add(1) == 1 {
			<-release
		}
		return state.Save(path, f)
	}
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	g.start()
	t.Cleanup(unblock) // runs before the rig's stop, so a failure cannot hang the shutdown save
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	for _, m := range []model.Mode{model.ModeOff, model.ModeOn, model.ModeTimer, model.ModeOff, model.ModeTimer} {
		if err := g.r.Do(ctx, model.SetMode{Mode: m}); err != nil {
			t.Fatalf("Do(%v) while a save is stuck: %v", m, err)
		}
	}
	if g.r.Latest().Settings.Mode != model.ModeTimer {
		t.Fatal("mode not applied")
	}
	unblock()
	b, _ := g.readState()
	if !strings.Contains(string(b), "mode=Timer\n") {
		t.Fatalf("newest state not written:\n%s", b)
	}
	if n := writes.Load(); n > 3 {
		t.Fatalf("%d writes: superseded states were not dropped", n)
	}
}

// A failed background save leaves the state dirty, so shutdown writes it.
func TestRunnerFailedBackgroundSaveRetriedAtShutdown(t *testing.T) {
	g := newRig(t, "")
	var failing atomic.Bool
	failing.Store(true)
	g.r.saver.write = func(path string, f state.File) error {
		if failing.Load() {
			return errors.New("injected write failure")
		}
		return state.Save(path, f)
	}
	g.start()
	g.do(model.SetMode{Mode: model.ModeTimer})
	g.r.saver.waitWritten()
	if _, err := os.Stat(g.path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("state file written despite the failures: %v", err)
	}
	failing.Store(false)
	if err := g.stop(); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(g.path)
	if !strings.Contains(string(b), "mode=Timer\n") {
		t.Fatalf("mode not saved at shutdown after failed background writes:\n%s", b)
	}
}

// --- reboot from Home Assistant (SPEC §8.8) ---

// fakeRebooter records requests; onRequest runs on the Runner goroutine inside Request.
type fakeRebooter struct {
	mu                sync.Mutex
	err               error
	requests, cancels int
	onRequest         func()
}

func (f *fakeRebooter) Request() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests++
	if f.onRequest != nil {
		f.onRequest()
	}
	return f.err
}

func (f *fakeRebooter) Cancel() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cancels++
	return nil
}

func (f *fakeRebooter) counts() (requests, cancels int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests, f.cancels
}

func withRebooter(rb Rebooter) rigOpt { return func(o *Options) { o.Rebooter = rb } }

const haClient = "Home Assistant 192.0.2.10"

// charging starts the rig in mode On, charging at 0x215, with the system up for 10 min.
func (g *rig) charging() {
	g.t.Helper()
	g.host.advanceBoot(10 * time.Minute)
	g.start()
	g.do(model.SetMode{Mode: model.ModeOn})
	g.board.set(func(b *fakeBoard) { b.state, b.p1 = 12, 312 })
	g.clock.Advance(16 * time.Second)
	g.nudge()
	g.clock.Advance(2 * time.Second)
	g.nudge()
	if d := g.board.lastDuty(); d != 0x215 {
		g.t.Fatalf("not charging: duty %#x", d)
	}
}

func TestRunnerRebootOrder(t *testing.T) {
	rb := &fakeRebooter{}
	g := newRig(t, "", withRebooter(rb))
	g.charging()
	before := len(g.board.polls())
	var dutyAtRequest uint16 = 0xFFFF
	var pollsAtRequest int
	var savedAtRequest, confirmedLogged bool
	rb.onRequest = func() {
		// Strict order (SPEC §8.8 steps 3-5): duty-0 tick sent and its outcome logged, then the
		// state saved, then the request.
		dutyAtRequest, pollsAtRequest = g.board.lastDuty(), len(g.board.polls())
		f, _, err := state.Load(g.path)
		savedAtRequest = err == nil && !g.r.core.Dirty() &&
			f.Settings.EnergyTotalKWh > 0 &&
			math.Abs(f.Settings.EnergyTotalKWh-g.r.core.Settings().EnergyTotalKWh) < 1e-6
		confirmedLogged = strings.Contains(g.logs.String(), "ev-zero[INF]: charge stopped for reboot (board confirmed duty 0)\n")
	}
	g.clock.Advance(2 * time.Second)
	g.do(model.Reboot{From: haClient})
	if n, _ := rb.counts(); n != 1 {
		t.Fatalf("%d requests", n)
	}
	if dutyAtRequest != 0 || pollsAtRequest <= before || !savedAtRequest || !confirmedLogged {
		t.Fatalf("at request: duty %#x, polls %d (before %d), saved %v, logged %v\n%s",
			dutyAtRequest, pollsAtRequest, before, savedAtRequest, confirmedLogged, g.logs)
	}
	logs := g.logs.String()
	warn := "ev-zero[WRN]: reboot requested by " + haClient + " (mode=On, charging=yes): stopping the charge and rebooting\n"
	if i, j := strings.Index(logs, warn), strings.Index(logs, "reboot requested from the system"); i < 0 || j < i {
		t.Fatalf("logs:\n%s", logs)
	}

	// Repeats are ignored while the request is pending, and the hold keeps duty 0.
	g.clock.Advance(2 * time.Second)
	g.do(model.Reboot{From: haClient})
	g.nudge()
	if n, _ := rb.counts(); n != 1 || g.board.lastDuty() != 0 {
		t.Fatalf("repeat: %d requests, duty %#x", n, g.board.lastDuty())
	}
	if !strings.Contains(g.logs.String(), "ev-zero[INF]: reboot already requested; ignoring repeat press from "+haClient+"\n") {
		t.Fatalf("logs:\n%s", g.logs)
	}
	if err := g.stop(); err != nil {
		t.Fatal(err)
	}
	if d := g.board.lastDuty(); d != 0 {
		t.Fatalf("final duty %#x", d)
	}
	if _, c := rb.counts(); c != 0 {
		t.Fatal("request withdrawn on a clean shutdown")
	}
}

func TestRunnerRebootRequestFails(t *testing.T) {
	rb := &fakeRebooter{err: errors.New("read-only file system")}
	g := newRig(t, "", withRebooter(rb))
	g.charging()
	if err := g.r.Do(context.Background(), model.Reboot{From: haClient}); err == nil || !strings.Contains(err.Error(), "read-only") {
		t.Fatalf("Do: %v", err)
	}
	if !strings.Contains(g.logs.String(), "ev-zero[ERR]: reboot request failed: read-only file system\n") {
		t.Fatalf("logs:\n%s", g.logs)
	}
	// The hold is lifted at once: mode On resumes on the next tick, and a retry is allowed.
	g.nudge()
	if d := g.board.lastDuty(); d != 0x215 {
		t.Fatalf("duty %#x after a failed request", d)
	}
	g.r.Do(context.Background(), model.Reboot{From: haClient})
	if n, _ := rb.counts(); n != 2 {
		t.Fatalf("%d requests", n)
	}
}

func TestRunnerRebootTimeout(t *testing.T) {
	rb := &fakeRebooter{}
	g := newRig(t, "", withRebooter(rb))
	g.charging()
	g.do(model.Reboot{From: haClient})
	g.clock.Advance(config.RebootTimeout - time.Second)
	g.nudge()
	if _, c := rb.counts(); c != 0 || g.board.lastDuty() != 0 {
		t.Fatalf("before the timeout: %d cancels, duty %#x", c, g.board.lastDuty())
	}
	g.clock.Advance(2 * time.Second)
	g.nudge()
	if _, c := rb.counts(); c != 1 {
		t.Fatalf("%d cancels", c)
	}
	if !strings.Contains(g.logs.String(), "ev-zero[ERR]: reboot did not happen within 1m0s; is ev-zero-reboot.path enabled? (see docs/install.md)\n") {
		t.Fatalf("logs:\n%s", g.logs)
	}
	if d := g.board.lastDuty(); d != 0x215 {
		t.Fatalf("duty %#x after the timeout", d)
	}
	g.do(model.Reboot{From: haClient})
	if n, _ := rb.counts(); n != 2 {
		t.Fatalf("%d requests after the timeout", n)
	}
}

// A clean reboot that is merely slow must not resume charging: once shutdown has begun, the
// timeout never lifts the hold.
func TestRunnerRebootTimeoutNotAfterShutdown(t *testing.T) {
	rb := &fakeRebooter{}
	g := newRig(t, "", withRebooter(rb))
	g.charging()
	g.do(model.Reboot{From: haClient})
	g.clock.Advance(2 * config.RebootTimeout)
	if err := g.stop(); err != nil {
		t.Fatal(err)
	}
	// A tick racing the cancellation (the ticker and ctx.Done ready together) runs with ctx done.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	g.r.tickOnce(ctx, nil)
	if _, c := rb.counts(); c != 0 || !g.r.core.Held() {
		t.Fatalf("timeout ran during shutdown: %d cancels, held %v", c, g.r.core.Held())
	}
	if strings.Contains(g.logs.String(), "reboot did not happen") {
		t.Fatalf("logs:\n%s", g.logs)
	}
	if d := g.board.lastDuty(); d != 0 {
		t.Fatalf("duty %#x", d)
	}
	// A request armed when shutdown has already begun is dropped, not turned into a reboot.
	g.r.rebootArmed = true
	if err := g.r.requestReboot(ctx); !errors.Is(err, ErrStopped) {
		t.Fatalf("requestReboot during shutdown: %v", err)
	}
	if n, _ := rb.counts(); n != 1 {
		t.Fatalf("%d requests", n)
	}
}

func TestRunnerRebootRefused(t *testing.T) {
	rb := &fakeRebooter{}
	g := newRig(t, "", withRebooter(rb))
	g.host.advanceBoot(config.RebootMinUptime - 10*time.Second)
	g.start()
	g.nudge()
	if err := g.r.Do(context.Background(), model.Reboot{From: haClient}); !errors.Is(err, ErrRebootRefused) {
		t.Fatalf("Do: %v", err)
	}
	if n, _ := rb.counts(); n != 0 || g.r.core.Held() {
		t.Fatalf("refused press: %d requests, held %v", n, g.r.core.Held())
	}
	if !strings.Contains(g.logs.String(), "ev-zero[INF]: reboot refused: system booted 4m50s ago (minimum 5m0s)\n") {
		t.Fatalf("logs:\n%s", g.logs)
	}
	g.host.advanceBoot(10 * time.Second)
	g.do(model.Reboot{From: haClient})
	if n, _ := rb.counts(); n != 1 {
		t.Fatalf("%d requests at 5 min of uptime", n)
	}
}

func TestRunnerRebootUnavailable(t *testing.T) {
	g := newRig(t, "")
	g.host.advanceBoot(time.Hour)
	g.start()
	if err := g.r.Do(context.Background(), model.Reboot{From: haClient}); !errors.Is(err, ErrRebootUnavailable) {
		t.Fatalf("Do: %v", err)
	}
	if g.r.core.Held() {
		t.Fatal("hold set without a rebooter")
	}
}

func TestRunnerRebootBoardOffline(t *testing.T) {
	rb := &fakeRebooter{}
	g := newRig(t, "", withRebooter(rb))
	g.charging()
	g.board.set(func(b *fakeBoard) { b.offline = true })
	g.do(model.Reboot{From: haClient})
	if n, _ := rb.counts(); n != 1 {
		t.Fatalf("%d requests", n)
	}
	if !strings.Contains(g.logs.String(), "ev-zero[WRN]: could not confirm duty 0 before reboot; rebooting anyway (shutdown and stop-charge repeat it)\n") {
		t.Fatalf("logs:\n%s", g.logs)
	}
}

func TestRunnerWallHook(t *testing.T) {
	const file = "mode=Timer\nt1_enabled=1\nt1_start=180\nt1_end=240\nrandom_start_delay=0\n"
	duty := func(wall func(time.Time) time.Time) uint16 {
		g := newRig(t, file, func(o *Options) { o.Wall = wall })
		g.start()
		g.clock.Advance(16 * time.Second)
		g.nudge()
		g.clock.Advance(2 * time.Second)
		g.nudge()
		return g.board.lastDuty()
	}
	if d := duty(func(now time.Time) time.Time { return now.Add(3 * time.Hour) }); d != 0x215 {
		t.Errorf("with the hook: duty %#x", d)
	}
	if d := duty(nil); d != 0 {
		t.Errorf("without the hook: duty %#x", d)
	}
}

func TestF1_5_SmartSurvivesRestart(t *testing.T) {
	w1 := model.Window{Start: t0.Unix() + 36000, End: t0.Unix() + 39600}
	w2 := model.Window{Start: t0.Unix() + 43200, End: t0.Unix() + 46800}
	g := newRig(t, "mode=Smart\ndispatch="+w1.String()+"\n")
	g.start()
	g.nudge()
	if s := g.r.Latest().Settings; s.Mode != model.ModeSmart || s.Dispatches.N != 1 || s.Dispatches.W[0] != w1 {
		t.Fatalf("settings after start: %+v", s)
	}
	l2, err := model.NewDispatchList([]model.Window{w2})
	if err != nil {
		t.Fatal(err)
	}
	g.do(model.SetDispatches{List: l2})
	if err := g.stop(); err != nil {
		t.Fatal(err)
	}
	g2 := newRig(t, "", func(o *Options) { o.StatePath = g.path })
	g2.path = g.path
	g2.start()
	g2.nudge()
	if s := g2.r.Latest().Settings; s.Mode != model.ModeSmart || s.Dispatches != l2 {
		t.Fatalf("settings after restart: %+v", s)
	}
}

func TestF1_6_SmartAfterBoot(t *testing.T) {
	w := model.Window{Start: t0.Unix() - 3600, End: t0.Unix() + 3600}
	g := newRig(t, "mode=Smart\ndispatch="+w.String()+"\n")
	g.host.unsynced.Store(true)
	g.board.set(func(b *fakeBoard) { b.state = 10 })
	g.start()
	g.nudge()
	if d := g.board.lastDuty(); d != 0 {
		t.Fatalf("host unsynced, just booted: duty %#x", d)
	}
	g.host.advanceBoot(5 * time.Minute)
	g.clock.Advance(16 * time.Second)
	g.nudge()
	g.clock.Advance(2 * time.Second)
	g.nudge()
	if d := g.board.lastDuty(); d != 0x215 {
		t.Fatalf("after the boot grace: duty %#x", d)
	}
	g.host.unsynced.Store(false)
	g.clock.Advance(2 * time.Second)
	g.nudge()
	if d := g.board.lastDuty(); d != 0x215 || !g.r.Latest().ClockTrusted {
		t.Fatalf("synced, in the window: duty %#x, trusted %v", d, g.r.Latest().ClockTrusted)
	}
	g.clock.Advance(2 * time.Hour)
	g.host.advanceBoot(2 * time.Hour)
	g.nudge()
	if d := g.board.lastDuty(); d != 0 {
		t.Fatalf("after the window: duty %#x", d)
	}
}

func TestF1_11_ListSavedOnlyOnChange(t *testing.T) {
	g := newRig(t, "mode=Smart\n")
	var writes atomic.Int32
	g.r.saver.write = func(path string, f state.File) error {
		writes.Add(1)
		return state.Save(path, f)
	}
	g.start()
	g.nudge()
	g.r.saver.waitWritten()
	base := writes.Load()
	count := func() int32 { g.r.saver.waitWritten(); return writes.Load() - base }
	l, err := model.NewDispatchList([]model.Window{{Start: t0.Unix() + 600, End: t0.Unix() + 1200}})
	if err != nil {
		t.Fatal(err)
	}
	g.do(model.SetDispatches{List: l})
	if n := count(); n != 1 {
		t.Fatalf("%d writes for a new list", n)
	}
	g.do(model.SetDispatches{List: l})
	if n := count(); n != 1 {
		t.Fatalf("%d writes after the same list again", n)
	}
	for i := 0; i < 10; i++ {
		g.clock.Advance(2 * time.Second)
		g.nudge()
	}
	if n := count(); n != 1 {
		t.Fatalf("%d writes over 10 nudges", n)
	}
	g.clock.Advance(time.Hour) // the window ends: a tick prunes it
	g.nudge()
	if g.r.Latest().Settings.Dispatches.N != 0 {
		t.Fatal("window not pruned")
	}
	if n := count(); n != 1 {
		t.Fatalf("%d writes when a tick pruned a window", n)
	}
}

func TestF1_14_BoostDoesNotSurviveRestart(t *testing.T) {
	g := newRig(t, "mode=Timer\n")
	g.start()
	g.do(model.SetBoost{On: true})
	if !g.r.Latest().Boost {
		t.Fatal("Boost not on")
	}
	if err := g.stop(); err != nil {
		t.Fatal(err)
	}
	g2 := newRig(t, "", func(o *Options) { o.StatePath = g.path })
	g2.path = g.path
	g2.start()
	g2.nudge()
	if g2.r.Latest().Boost {
		t.Error("Boost survived the restart")
	}
	b, err := g2.readState()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "boost") {
		t.Errorf("state file mentions boost:\n%s", b)
	}
}

func TestF2_1_TariffSurvivesRestart(t *testing.T) {
	g := newRig(t, "")
	g.start()
	g.nudge()
	g.do(model.SetRate{Peak: true, Value: 0.3})
	g.do(model.SetRate{Value: 0.07})
	g.do(model.SetOffPeakStart{Minute: 1380})
	g.do(model.SetOffPeakEnd{Minute: 300})
	g.do(model.SetCurrency{Code: "EUR"})
	g.do(model.SetSixHourRule{On: true})
	want := g.r.Latest().Settings.Tariff
	if !want.Priced() || want.Currency != "EUR" || !want.SixHourRule || want.OffPeakStart != 1380 {
		t.Fatalf("tariff before stop: %+v", want)
	}
	if err := g.stop(); err != nil {
		t.Fatal(err)
	}
	g2 := newRig(t, "", func(o *Options) { o.StatePath = g.path })
	g2.path = g.path
	g2.start()
	g2.nudge()
	if got := g2.r.Latest().Settings.Tariff; got != want {
		t.Fatalf("after restart: %+v, want %+v", got, want)
	}
}

// chargeFor sets the fake board to charging at 0x215 (as charging does) and then advances the fake
// clock 20 s and ticks, for d.
func (g *rig) chargeFor(d time.Duration) {
	g.t.Helper()
	g.board.set(func(b *fakeBoard) { b.state, b.p1 = 12, 312 })
	for end := g.clock.Now().Add(d); g.clock.Now().Before(end); {
		g.clock.Advance(20 * time.Second)
		g.step()
	}
}

// step is one tick, then a wait for the writer goroutine. On the charger a tick is 2 s, so a save
// has reached the disk long before the next half-hour ends. A test moves the fake clock half an hour
// in microseconds: without the wait, a slow disk lets the next block's save replace one that is
// still queued, and two blocks then reach the log in one append instead of two.
func (g *rig) step() {
	g.t.Helper()
	g.nudge()
	if g.r.saver != nil {
		g.r.saver.waitWritten()
	}
}

// restartRig stops g and returns a new started rig on the same state file, with the fake clock
// moved on by gap and the system up for 10 min, in mode On.
func restartRig(t *testing.T, g *rig, gap time.Duration) *rig {
	t.Helper()
	if err := g.stop(); err != nil {
		t.Fatal(err)
	}
	g2 := newRig(t, "", func(o *Options) { o.StatePath = g.path })
	g2.path = g.path
	g2.clock.Advance(g.clock.Now().Sub(t0) + gap)
	g2.host.advanceBoot(10 * time.Minute)
	g2.start()
	g2.nudge()
	return g2
}

func TestF2_9_OpenBlockSurvivesRestart(t *testing.T) {
	g := newRig(t, "")
	g.charging()
	g.chargeFor(10 * time.Minute)
	before := g.r.Latest().Cost.Open
	if before.Start != t0.Unix() || before.KWh <= 0 {
		t.Fatalf("open block before the stop: %+v", before)
	}
	g2 := restartRig(t, g, 10*time.Second)
	got := g2.r.Latest().Cost.Open
	if got.Start != before.Start || math.Abs(got.KWh-before.KWh) > 1e-6 {
		t.Fatalf("after restart: %+v, want %+v", got, before)
	}
	g2.do(model.SetMode{Mode: model.ModeOn})
	g2.chargeFor(25 * time.Minute) // past the end of the block
	cs := g2.r.Latest().Cost
	if cs.LastStart != before.Start {
		t.Fatalf("LastStart %d, want %d", cs.LastStart, before.Start)
	}
	if cs.OffPeakKWh+cs.PeakKWh < before.KWh {
		t.Errorf("totals %+v lost the open block of %v kWh", cs, before.KWh)
	}
	rise := g2.r.Latest().Settings.EnergyTotalKWh
	if math.Abs(cs.OffPeakKWh+cs.PeakKWh+cs.Open.KWh+cs.UntimedKWh-rise) > 1e-6 {
		t.Errorf("sum %+v, total %v", cs, rise)
	}
}

func TestF2_10_SavedStateAgrees(t *testing.T) {
	g := newRig(t, "")
	g.charging()
	g.chargeFor(70 * time.Minute)
	for i := 0; i < 2; i++ {
		g = restartRig(t, g, 40*time.Second)
		g.do(model.SetMode{Mode: model.ModeOn})
		g.chargeFor(70 * time.Minute)
	}
	if err := g.stop(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(g.path)
	if err != nil {
		t.Fatal(err)
	}
	f, warns := state.Parse(raw)
	for _, w := range warns {
		if !strings.Contains(w, state.PowerLossWarning) { // mode On is saved while charging
			t.Fatalf("warning %q", w)
		}
	}
	sum := f.Cost.OffPeakKWh + f.Cost.PeakKWh + f.Cost.Open.KWh + f.Cost.UntimedKWh
	if f.Settings.EnergyTotalKWh <= 0 || math.Abs(sum-f.Settings.EnergyTotalKWh) > 1e-5 {
		t.Errorf("parts %v, total %v\n%s", sum, f.Settings.EnergyTotalKWh, raw)
	}
}

// ---- half-hour log (SPEC §8.10.4) ----

// logPath is the half-hour log beside the rig's state file.
func (g *rig) logPath() string { return filepath.Join(filepath.Dir(g.path), config.BlockLogFileName) }

// logLines returns the lines of the half-hour log once the writer goroutine has finished.
func (g *rig) logLines() []string {
	g.t.Helper()
	g.r.saver.waitWritten()
	b, err := os.ReadFile(g.logPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		g.t.Fatal(err)
	}
	return strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
}

// countAppends wraps appendLog with a counter; call it before start.
func (g *rig) countAppends(fail func(n int32) bool) *atomic.Int32 {
	var n atomic.Int32
	g.r.saver.appendLog = func(path string, es []model.LogEntry) error {
		if k := n.Add(1); fail != nil && fail(k) {
			return errors.New("injected append failure")
		}
		return state.AppendBlockLog(path, es)
	}
	return &n
}

// idleFor ticks a rig with no car for d.
func (g *rig) idleFor(d time.Duration) {
	g.t.Helper()
	g.board.set(func(b *fakeBoard) { b.state, b.p1 = 6, 0 })
	for end := g.clock.Now().Add(d); g.clock.Now().Before(end); {
		g.clock.Advance(20 * time.Second)
		g.step()
	}
}

func TestF2_9_OneLogWritePerBlock(t *testing.T) {
	g := newRig(t, "")
	appends := g.countAppends(nil)
	var writes atomic.Int32
	g.r.saver.write = func(path string, f state.File) error {
		writes.Add(1)
		return state.Save(path, f)
	}
	g.host.advanceBoot(10 * time.Minute)
	g.start()
	g.do(model.SetMode{Mode: model.ModeOn})
	g.idleFor(2 * time.Hour)
	if n := appends.Load(); n != 0 || len(g.logLines()) != 0 {
		t.Fatalf("%d appends in two idle hours", n)
	}
	// 65 minutes of charging from 10 past the hour.
	g.clock.Advance(10*time.Minute - time.Duration(g.clock.Now().Sub(t0)%time.Hour))
	g.r.saver.waitWritten()
	base := writes.Load()
	g.chargeFor(65 * time.Minute)
	lines := g.logLines()
	if n := appends.Load(); n != 2 {
		t.Fatalf("%d appends, want 2", n)
	}
	if len(lines) != 3 || !strings.HasPrefix(lines[0], "#") {
		t.Fatalf("log: %q", lines)
	}
	var prev string
	for _, l := range lines[1:] {
		if len(strings.Fields(l)) != 7 || l <= prev {
			t.Errorf("line %q (after %q)", l, prev)
		}
		prev = l
	}
	if w := writes.Load() - base; w < 2 || w > 2+5 {
		t.Errorf("%d state writes for two blocks and the 15-minute saves", w)
	}
}

func TestF2_9_LogWriteFailsThenRecovers(t *testing.T) {
	g := newRig(t, "")
	appends := g.countAppends(func(n int32) bool { return n == 1 })
	var writes atomic.Int32
	g.r.saver.write = func(path string, f state.File) error {
		writes.Add(1)
		return state.Save(path, f)
	}
	g.charging()
	g.chargeFor(31 * time.Minute) // the 00:00 block closes, its append fails
	b, _ := g.readState()
	if !strings.Contains(string(b), "\nunlogged=") || g.r.Latest().Unlogged != 1 || appends.Load() != 1 {
		t.Fatalf("after the failed append: unlogged %d, appends %d\n%s", g.r.Latest().Unlogged, appends.Load(), b)
	}
	base := writes.Load()
	for i := 0; i < 10; i++ {
		g.clock.Advance(20 * time.Second)
		g.nudge()
	}
	g.r.saver.waitWritten()
	if n := writes.Load() - base; n != 0 {
		t.Fatalf("%d state writes caused by the failed append", n)
	}
	g.chargeFor(30 * time.Minute) // the next block closes: both entries are appended
	lines := g.logLines()
	if len(lines) != 3 || appends.Load() < 2 || lines[1] >= lines[2] {
		t.Fatalf("log %q after %d appends", lines, appends.Load())
	}
	if err := g.stop(); err != nil {
		t.Fatal(err)
	}
	b, _ = os.ReadFile(g.path)
	if strings.Contains(string(b), "unlogged=") {
		t.Errorf("the final state file still lists entries:\n%s", b)
	}
}

func TestF2_9_PowerCutBetweenStateAndLog(t *testing.T) {
	g := newRig(t, "")
	g.countAppends(func(int32) bool { return true }) // the power fails before the log is written
	g.charging()
	g.chargeFor(31 * time.Minute)
	b, _ := g.readState()
	want, _ := state.Parse(b)
	if len(want.Unlogged) != 1 {
		t.Fatalf("state file:\n%s", b)
	}
	g2 := newRig(t, string(b))
	appends := g2.countAppends(nil)
	g2.host.advanceBoot(10 * time.Minute)
	g2.start()
	g2.nudge()
	lines := g2.logLines()
	if appends.Load() != 1 || len(lines) != 2 || lines[1] != state.FormatLogEntry(want.Unlogged[0]) {
		t.Fatalf("appends %d, log %q", appends.Load(), lines)
	}
	cs := g2.r.Latest().Cost
	if cs.OffPeakKWh != want.Cost.OffPeakKWh || cs.PeakKWh != want.Cost.PeakKWh {
		t.Errorf("totals %+v, file %+v", cs, want.Cost)
	}
	g2.nudge()
	g2.nudge()
	if appends.Load() != 1 {
		t.Errorf("%d appends after more ticks", appends.Load())
	}
}

func TestF2_9_LogAlreadyHasEntry(t *testing.T) {
	line := state.FormatLogEntry(model.LogEntry{Start: t0.Unix(), KWh: 1.5, OffPeak: true})
	dir := t.TempDir()
	path := filepath.Join(dir, "state")
	if err := os.WriteFile(path, []byte("version=1\nmode=Off\nunlogged="+line+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	logFile := "# ev-zero half-hour log v1: start kwh band rate cost flags confirmed\n" + line + "\n"
	if err := os.WriteFile(filepath.Join(dir, config.BlockLogFileName), []byte(logFile), 0o600); err != nil {
		t.Fatal(err)
	}
	g := newRig(t, "", func(o *Options) { o.StatePath = path })
	g.path = path
	appends := g.countAppends(nil)
	g.start()
	g.nudge()
	g.nudge()
	g.r.saver.waitWritten()
	if appends.Load() != 0 || g.r.Latest().Unlogged != 0 {
		t.Errorf("appends %d, unlogged %d", appends.Load(), g.r.Latest().Unlogged)
	}
	if b, _ := os.ReadFile(g.logPath()); string(b) != logFile {
		t.Errorf("the log changed: %q", b)
	}
}

func TestF2_9_PowerCutMidBlock(t *testing.T) {
	g := newRig(t, "")
	g.charging()
	g.chargeFor(80 * time.Minute) // 20 minutes into the 01:00 block, after the 15-minute save
	g.r.saver.waitWritten()
	stateBytes, err := os.ReadFile(g.path)
	if err != nil {
		t.Fatal(err)
	}
	logBytes, err := os.ReadFile(g.logPath())
	if err != nil {
		t.Fatal(err)
	}
	want, warns := state.Parse(stateBytes)
	for _, w := range warns {
		if !strings.Contains(w, state.PowerLossWarning) {
			t.Fatalf("warning %q", w)
		}
	}
	if want.Cost.Open.Start != t0.Add(time.Hour).Unix() || want.Cost.Open.KWh <= 0 {
		t.Fatalf("open block in the saved state: %+v", want.Cost.Open)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "state")
	if err := os.WriteFile(path, stateBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, config.BlockLogFileName), logBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	g2 := newRig(t, "", func(o *Options) { o.StatePath = path })
	g2.path = path
	cs := g2.r.Latest().Cost
	if cs.Open != want.Cost.Open || cs.OffPeakKWh+cs.PeakKWh < want.Cost.OffPeakKWh+want.Cost.PeakKWh {
		t.Errorf("restored %+v, saved %+v", cs, want.Cost)
	}
	if b, _ := os.ReadFile(g2.logPath()); string(b) != string(logBytes) {
		t.Errorf("the log changed")
	}
	if info, _ := state.ScanBlockLog(g2.logPath()); info.Entries != 2 {
		t.Errorf("log entries %+v", info)
	}
}

func TestF2_11_RecordsWithNoClient(t *testing.T) {
	g := newRig(t, "")
	g.charging()
	g.do(model.SetRate{Peak: true, Value: 0.30})
	g.do(model.SetRate{Value: 0.07})
	g.chargeFor(35 * time.Minute)
	lines := g.logLines()
	if len(lines) != 2 {
		t.Fatalf("log %q", lines)
	}
	e, err := state.ParseLogEntry(lines[1])
	if err != nil || !e.Priced || e.Cost <= 0 || e.KWh <= 0 {
		t.Fatalf("entry %+v %v", e, err)
	}
	if cs := g.r.Latest().Cost; cs.OffPeakCost+cs.PeakCost != e.Cost {
		t.Errorf("totals %+v, entry %+v", cs, e)
	}
}

// ---- retention sweep (SPEC §8.10.4) ----

// waitSwept blocks until every sweep requested so far has run.
func (s *saver) waitSwept() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for s.swept < s.sweeps {
		s.cond.Wait()
	}
}

// seededRig makes a rig whose state directory already holds a state file and a half-hour log.
func seededRig(t *testing.T, stateText string, entries []model.LogEntry) *rig {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "state")
	if err := os.WriteFile(path, []byte(stateText), 0o600); err != nil {
		t.Fatal(err)
	}
	if len(entries) > 0 {
		if err := state.AppendBlockLog(filepath.Join(dir, config.BlockLogFileName), entries); err != nil {
			t.Fatal(err)
		}
	}
	g := newRig(t, "", func(o *Options) { o.StatePath = path })
	g.path = path
	return g
}

// writeAll appends each block once: it leaves out what the log already holds, a failed append is not
// a failed save, and a failed state write appends nothing (SPEC §8.10.4).
func TestF2_9_WriteAllAppendsEachEntryOnce(t *testing.T) {
	s := newSaver(filepath.Join(t.TempDir(), "state"), 0)
	var writeErr, appendErr error
	var appended [][]int64
	s.write = func(string, state.File) error { return writeErr }
	s.appendLog = func(_ string, es []model.LogEntry) error {
		var starts []int64
		for _, e := range es {
			starts = append(starts, e.Start)
		}
		appended = append(appended, starts)
		return appendErr
	}
	s.lastLogged, s.logEntries = 3600, 2
	f := state.File{Unlogged: []model.LogEntry{{Start: 3600}, {Start: 5400}, {Start: 7200}}}
	if err := s.writeAll(f); err != nil {
		t.Fatal(err)
	}
	if len(appended) != 1 || !slices.Equal(appended[0], []int64{5400, 7200}) {
		t.Fatalf("appended %v, want one append of 5400 and 7200", appended)
	}
	if last, n := s.logState(); last != 7200 || n != 4 {
		t.Errorf("log state %d, %d", last, n)
	}
	// The same file again: everything is in the log.
	if err := s.writeAll(f); err != nil || len(appended) != 1 {
		t.Errorf("second write: %v, appends %v", err, appended)
	}
	// A failed append is not a failed save, and the entry is not taken as logged.
	appendErr = errors.New("disk full")
	f.Unlogged = append(f.Unlogged, model.LogEntry{Start: 9000})
	if err := s.writeAll(f); err != nil {
		t.Errorf("a failed append was returned as a failed save: %v", err)
	}
	if last, n := s.logState(); last != 7200 || n != 4 || len(appended) != 2 {
		t.Errorf("after the failed append: log state %d, %d, appends %v", last, n, appended)
	}
	// A failed state write is returned, and nothing is appended.
	writeErr, appendErr = errors.New("read-only"), nil
	if err := s.writeAll(f); err == nil || len(appended) != 2 {
		t.Errorf("failed state write: %v, appends %v", err, appended)
	}
}

func TestF2_10_SweepFromRunner(t *testing.T) {
	now := t0
	old := now.AddDate(0, -7, 0).Truncate(time.Hour)
	recent := now.AddDate(0, 0, -7)
	// Five and a half months old: inside the 6 months that are kept.
	mid := now.AddDate(0, -5, -15).Truncate(time.Hour)
	g := seededRig(t, "version=1\nmode=Off\n", []model.LogEntry{
		{Start: old.Unix(), KWh: 1, OffPeak: true}, {Start: mid.Unix(), KWh: 1.5, OffPeak: true},
		{Start: recent.Unix(), KWh: 2, OffPeak: true}})
	var calls atomic.Int32
	g.r.saver.sweepLog = func(p string, c, cc, f int64) (state.SweepResult, error) {
		calls.Add(1)
		return state.SweepBlockLog(p, c, cc, f)
	}
	before := g.r.Latest().Cost
	g.host.advanceBoot(10 * time.Minute)
	g.start()
	g.nudge()
	g.r.saver.waitSwept()
	g.nudge()
	if lines := g.logLines(); len(lines) != 3 || !strings.HasPrefix(lines[1], mid.Format("2006-01-02T15:04:05Z")) ||
		!strings.HasPrefix(lines[2], recent.Format("2006-01-02T15:04:05Z")) {
		t.Fatalf("log after the sweep: %q", lines)
	}
	if !strings.Contains(g.logs.String(), "half-hour log: removed 1 entries older than 6 months, 0 confirmed entries older than 3 months, 0 dated in the future and 0 unreadable lines") {
		t.Errorf("no INF line:\n%s", g.logs)
	}
	if s := g.r.Latest(); s.Cost != before || s.LogEntries != 2 {
		t.Errorf("cost %+v (was %+v), log entries %d", s.Cost, before, s.LogEntries)
	}
	g.clock.Advance(23 * time.Hour)
	g.nudge()
	g.r.saver.waitSwept()
	if n := calls.Load(); n != 1 {
		t.Fatalf("%d sweeps before 24 h", n)
	}
	g.clock.Advance(time.Hour + time.Minute)
	g.nudge()
	g.r.saver.waitSwept()
	if n := calls.Load(); n != 2 {
		t.Fatalf("%d sweeps after 24 h", n)
	}

	// An untrusted clock never sweeps.
	u := seededRig(t, "version=1\nmode=Off\n", nil)
	var ucalls atomic.Int32
	u.r.saver.sweepLog = func(p string, c, _, f int64) (state.SweepResult, error) {
		ucalls.Add(1)
		return state.SweepBlockLog(p, c, 0, f)
	}
	u.host.unsynced.Store(true)
	u.start()
	u.nudge()
	u.clock.Advance(48 * time.Hour)
	u.nudge()
	u.r.saver.waitSwept()
	if u.r.Latest().ClockTrusted || ucalls.Load() != 0 {
		t.Errorf("trusted %v, %d sweeps", u.r.Latest().ClockTrusted, ucalls.Load())
	}
}

func TestF2_10_SweepRemovesFutureEntries(t *testing.T) {
	yesterday := t0.Add(-24 * time.Hour)
	ahead := t0.Add(20 * time.Hour)
	far := t0.Add(72 * time.Hour)
	entries := []model.LogEntry{
		{Start: yesterday.Unix(), KWh: 1, OffPeak: true},
		{Start: ahead.Unix(), KWh: 1, OffPeak: true},
		{Start: far.Unix(), KWh: 1, OffPeak: true}}
	g := seededRig(t, fmt.Sprintf("version=1\nmode=On\ncost_last_block=%d\n", far.Unix()), entries)
	g.host.advanceBoot(10 * time.Minute)
	g.start()
	g.nudge()
	g.r.saver.waitSwept()
	lines := g.logLines()
	if len(lines) != 2 || !strings.HasPrefix(lines[1], yesterday.Format("2006-01-02T15:04:05Z")) {
		t.Fatalf("log after the sweep: %q", lines)
	}
	if n := strings.Count(g.logs.String(), "more than a day ahead"); n != 1 {
		t.Errorf("%d WRN lines", n)
	}
	g.clock.Advance(2 * time.Second)
	g.nudge()
	g.chargeFor(65 * time.Minute)
	lines = g.logLines()
	if len(lines) < 3 || !strings.HasPrefix(lines[1], yesterday.Format("2006-01-02T15:04:05Z")) {
		t.Fatalf("log after charging: %q", lines)
	}
	seen := map[string]bool{}
	for _, l := range lines[2:] {
		k := strings.Fields(l)[0]
		if seen[k] {
			t.Errorf("start %s appended twice", k)
		}
		seen[k] = true
	}
	g.nudge()
	if u := g.r.Latest().Unlogged; u != 0 {
		t.Errorf("%d unlogged", u)
	}
}

func TestF2_10_SweepDoesNotDelayReboot(t *testing.T) {
	// (a) A blocked sweep does not hold up waitWritten.
	g := newRig(t, "")
	entered, release := make(chan struct{}), make(chan struct{})
	var block atomic.Bool
	g.r.saver.sweepLog = func(string, int64, int64, int64) (state.SweepResult, error) {
		if block.Load() {
			close(entered)
			<-release
		}
		return state.SweepResult{}, nil
	}
	released := false
	rel := func() {
		if !released {
			released = true
			close(release)
		}
	}
	t.Cleanup(rel)
	g.host.advanceBoot(10 * time.Minute)
	g.start()
	// The first trusted tick asks for a sweep and may also save. Let both finish, so that nothing
	// is pending: a state write that is requested while a sweep runs does wait for it (SPEC §8.10.4),
	// and which of the two the writer takes first on that tick is a matter of scheduling.
	g.nudge()
	g.r.saver.waitWritten()
	g.r.saver.waitSwept()
	block.Store(true)
	g.r.saver.sweep(1, 0, 2)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the sweep did not start")
	}
	done := make(chan struct{})
	go func() { g.r.saver.waitWritten(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("waitWritten waited for the sweep")
	}
	rel()
	g.r.saver.waitSwept()

	// (b) A sweep that is still pending when the saver closes is not run.
	s := newSaver(filepath.Join(t.TempDir(), "state"), 0)
	var n atomic.Int32
	s.sweepLog = func(string, int64, int64, int64) (state.SweepResult, error) {
		n.Add(1)
		return state.SweepResult{}, nil
	}
	s.sweep(1, 0, 2)
	closed := make(chan struct{})
	go func() { s.close(); close(closed) }()
	for i := 0; ; i++ {
		s.mu.Lock()
		c := s.closed
		s.mu.Unlock()
		if c {
			break
		}
		if i > 5000 {
			t.Fatal("close did not start")
		}
		time.Sleep(time.Millisecond)
	}
	s.start()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("close did not return")
	}
	if n.Load() != 0 {
		t.Errorf("%d sweeps run at close", n.Load())
	}
}

func TestF2_9_NothingLoggedWhileSweepDue(t *testing.T) {
	s := newSaver(filepath.Join(t.TempDir(), "state"), 0)
	s.sweepLog = func(string, int64, int64, int64) (state.SweepResult, error) {
		return state.SweepResult{LastStart: 3000, Entries: 1}, nil
	}
	s.lastLogged, s.logEntries = 5000, 2
	if l, n := s.logState(); l != 5000 || n != 2 {
		t.Fatalf("before the sweep: %d, %d", l, n)
	}
	s.sweep(1, 0, 2)
	if l, n := s.logState(); l != 0 || n != 2 {
		t.Fatalf("sweep due: %d, %d", l, n)
	}
	s.start()
	s.waitSwept()
	if l, n := s.logState(); l != 3000 || n != 1 {
		t.Fatalf("after the sweep: %d, %d", l, n)
	}
	s.close()
}

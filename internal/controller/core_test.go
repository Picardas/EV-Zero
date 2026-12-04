// SPDX-License-Identifier: MIT

package controller

import (
	"errors"
	"math"
	"math/rand/v2"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Picardas/ev-zero/internal/config"
	"github.com/Picardas/ev-zero/internal/eoproto"
	"github.com/Picardas/ev-zero/internal/logx"
	"github.com/Picardas/ev-zero/internal/model"
)

var t0 = time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC)

// fixedSource makes the randomised delay predictable: 1 gives a 0 s delay, MaxUint64 gives 600 s.
// (0 would spin forever in the rejection loop of Int64N.)
type fixedSource uint64

func (f fixedSource) Uint64() uint64 { return uint64(f) }

// rec builds a full 76-char record in state st, echoing duty, with p1 in tenths of an amp.
func rec(st uint8, echo uint16, p1 uint16) eoproto.Record {
	return eoproto.Record{
		Len: 76, FirmwareVersion: 0x53, SwitchSetting: 0xF, ChargeDuty: echo, LiveVoltageRaw: 852,
		FrequencyHz: 50, ChargerState: st, HubDutyLimit: echo, MaxCurrentRaw: 0x215, WatchdogTime: 0xA60, P1x10: p1,
	}
}

type harness struct {
	t      *testing.T
	c      *Core
	now    time.Time
	minute int
	// clock inputs (SPEC §8.1.1)
	trusted, failOpen bool
	// board answers for the next tick; nil means "echo the duty in state st".
	st    uint8
	p1    uint16
	fail  bool
	reply func(duty uint16) PollResult
	logs  []LogLine
	// wall clock at t0; zero: no wall given.
	wall time.Time
	// entries is every closed block, in order (SPEC §8.10); noDrain leaves them in the core's queue.
	entries []model.LogEntry
	noDrain bool
}

func newHarness(t *testing.T, s model.Settings, src rand.Source) *harness {
	t.Helper()
	if src == nil {
		src = fixedSource(1)
	}
	return &harness{t: t, c: NewCore(s, t0, rand.New(src)), now: t0, trusted: true, st: 6, minute: -1}
}

func settings(mode model.Mode, delay bool, timers ...model.Timer) model.Settings {
	s := model.DefaultSettings()
	s.Mode = mode
	s.RandomStartDelay = delay
	copy(s.Timers[:], timers)
	return s
}

// tick runs Plan and Apply at h.now and returns the duty and outcome.
func (h *harness) tick() (uint16, Outcome) {
	in := Inputs{Now: h.now, Minute: h.minute, ClockTrusted: h.trusted, FailOpen: h.failOpen}
	if !h.wall.IsZero() {
		w := h.wall.Add(h.now.Sub(t0))
		h.minute = w.Hour()*60 + w.Minute()
		in.Minute, in.Wall = h.minute, w
	}
	duty := h.c.Plan(in)
	var res PollResult
	switch {
	case h.reply != nil:
		res = h.reply(duty)
	case h.fail:
		res = PollResult{Addr: "0000ABCD", Err: errors.New("reply timeout")}
	default:
		res = PollResult{Addr: "0000ABCD", Record: rec(h.st, duty, h.p1)}
	}
	out := h.c.Apply(h.now, res)
	h.logs = append(h.logs, h.c.TakeLogs()...)
	if _, q := h.c.Cost(); len(q) > 0 && !h.noDrain {
		h.entries = append(h.entries, q...)
		h.c.MarkLogged(q[len(q)-1].Start) // as the Runner does once the log has them
	}
	return duty, out
}

func (h *harness) advance(d time.Duration) { h.now = h.now.Add(d) }

// run ticks every 2 s for d and returns the duties sent.
func (h *harness) run(d time.Duration) []uint16 {
	var duties []uint16
	for end := h.now.Add(d); h.now.Before(end); h.advance(2 * time.Second) {
		duty, _ := h.tick()
		duties = append(duties, duty)
	}
	return duties
}

func (h *harness) hasLog(level logx.Level, substr string) bool {
	for _, l := range h.logs {
		if l.Level == level && strings.Contains(l.Msg, substr) {
			return true
		}
	}
	return false
}

func (h *harness) countLog(substr string) int {
	n := 0
	for _, l := range h.logs {
		if strings.Contains(l.Msg, substr) {
			n++
		}
	}
	return n
}

func (h *harness) do(cmd model.Command) {
	h.t.Helper()
	if _, err := h.c.Command(cmd); err != nil {
		h.t.Fatalf("Command(%T): %v", cmd, err)
	}
	h.logs = append(h.logs, h.c.TakeLogs()...)
}

// pastStartup runs the 15 s start-up hold-off.
func (h *harness) pastStartup() {
	h.run(16 * time.Second)
}

func TestTimerActive(t *testing.T) {
	hm := func(h, m int) int { return h*60 + m }
	cases := []struct {
		name string
		t    model.Timer
		m    int
		want bool
	}{
		{"normal before", tm(true, 30, 270), 29, false},
		{"normal start", tm(true, 30, 270), 30, true},
		{"normal inside", tm(true, 30, 270), 100, true},
		{"normal end exclusive", tm(true, 30, 270), 270, false},
		{"normal after", tm(true, 30, 270), 1439, false},
		{"midnight before start", tm(true, uint16(hm(23, 0)), uint16(hm(5, 30))), hm(22, 59), false},
		{"midnight at start", tm(true, uint16(hm(23, 0)), uint16(hm(5, 30))), hm(23, 0), true},
		{"midnight 23:59", tm(true, uint16(hm(23, 0)), uint16(hm(5, 30))), 1439, true},
		{"midnight 00:00", tm(true, uint16(hm(23, 0)), uint16(hm(5, 30))), 0, true},
		{"midnight before end", tm(true, uint16(hm(23, 0)), uint16(hm(5, 30))), hm(5, 29), true},
		{"midnight end exclusive", tm(true, uint16(hm(23, 0)), uint16(hm(5, 30))), hm(5, 30), false},
		{"midnight midday", tm(true, uint16(hm(23, 0)), uint16(hm(5, 30))), hm(12, 0), false},
		{"start==end never", tm(true, 540, 540), 540, false},
		{"start==end zero", tm(true, 0, 0), 0, false},
		{"disabled", tm(false, 30, 270), 100, false},
		{"disabled midnight", tm(false, 1380, 60), 0, false},
		{"unknown minute", tm(true, 0, 1439), -1, false},
		{"full day minus one", tm(true, 0, 1439), 1438, true},
	}
	for _, c := range cases {
		if got := TimerActive(c.t, c.m); got != c.want {
			t.Errorf("%s: TimerActive(%+v, %d) = %v", c.name, c.t, c.m, got)
		}
	}
}

func TestEchoAccepted(t *testing.T) {
	cases := []struct {
		sent, echo uint16
		want       bool
	}{
		{0, 0, true}, {0x215, 0x215, true}, {0x215, 0x10B, true}, {0x215, 0x064, true},
		{0x215, 0, false}, {0x215, 0x216, false}, {0, 0x215, false}, {0x10B, 0x3E8, false},
	}
	for _, c := range cases {
		if got := EchoAccepted(c.sent, c.echo); got != c.want {
			t.Errorf("EchoAccepted(%#x, %#x) = %v", c.sent, c.echo, got)
		}
	}
}

func TestTargetDuty(t *testing.T) {
	cases := []struct {
		raw   uint16
		known bool
		want  uint16
	}{
		{0, false, 0x215}, {0x10B, false, 0x215}, {0x215, true, 0x215}, {0x10B, true, 0x10B},
		{0x064, true, 0x064}, {0x063, true, 0x215}, {0x216, true, 0x215}, {0, true, 0x215}, {0xFFF, true, 0x215},
	}
	for _, c := range cases {
		if got := TargetDuty(c.raw, c.known); got != c.want {
			t.Errorf("TargetDuty(%#x, %v) = %#x", c.raw, c.known, got)
		}
	}
}

func TestTargetDutyFromRecord(t *testing.T) {
	h := newHarness(t, settings(model.ModeOn, false), nil)
	short := true
	maxRaw := uint16(0x10B)
	h.reply = func(duty uint16) PollResult {
		r := rec(10, duty, 0)
		r.MaxCurrentRaw = maxRaw
		if short {
			r.Len = 31
			r.MaxCurrentRaw, r.WatchdogTime, r.P1x10 = 0, 0, 0
		}
		return PollResult{Addr: "0000ABCD", Record: r}
	}
	h.pastStartup()
	if d, _ := h.tick(); d != 0x215 {
		t.Fatalf("before an extended record: %#x", d)
	}
	short = false
	h.tick()
	h.advance(2 * time.Second)
	if d, _ := h.tick(); d != 0x10B {
		t.Fatalf("hardware max 0x10B: %#x", d)
	}
	maxRaw = 0x050 // implausible: fall back
	h.tick()
	if d, _ := h.tick(); d != 0x215 {
		t.Fatalf("implausible max: %#x", d)
	}
}

func TestDesiredByModeAndClock(t *testing.T) {
	in := model.Timer{Enabled: true, Start: 60, End: 120}
	cases := []struct {
		mode              model.Mode
		trusted, failOpen bool
		minute            int
		want              bool
	}{
		{model.ModeOff, true, false, 90, false},
		{model.ModeOff, false, true, 90, false}, // Off never charges
		{model.ModeOn, false, false, 90, true},
		{model.ModeOn, false, true, 30, true},
		{model.ModeOn, true, false, -1, true},
		{model.ModeTimer, true, false, 90, true},
		{model.ModeTimer, true, false, 30, false},
		{model.ModeTimer, true, false, -1, false},
		{model.ModeTimer, true, true, 30, false},   // trusted wins over a stray FailOpen
		{model.ModeTimer, false, false, 90, false}, // untrusted within the boot grace
		{model.ModeTimer, false, true, 90, true},   // fail-open, inside a window
		{model.ModeTimer, false, true, 30, true},   // fail-open, outside every window
		{model.ModeTimer, false, true, -1, true},
	}
	for _, c := range cases {
		h := newHarness(t, settings(c.mode, false, model.Timer{}, in), nil)
		h.trusted, h.failOpen, h.minute = c.trusted, c.failOpen, c.minute
		h.pastStartup()
		h.advance(20 * time.Second)
		duty, _ := h.tick()
		s := h.c.Snapshot(h.now)
		if s.Desired != c.want || s.Applied != c.want || (duty != 0) != c.want || s.ClockTrusted != c.trusted {
			t.Errorf("%v trusted=%v failOpen=%v m=%d: desired=%v applied=%v duty=%#x",
				c.mode, c.trusted, c.failOpen, c.minute, s.Desired, s.Applied, duty)
		}
	}
}

func TestStartupHoldOff(t *testing.T) {
	for _, mode := range []model.Mode{model.ModeOn, model.ModeTimer} {
		h := newHarness(t, settings(mode, false, model.Timer{Enabled: true, Start: 0, End: 1439}), nil)
		h.minute = 10
		for _, at := range []time.Duration{0, 2 * time.Second, 14 * time.Second, 14999 * time.Millisecond} {
			h.now = t0.Add(at)
			if d, _ := h.tick(); d != 0 {
				t.Fatalf("%v: duty %#x at +%v", mode, d, at)
			}
			if !h.c.Snapshot(h.now).Desired {
				t.Fatalf("%v: desired false at +%v", mode, at)
			}
		}
		h.now = t0.Add(15 * time.Second)
		if d, _ := h.tick(); d != 0x215 {
			t.Fatalf("%v: duty %#x at +15s", mode, d)
		}
	}
}

func TestTimerHoldOff(t *testing.T) {
	h := newHarness(t, settings(model.ModeTimer, false, model.Timer{Enabled: true, Start: 100, End: 101}), nil)
	h.minute = 99
	h.pastStartup()
	h.minute = 100
	if d, _ := h.tick(); d != 0x215 { // first change: no previous change to hold off from
		t.Fatalf("window open: %#x", d)
	}
	start := h.now
	h.minute = 101 // window closes 4 s later: the stop waits for 15 s after the start
	h.advance(4 * time.Second)
	if d, _ := h.tick(); d != 0x215 {
		t.Fatalf("stop within hold-off: %#x", d)
	}
	h.now = start.Add(14 * time.Second)
	if d, _ := h.tick(); d != 0x215 {
		t.Fatalf("stop at 14 s: %#x", d)
	}
	h.now = start.Add(15 * time.Second)
	if d, _ := h.tick(); d != 0 {
		t.Fatalf("stop at 15 s: %#x", d)
	}
	stop := h.now
	h.minute = 100 // and a restart is held off too
	h.advance(2 * time.Second)
	if d, _ := h.tick(); d != 0 {
		t.Fatalf("restart within hold-off: %#x", d)
	}
	h.now = stop.Add(15 * time.Second)
	if d, _ := h.tick(); d != 0x215 {
		t.Fatalf("restart after hold-off: %#x", d)
	}

	// Mode Off is immediate, and On is not subject to the timer hold-off.
	h.advance(1 * time.Second)
	h.do(model.SetMode{Mode: model.ModeOff})
	if d, _ := h.tick(); d != 0 {
		t.Fatalf("Off not immediate: %#x", d)
	}
	h.advance(1 * time.Second)
	h.do(model.SetMode{Mode: model.ModeOn})
	if d, _ := h.tick(); d != 0x215 {
		t.Fatalf("On not immediate: %#x", d)
	}
	h.advance(1 * time.Second)
	h.do(model.SetMode{Mode: model.ModeOff})
	if d, _ := h.tick(); d != 0 {
		t.Fatalf("On->Off not immediate: %#x", d)
	}
}

func TestMainsFaultOverride(t *testing.T) {
	h := newHarness(t, settings(model.ModeOn, false), nil)
	h.st = 12
	h.pastStartup()
	if d, _ := h.tick(); d != 0x215 {
		t.Fatalf("charging: %#x", d)
	}
	for _, st := range []uint8{eoproto.StateMainsFault, eoproto.StateMainsFaultStart} {
		h.st = st
		h.advance(2 * time.Second)
		if _, out := h.tick(); !out.Retick {
			t.Fatalf("state %d: no retick", st)
		}
		if !h.hasLog(logx.Error, "EO reported mains fault (state="+strconv.Itoa(int(st))+"); halting charge") {
			t.Fatalf("state %d: no ERR: %v", st, h.logs)
		}
		if h.c.Snapshot(h.now).Applied {
			t.Fatal("applied after fault")
		}
		if d, _ := h.tick(); d != 0 {
			t.Fatalf("state %d: duty %#x after fault", st, d)
		}
		h.advance(2 * time.Second)
		if d, _ := h.tick(); d != 0 {
			t.Fatalf("state %d: duty %#x while fault persists", st, d)
		}
		h.st = 12 // fault clears: On resumes at once
		h.tick()
		h.advance(2 * time.Second)
		if d, _ := h.tick(); d != 0x215 {
			t.Fatalf("state %d: no resume: %#x", st, d)
		}
	}
	if n := h.countLog("mains fault"); n != 2 {
		t.Fatalf("fault logged %d times", n)
	}
}

func TestMainsFaultWithUnconfirmedDuty(t *testing.T) {
	// The mock fault reply echoes 0 to a non-zero request: the tick fails, but the halt is immediate.
	h := newHarness(t, settings(model.ModeOn, false), nil)
	h.st = 12
	h.pastStartup()
	h.reply = func(duty uint16) PollResult {
		r := rec(eoproto.StateMainsFault, 0, 0)
		if duty != 0 {
			return PollResult{Addr: "0000ABCD", Record: r, HaveRecord: true, Err: ErrDutyNotConfirmed}
		}
		return PollResult{Addr: "0000ABCD", Record: r}
	}
	if _, out := h.tick(); !out.Retick || h.c.Snapshot(h.now).Applied {
		t.Fatalf("no halt: %+v", out)
	}
	if d, _ := h.tick(); d != 0 {
		t.Fatalf("retick duty %#x", d)
	}
	if s := h.c.Snapshot(h.now); !s.ControllerConnected || s.ChargerState != 4 {
		t.Fatalf("snapshot %+v", s)
	}
}

func TestCommsLossAndResetCadence(t *testing.T) {
	h := newHarness(t, settings(model.ModeOn, false), nil)
	h.st = 12
	h.pastStartup()
	if d, _ := h.tick(); d != 0x215 {
		t.Fatal("not charging")
	}
	if !h.hasLog(logx.Info, "connected to EO board 0000ABCD (fw=0x53, len=76, wd_cur=0x000, wd_time=0xA60)") {
		t.Fatalf("connect log: %v", h.logs)
	}
	h.logs = nil
	h.fail = true
	var resets []int
	for i := 1; i <= 12; i++ {
		h.advance(2 * time.Second)
		duty, out := h.tick()
		if out.ResetBridge {
			resets = append(resets, i)
			if h.c.Addr() != "" {
				t.Fatal("address kept across reset")
			}
		}
		s := h.c.Snapshot(h.now)
		switch {
		case i == 1:
			// One failed tick is tolerated: still connected and still charging.
			if !s.ControllerConnected || !s.Applied || duty != 0x215 || !s.HasPhases {
				t.Fatalf("tick 1: %+v", s)
			}
		case i == 2:
			if s.ControllerConnected || s.Applied || s.HasPhases || s.HasExtended || s.VoltageV != 0 || s.BoardAddr != "" {
				t.Fatalf("tick 2: %+v", s)
			}
			if !h.hasLog(logx.Error, "lost communication with EO board (2 consecutive errors)") {
				t.Fatalf("no loss log: %v", h.logs)
			}
		default:
			if duty != 0 {
				t.Fatalf("tick %d: duty %#x while lost", i, duty)
			}
		}
	}
	if len(resets) != 2 || resets[0] != 5 || resets[1] != 10 {
		t.Fatalf("resets at %v", resets)
	}
	if !h.hasLog(logx.Warn, "attempting SC16IS7xx bridge reset after 5 errors") ||
		!h.hasLog(logx.Warn, "attempting SC16IS7xx bridge reset after 10 errors") {
		t.Fatalf("reset logs: %v", h.logs)
	}
	if h.countLog("lost communication") != 1 {
		t.Fatal("loss logged more than once")
	}
	// Reconnect: the forced 0 is sent first, then charging resumes (On has no hold-off).
	h.fail = false
	h.logs = nil
	h.advance(2 * time.Second)
	if d, _ := h.tick(); d != 0 {
		t.Fatalf("reconnect tick duty %#x", d)
	}
	if !h.hasLog(logx.Info, "connected to EO board") {
		t.Fatal("no reconnect log")
	}
	h.advance(2 * time.Second)
	if d, _ := h.tick(); d != 0x215 {
		t.Fatalf("resume duty %#x", d)
	}
}

func TestNeverConnectedHasNoLossLog(t *testing.T) {
	h := newHarness(t, settings(model.ModeOn, false), nil)
	h.fail = true
	h.run(20 * time.Second)
	if h.countLog("lost communication") != 0 || h.countLog("bridge reset") != 2 {
		t.Fatalf("logs: %v", h.logs)
	}
}

func TestCapLoggedOncePerChange(t *testing.T) {
	h := newHarness(t, settings(model.ModeOn, false), nil)
	echo := uint16(0x10B)
	h.reply = func(duty uint16) PollResult {
		e := duty
		if duty != 0 {
			e = echo
		}
		return PollResult{Addr: "0000ABCD", Record: rec(12, e, 160)}
	}
	h.pastStartup()
	h.run(10 * time.Second)
	if n := h.countLog("board capped duty to 0x10B (~16.0 A) < requested 0x215"); n != 1 {
		t.Fatalf("cap logged %d times: %v", n, h.logs)
	}
	echo = 0x0C8
	h.run(4 * time.Second)
	if n := h.countLog("board capped duty to 0x0C8 (~12.0 A) < requested 0x215"); n != 1 {
		t.Fatalf("second cap logged %d times", n)
	}
	echo = 0x215 // cap lifted, then re-imposed: logged again
	h.run(4 * time.Second)
	echo = 0x0C8
	h.run(4 * time.Second)
	if n := h.countLog("board capped duty to 0x0C8"); n != 2 {
		t.Fatalf("re-imposed cap logged %d times", n)
	}
	if !h.c.Snapshot(h.now).Applied {
		t.Fatal("cap must be accepted")
	}
}

func TestEnergyIntegration(t *testing.T) {
	h := newHarness(t, settings(model.ModeOn, false), nil)
	h.c.s.EnergyTotalKWh = 10
	h.st, h.p1 = 12, 312
	h.pastStartup()
	h.tick()
	before := h.c.Snapshot(h.now)
	h.advance(2 * time.Second)
	h.tick()
	after := h.c.Snapshot(h.now)
	wantKWh := eoproto.Voltage(852, 77.8) * 31.2 / 1000 * (2.0 / 3600)
	if d := after.TotalKWh - before.TotalKWh; math.Abs(d-wantKWh) > 1e-12 {
		t.Fatalf("2 s at %.1f W: +%v kWh, want %v", after.PowerW, d, wantKWh)
	}
	if math.Abs(after.PowerW-7311.876) > 0.01 || after.CurrentA != 31.2 {
		t.Fatalf("power %v current %v", after.PowerW, after.CurrentA)
	}
	if after.Settings.EnergyTotalKWh != after.TotalKWh || !h.c.Dirty() {
		t.Fatal("total not in settings or not dirty")
	}

	cases := []struct {
		name  string
		dt    time.Duration
		st    uint8
		p1    uint16
		short bool
		adds  bool
	}{
		{"dt 30 s", 30 * time.Second, 12, 312, false, true},
		{"dt over cap", 30*time.Second + time.Millisecond, 12, 312, false, false},
		{"dt 0", 0, 12, 312, false, false},
		{"charging-start counts", 2 * time.Second, 11, 312, false, true},
		{"not charging", 2 * time.Second, 14, 312, false, false},
		{"zero power", 2 * time.Second, 12, 0, false, false},
		{"record without phases", 2 * time.Second, 12, 312, true, false},
	}
	for _, c := range cases {
		h.reply = func(duty uint16) PollResult {
			r := rec(c.st, duty, c.p1)
			if c.short {
				r.Len = 66
			}
			return PollResult{Addr: "0000ABCD", Record: r}
		}
		h.advance(2 * time.Second)
		h.tick() // establish lastMeas in this state
		prev := h.c.Snapshot(h.now).TotalKWh
		h.advance(c.dt)
		h.tick()
		got := h.c.Snapshot(h.now).TotalKWh - prev
		if (got > 0) != c.adds {
			t.Errorf("%s: added %v", c.name, got)
		}
		if c.adds {
			want := eoproto.Voltage(852, 77.8) * float64(c.p1) / 10 / 1000 * c.dt.Hours()
			if math.Abs(got-want) > 1e-12 {
				t.Errorf("%s: added %v, want %v", c.name, got, want)
			}
		}
	}
}

func TestEnergyNotAfterOutageOver30s(t *testing.T) {
	h := newHarness(t, settings(model.ModeOn, false), nil)
	h.st, h.p1 = 12, 312
	h.pastStartup()
	h.tick()
	prev := h.c.Snapshot(h.now).TotalKWh
	h.fail = true
	h.run(32 * time.Second)
	h.fail = false
	h.tick()
	if got := h.c.Snapshot(h.now).TotalKWh; got != prev {
		t.Fatalf("energy across outage: %v -> %v", prev, got)
	}
}

func TestSessionResetOnVehicleEdge(t *testing.T) {
	h := newHarness(t, settings(model.ModeOn, false), nil)
	h.st, h.p1 = 12, 312
	h.pastStartup()
	h.run(10 * time.Second)
	s := h.c.Snapshot(h.now)
	if s.SessionKWh <= 0 || s.SessionKWh != s.TotalKWh {
		t.Fatalf("session %v total %v", s.SessionKWh, s.TotalKWh)
	}
	h.st = 14 // charge complete: still connected, session kept
	h.run(4 * time.Second)
	if h.c.Snapshot(h.now).SessionKWh != s.SessionKWh {
		t.Fatal("session changed while connected")
	}
	h.st = 6 // unplugged: session kept until the next plug-in
	h.run(4 * time.Second)
	if h.c.Snapshot(h.now).SessionKWh != s.SessionKWh {
		t.Fatal("session reset on unplug")
	}
	h.st = 10 // rising edge of vehicle_connected
	h.tick()
	s2 := h.c.Snapshot(h.now)
	if s2.SessionKWh != 0 || s2.TotalKWh != s.TotalKWh {
		t.Fatalf("after re-plug: session %v total %v", s2.SessionKWh, s2.TotalKWh)
	}
	// Disconnected: the energy totals stay valid.
	h.fail = true
	h.run(6 * time.Second)
	if s3 := h.c.Snapshot(h.now); s3.ControllerConnected || s3.TotalKWh != s.TotalKWh {
		t.Fatalf("totals while disconnected: %+v", s3)
	}
}

func TestSaveTriggers(t *testing.T) {
	h := newHarness(t, settings(model.ModeOn, false), nil)
	h.st, h.p1 = 12, 312
	saves := 0
	tickSave := func() {
		if _, out := h.tick(); out.Save {
			saves++
			h.c.MarkSaved(h.now)
		}
	}
	for end := t0.Add(16 * time.Second); h.now.Before(end); h.advance(2 * time.Second) {
		tickSave()
	}
	if saves != 0 {
		t.Fatal("saved before any change")
	}
	// Charging for 20 min: one periodic save at 15 min.
	for end := h.now.Add(20 * time.Minute); h.now.Before(end); h.advance(2 * time.Second) {
		tickSave()
	}
	if saves != 1 {
		t.Fatalf("periodic saves = %d", saves)
	}
	// Falling edge of charging_active saves at once.
	h.st = 14
	tickSave()
	if saves != 2 || h.c.Dirty() {
		t.Fatalf("falling-edge save missing (%d)", saves)
	}
	// Nothing changes afterwards: no more saves.
	for end := h.now.Add(40 * time.Minute); h.now.Before(end); h.advance(2 * time.Second) {
		tickSave()
	}
	if saves != 2 {
		t.Fatalf("saves while idle = %d", saves)
	}
}

func TestShutdown(t *testing.T) {
	h := newHarness(t, settings(model.ModeOn, false), nil)
	h.st = 12
	h.pastStartup()
	h.tick()
	h.c.Shutdown(h.now)
	if h.c.Snapshot(h.now).Applied || h.c.duty != 0 {
		t.Fatal("shutdown did not force 0")
	}
}

func TestRebootHold(t *testing.T) {
	h := newHarness(t, settings(model.ModeOn, false), nil)
	h.st = 12
	h.pastStartup()
	if d, _ := h.tick(); d != 0x215 {
		t.Fatalf("not charging before the hold: %#x", d)
	}
	if h.c.DutyZeroConfirmed() {
		t.Fatal("duty 0 confirmed while charging")
	}
	// The hold is an immediate override: duty 0 on the very next tick, with no hold-off.
	h.c.SetHold(true)
	if d, _ := h.tick(); d != 0 || h.c.Snapshot(h.now).Applied || !h.c.Held() {
		t.Fatalf("hold sent %#x", d)
	}
	if !h.c.DutyZeroConfirmed() {
		t.Fatal("echoed duty 0 not confirmed")
	}
	h.fail = true
	h.tick()
	if h.c.DutyZeroConfirmed() {
		t.Fatal("failed tick counted as confirmed")
	}
	h.fail = false
	// Mode On resumes on the next tick once the hold is lifted.
	h.c.SetHold(false)
	if d, _ := h.tick(); d != 0x215 {
		t.Fatalf("not resumed after the hold: %#x", d)
	}
}

func TestRebootHoldKeepsStartDelay(t *testing.T) {
	h := delayHarness(t, fixedSource(math.MaxUint64), true) // 600 s delay
	h.minute = winStart
	h.tick()
	h.c.SetHold(true)
	h.advance(60 * time.Second)
	h.tick()
	s := h.c.Snapshot(h.now)
	if !s.StartDelayPending || s.StartDelayRemaining != 540*time.Second {
		t.Fatalf("delay during hold: pending=%v remaining=%v", s.StartDelayPending, s.StartDelayRemaining)
	}
	h.c.SetHold(false)
	if d, _ := h.tick(); d != 0 {
		t.Fatalf("lifting the hold skipped the start delay: %#x", d)
	}
}

// --- randomised start delay (SPEC §8.2.1) ---

const winStart, winEnd = 100, 130

func delayHarness(t *testing.T, src rand.Source, delayOn bool) *harness {
	h := newHarness(t, settings(model.ModeTimer, delayOn, model.Timer{Enabled: true, Start: winStart, End: winEnd}), src)
	h.minute = winStart - 1
	h.pastStartup()
	h.advance(time.Minute)
	return h
}

func TestDelayBounds(t *testing.T) {
	for _, c := range []struct {
		src  rand.Source
		want time.Duration
	}{
		{fixedSource(1), 0},
		{fixedSource(math.MaxUint64), 600 * time.Second},
	} {
		h := delayHarness(t, c.src, true)
		h.minute = winStart
		h.tick()
		s := h.c.Snapshot(h.now)
		if c.want == 0 {
			if s.StartDelayPending || !s.Applied {
				t.Fatalf("0 s delay: %+v", s)
			}
			continue
		}
		if !s.StartDelayPending || s.StartDelayRemaining != c.want || s.Applied {
			t.Fatalf("600 s delay: pending=%v remaining=%v applied=%v", s.StartDelayPending, s.StartDelayRemaining, s.Applied)
		}
	}
	// Many seeds stay within [0, 600] s and are not all equal.
	seen := map[time.Duration]bool{}
	for seed := uint64(0); seed < 200; seed++ {
		h := delayHarness(t, rand.NewPCG(seed, seed^0x5555), true)
		h.minute = winStart
		h.tick()
		d := h.c.Snapshot(h.now).StartDelayRemaining
		if d < 0 || d > 600*time.Second {
			t.Fatalf("seed %d: delay %v", seed, d)
		}
		seen[d] = true
	}
	if len(seen) < 150 {
		t.Fatalf("delays not random: %d distinct", len(seen))
	}
}

func TestDelayAppliesToTimerStart(t *testing.T) {
	src := rand.NewPCG(7, 11)
	want := time.Duration(rand.New(rand.NewPCG(7, 11)).Int64N(int64(600*time.Second) + 1))
	h := delayHarness(t, src, true)
	h.minute = winStart
	start := h.now
	if d, _ := h.tick(); d != 0 {
		t.Fatal("started without delay")
	}
	if s := h.c.Snapshot(h.now); !s.StartDelayPending || s.StartDelayRemaining != want || !s.Desired {
		t.Fatalf("pending=%v remaining=%v want %v", s.StartDelayPending, s.StartDelayRemaining, want)
	}
	if !h.hasLog(logx.Info, "randomised start delay") {
		t.Fatal("no delay log")
	}
	h.now = start.Add(want / 2)
	if d, _ := h.tick(); d != 0 {
		t.Fatal("started mid-delay")
	}
	if r := h.c.Snapshot(h.now).StartDelayRemaining; r != want-want/2 {
		t.Fatalf("remaining %v", r)
	}
	h.now = start.Add(want)
	if d, _ := h.tick(); d != 0x215 {
		t.Fatalf("not started when the delay elapsed: %#x", d)
	}
	if s := h.c.Snapshot(h.now); s.StartDelayPending || s.StartDelayRemaining != 0 {
		t.Fatalf("still pending: %+v", s)
	}
}

func TestDelayPlusHoldOff(t *testing.T) {
	// A short delay still waits for the 15 s start-up hold-off.
	h := newHarness(t, settings(model.ModeTimer, true, model.Timer{Enabled: true, Start: 0, End: 1439}), fixedSource(1<<60)) // n/16: 37.5 s
	h.minute = 5
	h.tick()
	d := h.c.Snapshot(h.now).StartDelayRemaining
	if d < 30*time.Second || d > 40*time.Second {
		t.Fatalf("delay %v", d)
	}
	h.now = t0.Add(d - time.Millisecond)
	if duty, _ := h.tick(); duty != 0 {
		t.Fatal("early")
	}
	h.now = t0.Add(d)
	if duty, _ := h.tick(); duty != 0x215 {
		t.Fatal("late")
	}
	// And a zero delay right after start-up waits the hold-off.
	h = newHarness(t, settings(model.ModeTimer, true, model.Timer{Enabled: true, Start: 0, End: 1439}), fixedSource(1))
	h.minute = 5
	if duty := h.run(14 * time.Second); duty[len(duty)-1] != 0 {
		t.Fatal("hold-off ignored")
	}
}

func TestDelayNotForOnMode(t *testing.T) {
	h := newHarness(t, settings(model.ModeOn, true), fixedSource(math.MaxUint64))
	h.pastStartup()
	if d, _ := h.tick(); d != 0x215 || h.c.Snapshot(h.now).StartDelayPending {
		t.Fatal("On mode delayed")
	}
	// On -> Timer inside a window while charging: nothing is starting, so no delay.
	h.c.s.Timers[0] = model.Timer{Enabled: true, Start: 0, End: 1439}
	h.minute = 10
	h.do(model.SetMode{Mode: model.ModeTimer})
	if d, _ := h.tick(); d != 0x215 || h.c.Snapshot(h.now).StartDelayPending {
		t.Fatal("On -> Timer while charging was delayed")
	}
}

func TestDelayNotForStops(t *testing.T) {
	h := delayHarness(t, fixedSource(1), true)
	h.minute = winStart
	h.tick()
	h.advance(20 * time.Second)
	if d, _ := h.tick(); d != 0x215 {
		t.Fatal("not charging")
	}
	h.src(fixedSource(math.MaxUint64))
	h.minute = winEnd
	h.advance(20 * time.Second)
	if d, _ := h.tick(); d != 0 {
		t.Fatal("window end delayed")
	}
	if h.c.Snapshot(h.now).StartDelayPending {
		t.Fatal("stop drew a delay")
	}
}

// src swaps the core's random source.
func (h *harness) src(s rand.Source) { h.c.rng = rand.New(s) }

func TestDelayCancelledByWindowEnd(t *testing.T) {
	h := delayHarness(t, fixedSource(math.MaxUint64), true)
	h.minute = winStart
	h.tick()
	h.advance(time.Minute)
	h.minute = winEnd
	if d, _ := h.tick(); d != 0 || h.c.Snapshot(h.now).StartDelayPending {
		t.Fatal("not cancelled by window end")
	}
	if !h.hasLog(logx.Info, "randomised start delay cancelled") {
		t.Fatal("no cancel log")
	}
	// Even once the original delay would have expired, nothing starts.
	h.advance(15 * time.Minute)
	if d, _ := h.tick(); d != 0 {
		t.Fatal("started after cancel")
	}
}

func TestDelayCancelledByModeChange(t *testing.T) {
	h := delayHarness(t, fixedSource(math.MaxUint64), true)
	h.minute = winStart
	h.tick()
	h.do(model.SetMode{Mode: model.ModeOff})
	if h.c.Snapshot(h.now).StartDelayPending {
		t.Fatal("pending after mode change")
	}
	h.tick()
	// Back to Timer inside the window: a fresh draw.
	h.src(fixedSource(1 << 60))
	h.advance(time.Minute)
	h.do(model.SetMode{Mode: model.ModeTimer})
	h.tick()
	s := h.c.Snapshot(h.now)
	if !s.StartDelayPending || s.StartDelayRemaining == 600*time.Second {
		t.Fatalf("no fresh draw on Off -> Timer: %+v", s)
	}
	// On overrides a pending delay immediately.
	h.do(model.SetMode{Mode: model.ModeOn})
	if d, _ := h.tick(); d != 0x215 || h.c.Snapshot(h.now).StartDelayPending {
		t.Fatal("On did not override")
	}
}

func TestDelaySwitchOffMidDelay(t *testing.T) {
	h := delayHarness(t, fixedSource(math.MaxUint64), true)
	h.minute = winStart
	h.tick()
	h.advance(30 * time.Second)
	h.do(model.SetRandomStartDelay{On: false})
	if d, _ := h.tick(); d != 0x215 {
		t.Fatalf("switch off mid-delay: duty %#x", d)
	}
}

func TestDelayOffStartsAtWindow(t *testing.T) {
	h := delayHarness(t, fixedSource(math.MaxUint64), false)
	h.minute = winStart
	if d, _ := h.tick(); d != 0x215 || h.c.Snapshot(h.now).StartDelayPending {
		t.Fatal("delay off but delayed")
	}
}

func TestDelayNotRedrawnWithinWindow(t *testing.T) {
	h := delayHarness(t, fixedSource(1), true)
	h.minute = winStart
	h.tick()
	h.advance(20 * time.Second)
	h.tick()
	if !h.c.Snapshot(h.now).Applied {
		t.Fatal("not charging")
	}
	// Comms loss then recovery within the same window: no new delay.
	h.src(fixedSource(math.MaxUint64))
	h.fail = true
	h.run(6 * time.Second)
	h.fail = false
	h.run(20 * time.Second)
	s := h.c.Snapshot(h.now)
	if s.StartDelayPending || !s.Applied {
		t.Fatalf("resume after comms loss: %+v", s)
	}
	// A mains fault inside the window is resumed without a delay too.
	h.st = 4
	h.tick()
	h.st = 6
	h.run(20 * time.Second)
	if s := h.c.Snapshot(h.now); s.StartDelayPending || !s.Applied {
		t.Fatalf("resume after fault: %+v", s)
	}
}

func TestDelayOnClockTrust(t *testing.T) {
	h := delayHarness(t, fixedSource(math.MaxUint64), true)
	h.minute = winStart
	h.trusted = false
	h.tick()
	if s := h.c.Snapshot(h.now); s.Desired || s.StartDelayPending {
		t.Fatal("untrusted clock within the boot grace")
	}
	h.trusted = true
	h.tick()
	if s := h.c.Snapshot(h.now); !s.Desired || !s.StartDelayPending {
		t.Fatal("trust inside a window should draw a delay")
	}
}

// failOpenHarness is in Timer mode, past start-up, outside its window, with an untrusted clock
// still within the boot grace.
func failOpenHarness(t *testing.T, src rand.Source, delayOn bool) *harness {
	h := delayHarness(t, src, delayOn)
	h.minute = winEnd + 60
	h.trusted, h.failOpen = false, false
	h.tick()
	return h
}

func TestFailOpenStartIsNotDelayed(t *testing.T) {
	h := failOpenHarness(t, fixedSource(math.MaxUint64), true)
	if s := h.c.Snapshot(h.now); s.Desired || s.Applied {
		t.Fatal("charging within the boot grace")
	}
	h.failOpen = true
	if d, _ := h.tick(); d != 0x215 {
		t.Fatalf("fail-open start not at once at board maximum: %#x", d)
	}
	if s := h.c.Snapshot(h.now); !s.Desired || s.StartDelayPending || s.StartDelayRemaining != 0 {
		t.Fatalf("fail-open start: %+v", s)
	}
	if h.hasLog(logx.Info, "randomised start delay") {
		t.Fatal("delay drawn for a fail-open start")
	}
}

func TestTrustLostCancelsDelay(t *testing.T) {
	h := delayHarness(t, fixedSource(math.MaxUint64), true)
	h.minute, h.trusted = winStart, true
	h.tick()
	if !h.c.Snapshot(h.now).StartDelayPending {
		t.Fatal("window start should draw a delay")
	}
	h.advance(2 * time.Second)
	h.trusted, h.failOpen = false, true
	if d, _ := h.tick(); d != 0x215 || h.c.Snapshot(h.now).StartDelayPending {
		t.Fatalf("fail-open kept the pending delay: %#x", d)
	}
	if !h.hasLog(logx.Info, "randomised start delay cancelled") {
		t.Fatal("no cancel log")
	}
}

func TestFailOpenWithDelayOff(t *testing.T) {
	h := failOpenHarness(t, fixedSource(math.MaxUint64), false)
	h.failOpen = true
	if d, _ := h.tick(); d != 0x215 || h.c.Snapshot(h.now).StartDelayPending {
		t.Fatalf("delay off: %#x", d)
	}
}

func TestFailOpenStartupHoldOff(t *testing.T) {
	// A restart with an untrusted clock past the grace still waits the 15 s start-up hold-off.
	h := newHarness(t, settings(model.ModeTimer, false, model.Timer{Enabled: true, Start: winStart, End: winEnd}), nil)
	h.trusted, h.failOpen, h.minute = false, true, 0
	if d := h.run(14 * time.Second); d[len(d)-1] != 0 {
		t.Fatal("hold-off ignored")
	}
	h.run(2 * time.Second)
	if d, _ := h.tick(); d != 0x215 {
		t.Fatalf("after hold-off: %#x", d)
	}
}

func TestTrustRegainedOutsideWindowStops(t *testing.T) {
	h := failOpenHarness(t, fixedSource(1), true)
	h.failOpen = true
	if d, _ := h.tick(); d != 0x215 {
		t.Fatalf("fail-open: %#x", d)
	}
	started := h.now
	h.st, h.p1 = 12, 320
	h.advance(2 * time.Second)
	h.tick()
	kwh := h.c.Snapshot(h.now).SessionKWh
	// Trust returns 4 s after the start: the stop waits for the 15 s timer hold-off.
	h.advance(2 * time.Second)
	h.trusted, h.failOpen, h.minute = true, false, winEnd+300
	if d, _ := h.tick(); d != 0x215 {
		t.Fatalf("stop within the timer hold-off: %#x", d)
	}
	h.now = started.Add(config.TimerHoldOff)
	if d, _ := h.tick(); d != 0 {
		t.Fatalf("not stopped after the hold-off: %#x", d)
	}
	// Energy integrated normally across the wall-clock step; the session was not reset.
	if s := h.c.Snapshot(h.now); s.SessionKWh <= kwh {
		t.Fatalf("session energy %v after %v", s.SessionKWh, kwh)
	}
}

func TestTrustRegainedInsideWindowKeepsCharging(t *testing.T) {
	h := failOpenHarness(t, fixedSource(math.MaxUint64), true)
	h.failOpen = true
	if d, _ := h.tick(); d != 0x215 {
		t.Fatalf("fail-open: %#x", d)
	}
	// NTP arrives and steps the wall clock into the window: no delay is drawn mid-charge.
	h.advance(2 * time.Second)
	h.trusted, h.failOpen, h.minute = true, false, winStart
	if d, _ := h.tick(); d != 0x215 || h.c.Snapshot(h.now).StartDelayPending {
		t.Fatalf("charge interrupted when trust returned inside the window: %#x", d)
	}
}

// --- commands ---

func TestCommands(t *testing.T) {
	c := NewCore(model.DefaultSettings(), t0, rand.New(fixedSource(1)))
	ok := []struct {
		cmd     model.Command
		changed bool
		log     string
	}{
		{model.SetMode{Mode: model.ModeTimer}, true, "mode changed: Off -> Timer"},
		{model.SetMode{Mode: model.ModeTimer}, false, ""},
		{model.SetTimerEnabled{Index: 0, Enabled: true}, true, "timer 1 enabled"},
		{model.SetTimerEnabled{Index: 0, Enabled: true}, false, ""},
		{model.SetTimerEnabled{Index: 1, Enabled: false}, false, ""},
		{model.SetTimerStart{Index: 1, Minute: 1439}, true, "timer 2 start -> 23:59"},
		{model.SetTimerEnd{Index: 0, Minute: 330}, true, "timer 1 end -> 05:30"},
		{model.SetTimerWindow{Index: 1, Start: 1380, End: 60}, true, "timer 2 enabled (23:00 - 01:00)"},
		{model.SetTimerWindow{Index: 1, Start: 1380, End: 60}, false, ""},
		{model.SetTimerEnabled{Index: 1, Enabled: false}, true, "timer 2 disabled"},
		{model.SetVoltageCorrection{Percent: 77.805}, false, ""},
		{model.SetVoltageCorrection{Percent: 100}, true, "mains_voltage_correction -> 100.0%"},
		{model.SetVoltageCorrection{Percent: 50}, true, ""},
		{model.SetVoltageCorrection{Percent: 150}, true, ""},
		{model.SetRandomStartDelay{On: false}, true, "randomised start delay off"},
		{model.SetRandomStartDelay{On: false}, false, ""},
		{model.SetRandomStartDelay{On: true}, true, "randomised start delay on"},
	}
	for _, o := range ok {
		changed, err := c.Command(o.cmd)
		logs := c.TakeLogs()
		if err != nil || changed != o.changed {
			t.Errorf("%#v: changed=%v err=%v", o.cmd, changed, err)
		}
		if o.log != "" && (len(logs) != 1 || logs[0].Msg != o.log || logs[0].Level != logx.Info) {
			t.Errorf("%#v: logs %v", o.cmd, logs)
		}
		if !o.changed && len(logs) != 0 {
			t.Errorf("%#v: unexpected logs %v", o.cmd, logs)
		}
	}
	want := model.Settings{
		Mode: model.ModeTimer,
		Timers: [2]model.Timer{
			{Enabled: true, Start: 30, End: 330},
			{Enabled: false, Start: 1380, End: 60},
		},
		VoltageCorrection: 150,
		RandomStartDelay:  true,
		Tariff:            model.DefaultSettings().Tariff,
	}
	if c.Settings() != want || !c.Dirty() {
		t.Fatalf("settings %+v dirty=%v", c.Settings(), c.Dirty())
	}

	bad := []model.Command{
		model.SetMode{Mode: 4},
		model.SetTimerEnabled{Index: 2},
		model.SetTimerEnabled{Index: -1},
		model.SetTimerStart{Index: 0, Minute: 1440},
		model.SetTimerStart{Index: 2, Minute: 0},
		model.SetTimerEnd{Index: 0, Minute: 1440},
		model.SetTimerEnd{Index: 5, Minute: 1},
		model.SetTimerWindow{Index: 0, Start: 1440, End: 0},
		model.SetTimerWindow{Index: 0, Start: 0, End: 1440},
		model.SetTimerWindow{Index: 3, Start: 0, End: 0},
		model.SetVoltageCorrection{Percent: 49.99},
		model.SetVoltageCorrection{Percent: 150.01},
		model.SetVoltageCorrection{Percent: math.NaN()},
		model.SetVoltageCorrection{Percent: math.Inf(1)},
		model.SetVoltageCorrection{Percent: math.Inf(-1)},
		model.ResetBridge{},
		nil,
	}
	before := c.Settings()
	for _, b := range bad {
		if changed, err := c.Command(b); !errors.Is(err, ErrInvalid) || changed {
			t.Errorf("%#v: changed=%v err=%v", b, changed, err)
		}
	}
	if c.Settings() != before {
		t.Fatal("rejected command changed settings")
	}
}

func TestVoltageCorrectionAffectsMeasurements(t *testing.T) {
	h := newHarness(t, settings(model.ModeOff, false), nil)
	h.tick()
	v1 := h.c.Snapshot(h.now).VoltageV
	h.do(model.SetVoltageCorrection{Percent: 100})
	v2 := h.c.Snapshot(h.now).VoltageV
	if math.Abs(v1-234.355) > 0.001 || math.Abs(v2-301.23) > 0.01 {
		t.Fatalf("voltages %v %v", v1, v2)
	}
}

func TestSnapshotFields(t *testing.T) {
	h := newHarness(t, settings(model.ModeOff, false), nil)
	if s := h.c.Snapshot(h.now); s.ControllerConnected || s.HasExtended || s.HasPhases || s.RecordLen != 0 {
		t.Fatalf("initial %+v", s)
	}
	for _, n := range []int{31, 66, 76} {
		h.reply = func(duty uint16) PollResult {
			r := rec(10, duty, 55)
			r.Len = n
			r.PersistentID = 0x12345678
			return PollResult{Addr: "0000ABCD", Record: r}
		}
		h.tick()
		s := h.c.Snapshot(h.now)
		if !s.ControllerConnected || s.BoardAddr != "0000ABCD" || s.RecordLen != n || s.ChargerState != 10 ||
			s.FirmwareVersion != 0x53 || s.SwitchSetting != 0xF || s.FrequencyHz != 50 || s.At != h.now {
			t.Fatalf("len %d: %+v", n, s)
		}
		if s.HasExtended != (n >= 66) || s.HasPhases != (n >= 76) {
			t.Fatalf("len %d: flags %v %v", n, s.HasExtended, s.HasPhases)
		}
		if n >= 66 && (s.MaxCurrentRaw != 0x215 || s.WatchdogTime != 0xA60 || s.PersistentID != 0x12345678) {
			t.Fatalf("len %d: extended %+v", n, s)
		}
		if n < 66 && (s.MaxCurrentRaw != 0 || s.WatchdogTime != 0) {
			t.Fatalf("len %d: extended fields leaked", n)
		}
		if n == 76 && (s.CurrentA != 5.5 || math.Abs(s.PowerW-5.5*s.VoltageV) > 1e-9) {
			t.Fatalf("phases %+v", s)
		}
	}
}

func tm(on bool, start, end uint16) model.Timer {
	return model.Timer{Enabled: on, Start: start, End: end}
}

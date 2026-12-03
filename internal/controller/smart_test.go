// SPDX-License-Identifier: MIT

package controller

import (
	"errors"
	"math"
	"testing"
	"time"

	"github.com/Picardas/ev-zero/internal/config"
	"github.com/Picardas/ev-zero/internal/model"
)

// wall0 is the wall clock at t0 in these tests (SPEC §8.9).
var wall0 = time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)

func mustList(t *testing.T, ws ...model.Window) model.DispatchList {
	t.Helper()
	l, err := model.NewDispatchList(ws)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// smartHarness is a trusted-clock harness in mode Smart with the wall clock set to wall0 at t0.
func smartHarness(t *testing.T, delay bool, src func() uint64, l model.DispatchList, timers ...model.Timer) *harness {
	t.Helper()
	s := settings(model.ModeSmart, delay, timers...)
	s.Dispatches = l
	var h *harness
	if src != nil {
		h = newHarness(t, s, fixedSource(src()))
	} else {
		h = newHarness(t, s, nil)
	}
	h.wall = wall0
	return h
}

func (h *harness) wallNow() time.Time { return h.wall.Add(h.now.Sub(t0)) }

// win is a window starting off after the current wall time and lasting length.
func (h *harness) win(off, length time.Duration) model.Window {
	s := h.wallNow().Add(off).Unix()
	return model.Window{Start: s, End: s + int64(length/time.Second)}
}

func (h *harness) snap() model.Snapshot { return h.c.Snapshot(h.now) }

func maxSrc() uint64 { return math.MaxUint64 }

// allDay is a timer covering the whole day except its last minute.
var allDay = tm(true, 0, 1439)

func TestF1_2_SmartFollowsWindows(t *testing.T) {
	for _, timers := range [][]model.Timer{nil, {allDay}} {
		h := smartHarness(t, false, nil, model.DispatchList{}, timers...)
		h.pastStartup()
		w := h.win(10*time.Minute, 10*time.Minute)
		// A second window far ahead keeps the list non-empty, so the timer is never followed.
		h.do(model.SetDispatches{List: mustList(t, w, h.win(2*time.Hour, time.Hour))})
		for i := 0; i < 700; i++ {
			now := h.wallNow().Unix()
			duty, _ := h.tick()
			want := uint16(0)
			if now >= w.Start && now < w.End {
				want = 0x215
			}
			if duty != want {
				t.Fatalf("timers %v: at %d s from start: duty %#x, want %#x", timers, now-w.Start, duty, want)
			}
			h.advance(2 * time.Second)
		}
	}
}

func TestF1_2_FallbackEqualsTimer(t *testing.T) {
	run := func(mode model.Mode) ([]uint16, *harness) {
		s := settings(mode, true, tm(true, 740, 800)) // 12:20-13:20; wall0 is 12:00
		h := newHarness(t, s, fixedSource(math.MaxUint64))
		h.wall = wall0
		return h.run(2 * time.Hour), h
	}
	a, ha := run(model.ModeTimer)
	b, hb := run(model.ModeSmart)
	if len(a) != len(b) {
		t.Fatalf("lengths %d, %d", len(a), len(b))
	}
	for i := range a {
		if a[i] != b[i] {
			t.Fatalf("tick %d: Timer %#x, Smart %#x", i, a[i], b[i])
		}
	}
	for _, h := range []*harness{ha, hb} {
		if n := h.countLog("timer start: randomised start delay"); n != 1 {
			t.Errorf("%d delay logs", n)
		}
	}
}

func TestF1_2_FallbackTransitions(t *testing.T) {
	// (a) A dispatch window ends while a timer window is active.
	h := smartHarness(t, true, maxSrc, model.DispatchList{}, tm(true, 600, 1000))
	h.do(model.SetDispatches{List: mustList(t, h.win(-time.Minute, 4*time.Minute))})
	h.pastStartup()
	for i := 0; i < 5; i++ {
		h.tick()
		h.advance(2 * time.Second)
	}
	for i := 0; i < 160; i++ { // 5 min: past the window's end
		if duty, _ := h.tick(); duty != 0x215 {
			t.Fatalf("(a) tick %d: duty %#x", i, duty)
		}
		h.advance(2 * time.Second)
	}
	if h.countLog("randomised start delay") != 0 || h.snap().Settings.Dispatches.N != 0 {
		t.Errorf("(a) delay logged or window kept: %v", h.logs)
	}

	// (b) Fallback with power applied on a timer; a list arrives with a window in progress.
	h = smartHarness(t, false, nil, model.DispatchList{}, tm(true, 600, 1000))
	h.pastStartup()
	h.tick()
	h.do(model.SetDispatches{List: mustList(t, h.win(-time.Minute, 10*time.Minute))})
	for i := 0; i < 20; i++ {
		h.advance(2 * time.Second)
		if duty, _ := h.tick(); duty != 0x215 {
			t.Fatalf("(b) tick %d: duty %#x", i, duty)
		}
	}

	// (c) The same with a window in the future: 0 after the hold-off, not before.
	h = smartHarness(t, false, nil, model.DispatchList{}, tm(true, 600, 1000))
	h.pastStartup()
	if duty, _ := h.tick(); duty != 0x215 {
		t.Fatalf("(c) not applied: %#x", duty)
	}
	applied := h.now
	h.do(model.SetDispatches{List: mustList(t, h.win(time.Hour, 10*time.Minute))})
	for i := 0; i < 20; i++ {
		h.advance(2 * time.Second)
		duty, _ := h.tick()
		want := uint16(0x215)
		if h.now.Sub(applied) >= config.TimerHoldOff {
			want = 0
		}
		if duty != want {
			t.Fatalf("(c) %v after applied: duty %#x, want %#x", h.now.Sub(applied), duty, want)
		}
	}
}

func TestF1_3_DispatchStartNoDelay(t *testing.T) {
	h := smartHarness(t, true, maxSrc, model.DispatchList{})
	h.pastStartup()
	h.do(model.SetDispatches{List: mustList(t, h.win(2*time.Minute, 10*time.Minute))})
	started := false
	for i := 0; i < 100 && !started; i++ {
		duty, _ := h.tick()
		if h.wallNow().Unix() >= h.c.s.Dispatches.W[0].Start {
			if duty != 0x215 || h.snap().StartDelayPending {
				t.Fatalf("dispatch start: duty %#x, pending %v", duty, h.snap().StartDelayPending)
			}
			started = true
		}
		h.advance(2 * time.Second)
	}
	if !started || h.countLog("randomised start delay") != 0 {
		t.Fatalf("started %v, logs %v", started, h.logs)
	}

	// A fallback timer start draws the delay; with the switch off it is immediate.
	for _, delay := range []bool{true, false} {
		h = smartHarness(t, delay, maxSrc, model.DispatchList{}, tm(true, 722, 800)) // 12:02
		h.pastStartup()
		var duty uint16
		for h.wallNow().Before(wall0.Add(2*time.Minute + 2*time.Second)) {
			duty, _ = h.tick()
			h.advance(2 * time.Second)
		}
		if delay && (duty != 0 || !h.snap().StartDelayPending || h.countLog("timer start: randomised start delay") != 1) {
			t.Errorf("delay on: duty %#x, pending %v", duty, h.snap().StartDelayPending)
		}
		if !delay && (duty != 0x215 || h.snap().StartDelayPending) {
			t.Errorf("delay off: duty %#x", duty)
		}
	}

	// Clearing the list inside a timer window with nothing applied draws a delay.
	h = smartHarness(t, true, maxSrc, model.DispatchList{}, allDay)
	h.do(model.SetDispatches{List: mustList(t, model.Window{Start: wall0.Unix() + 7200, End: wall0.Unix() + 7800})})
	h.pastStartup()
	if h.countLog("randomised start delay") != 0 {
		t.Fatalf("delay before clearing: %v", h.logs)
	}
	h.do(model.SetDispatches{})
	h.tick()
	if h.countLog("timer start: randomised start delay") != 1 || !h.snap().StartDelayPending {
		t.Errorf("no delay after clearing: %v", h.logs)
	}
}

func TestF1_3_ListCancelsFallbackDelay(t *testing.T) {
	h := smartHarness(t, true, maxSrc, model.DispatchList{}, allDay)
	h.pastStartup()
	if !h.snap().StartDelayPending {
		t.Fatal("no pending delay")
	}
	h.do(model.SetDispatches{List: mustList(t, h.win(-time.Minute, 10*time.Minute))})
	duty, _ := h.tick()
	if duty != 0x215 || h.countLog("randomised start delay cancelled") != 1 {
		t.Errorf("duty %#x, logs %v", duty, h.logs)
	}
	if h.snap().StartDelayPending {
		t.Error("delay still pending")
	}
}

func TestF1_4_SmartHoldOffAndOverrides(t *testing.T) {
	inWindow := func() *harness {
		h := smartHarness(t, false, nil, model.DispatchList{})
		h.do(model.SetDispatches{List: mustList(t, h.win(-time.Minute, time.Hour))})
		h.pastStartup()
		return h
	}
	h := inWindow()
	if duty, _ := h.tick(); duty != 0x215 {
		t.Fatalf("not applied: %#x", duty)
	}
	changed := h.now
	h.do(model.SetDispatches{}) // fallback with no timers: desired false
	for {
		h.advance(2 * time.Second)
		duty, _ := h.tick()
		held := h.now.Sub(changed) < config.TimerHoldOff
		if held != (duty == 0x215) {
			t.Fatalf("clear: %v after change: duty %#x", h.now.Sub(changed), duty)
		}
		if !held {
			break
		}
	}
	changed = h.now
	h.do(model.SetDispatches{List: mustList(t, h.win(-time.Minute, time.Hour))})
	for {
		h.advance(2 * time.Second)
		duty, _ := h.tick()
		held := h.now.Sub(changed) < config.TimerHoldOff
		if held != (duty == 0) {
			t.Fatalf("resend: %v after change: duty %#x", h.now.Sub(changed), duty)
		}
		if !held {
			break
		}
	}
	// Record state 4: duty 0 on the retick.
	h.st = 4
	h.advance(2 * time.Second)
	h.tick()
	h.advance(time.Second)
	if duty, _ := h.tick(); duty != 0 {
		t.Errorf("mains fault retick: %#x", duty)
	}

	// Two failed ticks.
	h = inWindow()
	h.tick()
	h.fail = true
	h.advance(2 * time.Second)
	h.tick()
	h.advance(2 * time.Second)
	h.tick()
	if h.snap().ControllerConnected {
		t.Error("still connected after two failed ticks")
	}
	h.advance(2 * time.Second)
	if duty, _ := h.tick(); duty != 0 {
		t.Errorf("comms lost: %#x", duty)
	}

	// SetHold.
	h = inWindow()
	h.tick()
	h.c.SetHold(true)
	h.advance(2 * time.Second)
	if duty, _ := h.tick(); duty != 0 {
		t.Errorf("hold: %#x", duty)
	}

	// A new core in Smart inside a window: 0 for the first 15 s.
	h = smartHarness(t, false, nil, mustList(t, model.Window{Start: wall0.Unix() - 60, End: wall0.Unix() + 3600}))
	for h.now.Sub(t0) < config.StartupHoldOff {
		if duty, _ := h.tick(); duty != 0 {
			t.Fatalf("start-up hold-off: %#x at %v", duty, h.now.Sub(t0))
		}
		h.advance(2 * time.Second)
	}
	if duty, _ := h.tick(); duty != 0x215 {
		t.Errorf("after the start-up hold-off: %#x", duty)
	}
}

func TestF1_6_SmartUntrustedClock(t *testing.T) {
	saved := func(t *testing.T, delay bool) *harness {
		h := smartHarness(t, delay, maxSrc, mustList(t, model.Window{Start: wall0.Unix() - 60, End: wall0.Unix() + 3600}))
		h.trusted = false
		return h
	}
	h := saved(t, true)
	h.pastStartup()
	if duty, _ := h.tick(); duty != 0 {
		t.Fatalf("untrusted, no fail-open: %#x", duty)
	}
	h.failOpen = true
	h.advance(2 * time.Second)
	if duty, _ := h.tick(); duty != 0x215 || h.snap().StartDelayPending || h.countLog("randomised start delay") != 0 {
		t.Fatalf("fail-open: duty %#x, logs %v", duty, h.logs)
	}
	// Trust returns inside the window: no gap.
	h.trusted, h.failOpen = true, false
	for i := 0; i < 20; i++ {
		h.advance(2 * time.Second)
		if duty, _ := h.tick(); duty != 0x215 {
			t.Fatalf("trusted, in window, tick %d: %#x", i, duty)
		}
	}

	// Only a future window: 0 after the hold-off.
	h = smartHarness(t, false, nil, mustList(t, model.Window{Start: wall0.Unix() + 7200, End: wall0.Unix() + 7800}))
	h.trusted, h.failOpen = false, true
	h.pastStartup()
	if duty, _ := h.tick(); duty != 0x215 {
		t.Fatalf("fail-open: %#x", duty)
	}
	on := h.now
	h.trusted, h.failOpen = true, false
	for i := 0; i < 20; i++ {
		h.advance(2 * time.Second)
		duty, _ := h.tick()
		want := uint16(0x215)
		if h.now.Sub(on) >= config.TimerHoldOff {
			want = 0
		}
		if duty != want {
			t.Fatalf("future window: %v after trust: duty %#x", h.now.Sub(on), duty)
		}
	}

	// An empty list: the timers decide.
	for _, on := range []bool{true, false} {
		h = smartHarness(t, false, nil, model.DispatchList{}, tm(on, 0, 1439))
		h.trusted, h.failOpen = false, true
		h.pastStartup()
		h.tick()
		h.trusted, h.failOpen = true, false
		h.run(30 * time.Second)
		if duty, _ := h.tick(); (duty == 0x215) != on {
			t.Errorf("timer enabled %v: duty %#x", on, duty)
		}
	}

	// The list is not pruned while untrusted.
	h = smartHarness(t, false, nil, mustList(t, model.Window{Start: wall0.Unix() - 600, End: wall0.Unix() - 60}))
	h.trusted = false
	h.run(10 * time.Second)
	if n := h.snap().Settings.Dispatches.N; n != 1 {
		t.Errorf("pruned while untrusted: N = %d", n)
	}
	h.trusted = true
	h.tick()
	if n := h.snap().Settings.Dispatches.N; n != 0 {
		t.Errorf("not pruned once trusted: N = %d", n)
	}
}

func TestF1_8_ListReplacedInOneStep(t *testing.T) {
	h := smartHarness(t, false, nil, model.DispatchList{})
	h.tick()
	a := mustList(t, h.win(time.Hour, time.Hour))
	b := mustList(t, h.win(3*time.Hour, time.Hour), h.win(5*time.Hour, time.Hour))
	h.do(model.SetDispatches{List: a})
	h.do(model.SetDispatches{List: b})
	if h.snap().Settings.Dispatches != b {
		t.Errorf("held %v, want %v", h.snap().Settings.Dispatches.Windows(), b.Windows())
	}
	h.do(model.SetDispatches{})
	if h.snap().Settings.Dispatches != (model.DispatchList{}) {
		t.Error("list not cleared")
	}
	if h.countLog("dispatch list updated") != 2 || h.countLog("dispatch list cleared") != 1 {
		t.Errorf("logs %v", h.logs)
	}
}

func TestF1_9_CoreRejectsInvalidList(t *testing.T) {
	h := smartHarness(t, false, nil, mustList(t, model.Window{Start: wall0.Unix() + 100, End: wall0.Unix() + 200}))
	before := h.c.Settings().Dispatches
	changed, err := h.c.Command(model.SetDispatches{List: model.DispatchList{N: 1}})
	if !errors.Is(err, ErrInvalid) || changed {
		t.Errorf("changed %v, err %v", changed, err)
	}
	if h.c.Settings().Dispatches != before {
		t.Error("held list changed")
	}
}

func TestF1_10_WindowsAreOneShot(t *testing.T) {
	h := smartHarness(t, false, nil, model.DispatchList{})
	h.wall = time.Date(2026, 12, 2, 9, 50, 0, 0, time.UTC)
	h.pastStartup()
	ten := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC).Unix()
	h.do(model.SetDispatches{List: mustList(t, model.Window{Start: ten, End: ten + 1800})})
	h.run(42 * time.Minute)
	if n := h.snap().Settings.Dispatches.N; n != 0 {
		t.Fatalf("N = %d after the window ended", n)
	}
	h.advance(time.Date(2026, 12, 3, 10, 15, 0, 0, time.UTC).Sub(h.wallNow()))
	if got := h.wallNow(); got.Hour() != 10 || got.Minute() != 15 || got.Day() != 3 {
		t.Fatalf("wall %v", got)
	}
	if duty, _ := h.tick(); duty != 0 {
		t.Errorf("next day 10:15: duty %#x", duty)
	}
}

func TestF1_11_SameListIsNoChange(t *testing.T) {
	h := smartHarness(t, false, nil, model.DispatchList{})
	h.pastStartup()
	w := h.win(time.Hour, 30*time.Minute)
	l := mustList(t, w)
	ended := model.Window{Start: h.wallNow().Unix() - 600, End: h.wallNow().Unix() - 60}
	cmd := func(l model.DispatchList) bool {
		changed, err := h.c.Command(model.SetDispatches{List: l})
		if err != nil {
			t.Fatal(err)
		}
		return changed
	}
	if !cmd(l) {
		t.Error("new list: not changed")
	}
	if cmd(l) {
		t.Error("same list: changed")
	}
	if cmd(mustList(t, ended, w)) {
		t.Error("same list plus an ended window: changed")
	}
	if !cmd(mustList(t, h.win(2*time.Hour, 30*time.Minute))) {
		t.Error("different list: not changed")
	}
	// A tick that prunes a window does not mark the state dirty.
	h.c.MarkSaved(h.now)
	h.do(model.SetDispatches{}) // drops the dirty flag below
	h.c.MarkSaved(h.now)
	h.c.s.Dispatches = mustList(t, model.Window{Start: h.wallNow().Unix() + 10, End: h.wallNow().Unix() + 20})
	for i := 0; i < 20; i++ {
		h.advance(2 * time.Second)
		if _, out := h.tick(); out.Save || h.c.Dirty() {
			t.Fatalf("tick %d: save %v dirty %v", i, out.Save, h.c.Dirty())
		}
	}
	if h.snap().Settings.Dispatches.N != 0 {
		t.Error("window not pruned")
	}
}

func TestF1_12_ListIgnoredOutsideSmart(t *testing.T) {
	for _, mode := range []model.Mode{model.ModeOff, model.ModeOn, model.ModeTimer} {
		var seqs [2][]uint16
		for i := range seqs {
			s := settings(mode, false, tm(true, 725, 735))
			if i == 1 {
				s.Dispatches = mustList(t, model.Window{Start: wall0.Unix() + 600, End: wall0.Unix() + 1200})
			}
			h := newHarness(t, s, nil)
			h.wall = wall0
			seqs[i] = h.run(30 * time.Minute)
		}
		if len(seqs[0]) != len(seqs[1]) {
			t.Fatalf("%v: lengths differ", mode)
		}
		for k := range seqs[0] {
			if seqs[0][k] != seqs[1][k] {
				t.Fatalf("%v: tick %d: %#x without the list, %#x with", mode, k, seqs[0][k], seqs[1][k])
			}
		}
	}
}

func TestF1_1_SmartPlanLogs(t *testing.T) {
	h := newHarness(t, settings(model.ModeOff, false), nil)
	h.wall = wall0
	h.run(10 * time.Second)
	h.do(model.SetMode{Mode: model.ModeSmart})
	if h.countLog("mode changed: Off -> Smart") != 1 {
		t.Fatalf("logs %v", h.logs)
	}
	h.run(30 * time.Second)
	if h.countLog("following the timers") != 1 || h.countLog("following the dispatch list") != 0 {
		t.Fatalf("logs %v", h.logs)
	}
	h.do(model.SetDispatches{List: mustList(t, h.win(time.Hour, time.Hour))})
	h.run(30 * time.Second)
	if h.countLog("following the timers") != 1 || h.countLog("following the dispatch list (1 held)") != 1 {
		t.Fatalf("logs %v", h.logs)
	}
	h.do(model.SetMode{Mode: model.ModeTimer})
	n := len(h.logs)
	h.run(30 * time.Second)
	if len(h.logs) != n {
		t.Errorf("logs in Timer mode: %v", h.logs[n:])
	}
}

func TestF1_17_SmartSnapshot(t *testing.T) {
	zone := time.FixedZone("UTC+1", 3600)
	h := smartHarness(t, false, nil, model.DispatchList{})
	h.wall = time.Date(2026, 12, 2, 12, 0, 0, 0, zone)
	h.tick()
	if s := h.snap(); s.NextDispatchMinute != -1 || !s.SmartFallback || s.DispatchesReceived != 0 {
		t.Errorf("empty list: %+v", s)
	}
	h.advance(2 * time.Second)
	h.tick()
	l := mustList(t, h.win(150*time.Minute, time.Hour)) // 14:30 local
	h.do(model.SetDispatches{List: l})
	rx := h.wallNow().Unix()
	h.tick()
	if s := h.snap(); s.NextDispatchMinute != 14*60+30 || s.SmartFallback || s.DispatchesReceived != rx {
		t.Errorf("list held: minute %d fallback %v rx %d (want %d)", s.NextDispatchMinute, s.SmartFallback, s.DispatchesReceived, rx)
	}
	h.advance(10 * time.Second)
	h.tick()
	rx = h.wallNow().Unix()
	h.do(model.SetDispatches{List: l}) // unchanged: still a reception
	if got := h.snap().DispatchesReceived; got != rx {
		t.Errorf("unchanged list: received %d, want %d", got, rx)
	}
	// Untrusted: no minute, no fallback, and a list arriving now has no reception time.
	h.trusted = false
	h.advance(2 * time.Second)
	h.tick()
	h.do(model.SetDispatches{List: l})
	if s := h.snap(); s.NextDispatchMinute != -1 || s.SmartFallback || s.DispatchesReceived != 0 {
		t.Errorf("untrusted: %+v", s)
	}
	h.do(model.SetDispatches{})
	h.advance(2 * time.Second)
	h.tick()
	if s := h.snap(); s.SmartFallback {
		t.Error("fallback while untrusted")
	}
	// Fallback only in Smart.
	h.trusted = true
	for _, m := range []model.Mode{model.ModeOff, model.ModeTimer} {
		h.do(model.SetMode{Mode: m})
		h.advance(2 * time.Second)
		h.tick()
		if h.snap().SmartFallback {
			t.Errorf("fallback in %v", m)
		}
	}
}

// boostOn returns a Smart harness (no list, no timers) with Boost on and power applied.
func boostOn(t *testing.T) *harness {
	t.Helper()
	h := smartHarness(t, false, nil, model.DispatchList{})
	h.do(model.SetBoost{On: true})
	h.pastStartup()
	if duty, _ := h.tick(); duty != 0x215 {
		t.Fatalf("Boost not applied: %#x", duty)
	}
	return h
}

// stepFor ticks every 2 s for d with the board in state st and current p1 (tenths of an amp).
func (h *harness) stepFor(d time.Duration, st uint8, p1 uint16) {
	h.st, h.p1 = st, p1
	for end := h.now.Add(d); h.now.Before(end); {
		h.advance(2 * time.Second)
		h.tick()
	}
}

func (h *harness) wantBoost(want bool, why string) {
	h.t.Helper()
	if got := h.snap().Boost; got != want {
		h.t.Fatalf("%s: Boost = %v, want %v (logs %v)", why, got, want, h.logs)
	}
}

func (h *harness) wantEnded(reason string) {
	h.t.Helper()
	h.wantBoost(false, reason)
	if h.countLog("Boost ended: "+reason) != 1 || h.countLog("Boost ended") != 1 {
		h.t.Fatalf("log reason %q: %v", reason, h.logs)
	}
}

func TestF1_13_BoostStarts(t *testing.T) {
	for _, mode := range []model.Mode{model.ModeTimer, model.ModeSmart} {
		s := settings(mode, false)
		h := newHarness(t, s, nil)
		h.wall = wall0
		h.pastStartup()
		h.run(30 * time.Second)
		h.do(model.SetBoost{On: true})
		if duty, _ := h.tick(); duty != 0x215 {
			t.Errorf("%v: Boost after a quiet period: %#x", mode, duty)
		}
		if h.countLog("Boost on") != 1 {
			t.Errorf("%v: logs %v", mode, h.logs)
		}

		// Within 15 s of a change: only after the hold-off.
		s = settings(mode, false, tm(true, 720, 721)) // 12:00-12:01
		if mode == model.ModeSmart {
			s.Timers = [2]model.Timer{}
			s.Dispatches = mustList(t, model.Window{Start: wall0.Unix(), End: wall0.Unix() + 60})
		}
		h = newHarness(t, s, nil)
		h.wall = wall0
		h.pastStartup()
		for { // until the window has ended and power stopped
			h.advance(2 * time.Second)
			if duty, _ := h.tick(); duty == 0 {
				break
			}
			if h.now.Sub(t0) > 5*time.Minute {
				t.Fatalf("%v: power never stopped", mode)
			}
		}
		stopped := h.now
		h.do(model.SetBoost{On: true})
		for i := 0; i < 12; i++ {
			h.advance(2 * time.Second)
			duty, _ := h.tick()
			want := uint16(0)
			if h.now.Sub(stopped) >= config.TimerHoldOff {
				want = 0x215
			}
			if duty != want {
				t.Fatalf("%v: %v after the change: duty %#x", mode, h.now.Sub(stopped), duty)
			}
		}
	}

	// No delay is drawn, and a pending delay is cancelled.
	h := newHarness(t, settings(model.ModeTimer, true), fixedSource(math.MaxUint64))
	h.wall = wall0
	h.do(model.SetBoost{On: true})
	h.pastStartup()
	if duty, _ := h.tick(); duty != 0x215 || h.countLog("randomised start delay") != 0 {
		t.Errorf("delay drawn under Boost: duty %#x, logs %v", duty, h.logs)
	}
	h = newHarness(t, settings(model.ModeTimer, true, allDay), fixedSource(math.MaxUint64))
	h.wall = wall0
	h.pastStartup()
	if !h.snap().StartDelayPending {
		t.Fatal("no pending delay")
	}
	h.do(model.SetBoost{On: true})
	duty, _ := h.tick()
	if duty != 0x215 || h.snap().StartDelayPending || h.countLog("randomised start delay cancelled") != 1 {
		t.Errorf("pending delay: duty %#x, logs %v", duty, h.logs)
	}
}

func TestF1_14_BoostEnds(t *testing.T) {
	t.Run("switched off", func(t *testing.T) {
		h := boostOn(t)
		h.wantBoost(true, "on")
		h.do(model.SetBoost{On: false})
		h.wantEnded("switched off")
	})
	t.Run("unplug", func(t *testing.T) {
		h := boostOn(t)
		h.stepFor(4*time.Second, 12, 320)
		h.wantBoost(true, "charging")
		h.stepFor(2*time.Second, 6, 0)
		h.wantEnded("vehicle unplugged")
	})
	t.Run("power then none", func(t *testing.T) {
		h := boostOn(t)
		h.stepFor(4*time.Second, 12, 320)
		h.advance(2 * time.Second)
		h.st, h.p1 = 14, 0
		h.tick()
		idle := h.now
		for h.now.Sub(idle) < config.BoostIdleEnd-2*time.Second {
			h.advance(2 * time.Second)
			h.tick()
		}
		h.wantBoost(true, "after 5 min - 2 s")
		h.advance(2 * time.Second)
		h.tick()
		h.wantEnded("the car stopped taking power")
	})
	t.Run("never took power", func(t *testing.T) {
		h := boostOn(t)
		h.stepFor(6*time.Minute, 10, 0)
		h.wantBoost(true, "6 min of state 10")
	})
	t.Run("pauses shorter than 5 min", func(t *testing.T) {
		h := boostOn(t)
		h.stepFor(4*time.Second, 12, 320)
		h.stepFor(4*time.Minute, 14, 0)
		h.wantBoost(true, "first pause")
		h.stepFor(4*time.Second, 12, 320)
		h.stepFor(4*time.Minute, 14, 0)
		h.wantBoost(true, "second pause")
	})
	t.Run("failed polls restart the run", func(t *testing.T) {
		h := boostOn(t)
		h.stepFor(4*time.Second, 12, 320)
		h.stepFor(3*time.Minute, 14, 0)
		h.fail = true
		h.stepFor(2*time.Second, 14, 0) // one failed tick: still connected
		h.fail = false
		h.advance(2 * time.Second)
		h.tick()
		restart := h.now
		for h.now.Sub(restart) < config.BoostIdleEnd-2*time.Second {
			h.advance(2 * time.Second)
			h.tick()
		}
		h.wantBoost(true, "5 min - 2 s after the restart")
		h.advance(2 * time.Second)
		h.tick()
		h.wantEnded("the car stopped taking power")
	})
	t.Run("12 h", func(t *testing.T) {
		h := smartHarness(t, false, nil, model.DispatchList{})
		h.do(model.SetBoost{On: true})
		h.tick()
		first := h.now
		h.advance(config.BoostMax - 2*time.Second)
		h.tick()
		h.wantBoost(true, "12 h - 2 s")
		h.advance(2 * time.Second)
		h.tick()
		if h.now.Sub(first) != config.BoostMax {
			t.Fatal("time arithmetic")
		}
		h.wantEnded("12 h limit")
	})
	t.Run("mode change", func(t *testing.T) {
		h := newHarness(t, settings(model.ModeTimer, false), nil)
		h.wall = wall0
		h.do(model.SetBoost{On: true})
		h.tick()
		h.do(model.SetMode{Mode: model.ModeTimer})
		h.wantBoost(true, "same mode")
		h.do(model.SetMode{Mode: model.ModeSmart})
		h.wantEnded("mode changed")
	})
	t.Run("record without phase currents", func(t *testing.T) {
		h := boostOn(t)
		short := func(st uint8) func(uint16) PollResult {
			return func(duty uint16) PollResult {
				r := rec(st, duty, 0)
				r.Len = 66
				return PollResult{Addr: "0000ABCD", Record: r}
			}
		}
		h.reply = short(12)
		h.stepFor(4*time.Second, 12, 0)
		h.reply = short(14)
		h.stepFor(config.BoostIdleEnd+4*time.Second, 14, 0)
		h.wantEnded("the car stopped taking power")
	})
	t.Run("half an amp is not power", func(t *testing.T) {
		h := boostOn(t)
		h.stepFor(4*time.Second, 12, 5)
		h.stepFor(6*time.Minute, 14, 0)
		h.wantBoost(true, "0.5 A then none")
		h.stepFor(6*time.Minute, 12, 5)
		h.wantBoost(true, "0.5 A")
	})
}

func TestF1_14_BoostSwitchOnTwice(t *testing.T) {
	h := smartHarness(t, false, nil, model.DispatchList{})
	h.do(model.SetBoost{On: true})
	h.tick()
	first := h.now
	h.advance(6 * time.Hour)
	h.tick()
	n := len(h.logs)
	h.do(model.SetBoost{On: true})
	if len(h.logs) != n {
		t.Errorf("second switch-on logged: %v", h.logs[n:])
	}
	h.advance(first.Add(config.BoostMax).Sub(h.now) - 2*time.Second)
	h.tick()
	h.wantBoost(true, "12 h - 2 s after the first")
	h.advance(2 * time.Second)
	h.tick()
	h.wantEnded("12 h limit")
}

func TestF1_15_AfterBoost(t *testing.T) {
	// Outside any window: 0 after the hold-off.
	h := boostOn(t)
	applied := h.now
	h.do(model.SetBoost{On: false})
	for i := 0; i < 20; i++ {
		h.advance(2 * time.Second)
		duty, _ := h.tick()
		want := uint16(0x215)
		if h.now.Sub(applied) >= config.TimerHoldOff {
			want = 0
		}
		if duty != want {
			t.Fatalf("outside a window: %v after applied: duty %#x", h.now.Sub(applied), duty)
		}
	}
	// Inside a dispatch window, and inside a timer window: no gap, no delay.
	for _, mode := range []string{"dispatch", "timer"} {
		var h *harness
		if mode == "dispatch" {
			h = smartHarness(t, true, maxSrc, mustList(t, model.Window{Start: wall0.Unix() - 60, End: wall0.Unix() + 3600}))
		} else {
			h = smartHarness(t, true, maxSrc, model.DispatchList{}, allDay)
		}
		h.do(model.SetBoost{On: true})
		h.pastStartup()
		if duty, _ := h.tick(); duty != 0x215 {
			t.Fatalf("%s: Boost not applied: %#x", mode, duty)
		}
		h.do(model.SetBoost{On: false})
		for i := 0; i < 20; i++ {
			h.advance(2 * time.Second)
			if duty, _ := h.tick(); duty != 0x215 {
				t.Fatalf("%s: tick %d after Boost: duty %#x", mode, i, duty)
			}
		}
		if h.countLog("randomised start delay") != 0 {
			t.Errorf("%s: delay drawn: %v", mode, h.logs)
		}
	}
}

func TestF1_16_BoostRefused(t *testing.T) {
	for _, mode := range []model.Mode{model.ModeOff, model.ModeOn} {
		h := newHarness(t, settings(mode, false), nil)
		h.wall = wall0
		h.pastStartup()
		h.tick()
		before, _ := h.tick()
		changed, err := h.c.Command(model.SetBoost{On: true})
		if !errors.Is(err, ErrInvalid) || err.Error() != "invalid command: Boost needs mode Timer or Smart" || changed {
			t.Errorf("%v: changed %v, err %v", mode, changed, err)
		}
		h.advance(2 * time.Second)
		duty, _ := h.tick()
		if h.snap().Boost || duty != before {
			t.Errorf("%v: Boost %v, duty %#x then %#x", mode, h.snap().Boost, before, duty)
		}
		if mode == model.ModeOff {
			if changed, err := h.c.Command(model.SetBoost{On: false}); err != nil || changed {
				t.Errorf("Boost off in Off: %v, %v", changed, err)
			}
		}
	}
}

// SPDX-License-Identifier: MIT

package controller

import (
	"errors"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"
	_ "time/tzdata" // so that Europe/London loads on every host

	"github.com/Picardas/ev-zero/internal/config"
	"github.com/Picardas/ev-zero/internal/logx"
	"github.com/Picardas/ev-zero/internal/model"
)

// car makes the simulated car draw 32 A whenever power is applied and wait (state 10) otherwise.
// Use `h.reply = nil; h.st, h.p1 = 12, 320` instead where a test needs energy without power applied.
func (h *harness) car() {
	h.reply = func(duty uint16) PollResult {
		if duty == 0 {
			return PollResult{Addr: "0000ABCD", Record: rec(10, duty, 0)}
		}
		return PollResult{Addr: "0000ABCD", Record: rec(12, duty, 320)}
	}
}

// runStep ticks every step for d. Energy accrues only for steps of at most 30 s.
func (h *harness) runStep(d, step time.Duration) {
	for end := h.now.Add(d); h.now.Before(end); h.advance(step) {
		h.tick()
	}
}

func TestF2_1_TariffCommands(t *testing.T) {
	h := newHarness(t, settings(model.ModeOff, false), nil)
	tf := func() model.Tariff { return h.c.Settings().Tariff }
	for _, o := range []struct {
		cmd  model.Command
		ok   func(model.Tariff) bool
		name string
	}{
		{model.SetRate{Peak: true, Value: 0.3}, func(t model.Tariff) bool { return t.PeakSet && t.PeakRate == 0.3 && !t.OffPeakSet }, "peak"},
		{model.SetRate{Value: 0.07000000029}, func(t model.Tariff) bool { return t.OffPeakSet && t.OffPeakRate == 0.07 }, "off-peak, rounded"},
		{model.SetOffPeakStart{Minute: 1380}, func(t model.Tariff) bool { return t.OffPeakStart == 1380 }, "start"},
		{model.SetOffPeakEnd{Minute: 300}, func(t model.Tariff) bool { return t.OffPeakEnd == 300 }, "end"},
		{model.SetCurrency{Code: "EUR"}, func(t model.Tariff) bool { return t.Currency == "EUR" }, "currency"},
		{model.SetSixHourRule{On: true}, func(t model.Tariff) bool { return t.SixHourRule }, "rule"},
	} {
		changed, err := h.c.Command(o.cmd)
		h.logs = append(h.logs, h.c.TakeLogs()...)
		if err != nil || !changed || !o.ok(tf()) {
			t.Errorf("%s: changed=%v err=%v tariff=%+v", o.name, changed, err, tf())
		}
	}
	for _, v := range []float64{0, 10} {
		if _, err := h.c.Command(model.SetRate{Peak: true, Value: v}); err != nil || tf().PeakRate != v {
			t.Errorf("rate %v: %v, held %v", v, err, tf().PeakRate)
		}
	}
	before := h.c.Settings()
	for _, cmd := range []model.Command{
		model.SetRate{Value: -0.01}, model.SetRate{Value: 10.01}, model.SetRate{Peak: true, Value: math.NaN()},
		model.SetRate{Value: math.Inf(1)}, model.SetOffPeakStart{Minute: 1440}, model.SetOffPeakEnd{Minute: 1440},
		model.SetCurrency{Code: "XXX"}, model.SetCurrency{Code: "gbp"},
	} {
		if changed, err := h.c.Command(cmd); changed || !errors.Is(err, ErrInvalid) {
			t.Errorf("%#v: changed=%v err=%v", cmd, changed, err)
		}
		if h.c.Settings() != before {
			t.Errorf("%#v changed the settings", cmd)
		}
	}
	// A command that changes nothing reports no change (apart from the rates).
	if changed, _ := h.c.Command(model.SetCurrency{Code: "EUR"}); changed {
		t.Error("same currency reported changed")
	}
	if changed, _ := h.c.Command(model.SetSixHourRule{On: true}); changed {
		t.Error("same rule reported changed")
	}
}

func TestF2_3_RatesLastSet(t *testing.T) {
	h := smartHarness(t, false, nil, model.DispatchList{})
	h.pastStartup()
	h.tick() // the core knows the wall clock of its last tick
	h.do(model.SetRate{Peak: true, Value: 0.3})
	first := h.c.Settings().Tariff.RatesSetAt
	if first != h.wallNow().Unix() {
		t.Fatalf("RatesSetAt = %d, want the wall second %d", first, h.wallNow().Unix())
	}
	h.advance(time.Minute)
	h.tick()
	h.do(model.SetRate{Peak: true, Value: 0.3})
	second := h.c.Settings().Tariff.RatesSetAt
	if second != first+60 {
		t.Fatalf("identical set a minute later: %d, want %d", second, first+60)
	}
	h.do(model.SetOffPeakStart{Minute: 1200})
	h.do(model.SetOffPeakEnd{Minute: 200})
	h.do(model.SetCurrency{Code: "EUR"})
	h.do(model.SetSixHourRule{On: true})
	h.do(model.SetMode{Mode: model.ModeTimer})
	h.run(time.Minute)
	h.advance(365 * 24 * time.Hour)
	h.run(10 * time.Second)
	if got := h.c.Settings().Tariff.RatesSetAt; got != second {
		t.Errorf("moved by other commands or ticks: %d, want %d", got, second)
	}
	// Set while the clock is not trusted: unknown.
	u := newHarness(t, settings(model.ModeOff, false), nil)
	u.pastStartup()
	u.do(model.SetRate{Value: 0.07})
	if got := u.c.Settings().Tariff.RatesSetAt; got != 0 {
		t.Errorf("set while untrusted: %d, want 0", got)
	}
	// An unknown time is replaced by a known one at the next set with a trusted clock.
	h.tick()
	h.do(model.SetRate{Value: 0.07})
	if got := h.c.Settings().Tariff.RatesSetAt; got != h.wallNow().Unix() {
		t.Errorf("trusted set: %d", got)
	}
}

// ---- helpers for the charging-cost tests (SPEC §8.10) ----

// dt is a time on 2026-12-day in loc.
func dt(loc *time.Location, day, hh, mm, ss int) time.Time {
	return time.Date(2026, 12, day, hh, mm, ss, 0, loc)
}

func (h *harness) idle() {
	h.reply = func(duty uint16) PollResult {
		return PollResult{Addr: "0000ABCD", Record: rec(10, duty, 0)}
	}
}

// unplugged makes the board report no vehicle.
func (h *harness) unplugged() {
	h.reply = func(duty uint16) PollResult {
		return PollResult{Addr: "0000ABCD", Record: rec(6, duty, 0)}
	}
}

// runTo ticks every step while the wall clock is before target.
func (h *harness) runTo(target time.Time, step time.Duration) {
	for h.wallNow().Before(target) {
		h.tick()
		h.advance(step)
	}
}

// costHarness starts a trusted harness in mode with the wall clock at wall once the start-up hold-off
// has run. The car is idle.
func costHarness(t *testing.T, mode model.Mode, wall time.Time, mut ...func(*model.Settings)) *harness {
	t.Helper()
	s := settings(mode, false)
	for _, m := range mut {
		m(&s)
	}
	h := newHarness(t, s, nil)
	h.wall = wall.Add(-16 * time.Second)
	h.idle()
	h.pastStartup()
	return h
}

func withRates(peak, off float64) func(*model.Settings) {
	return func(s *model.Settings) {
		s.Tariff.PeakRate, s.Tariff.PeakSet = peak, true
		s.Tariff.OffPeakRate, s.Tariff.OffPeakSet = off, true
	}
}

func withRule(on bool) func(*model.Settings) {
	return func(s *model.Settings) { s.Tariff.SixHourRule = on }
}

func (h *harness) entry(at time.Time) model.LogEntry {
	h.t.Helper()
	for _, e := range h.entries {
		if e.Start == at.Unix() {
			return e
		}
	}
	h.t.Fatalf("no entry for %s (have %d entries)", at.UTC().Format(time.RFC3339), len(h.entries))
	return model.LogEntry{}
}

func (h *harness) setList(ws ...model.Window) {
	h.t.Helper()
	l, err := model.NewDispatchList(ws)
	if err != nil {
		h.t.Fatal(err)
	}
	h.do(model.SetDispatches{List: l})
}

func win(from, to time.Time) model.Window { return model.Window{Start: from.Unix(), End: to.Unix()} }

// kwhPerMin is the energy of the simulated car in one minute.
func kwhPerMin(h *harness) float64 { return h.c.power(rec(12, 0x215, 320)) / 1000 / 60 }

func sumKWh(es []model.LogEntry) float64 {
	s := 0.0
	for _, e := range es {
		s += e.KWh
	}
	return s
}

func near(a, b, tol float64) bool { return math.Abs(a-b) <= tol }

func (h *harness) errLogs() int {
	n := 0
	for _, l := range h.logs {
		if l.Level == logx.Error {
			n++
		}
	}
	return n
}

// ---- 8.2 tests ----

func TestF2_4_SplitOnTheHalfHour(t *testing.T) {
	h := costHarness(t, model.ModeOn, dt(time.UTC, 2, 10, 28, 0))
	h.runTo(dt(time.UTC, 2, 10, 29, 0), 2*time.Second)
	h.car()
	h.runTo(dt(time.UTC, 2, 11, 1, 0), 2*time.Second)
	h.idle()
	h.runTo(dt(time.UTC, 2, 11, 31, 0), 2*time.Second)
	if len(h.entries) != 3 {
		t.Fatalf("%d entries, want 3: %+v", len(h.entries), h.entries)
	}
	tick := kwhPerMin(h) / 30 // one 2 s tick
	for i, w := range []struct {
		start time.Time
		min   float64
	}{{dt(time.UTC, 2, 10, 0, 0), 1}, {dt(time.UTC, 2, 10, 30, 0), 30}, {dt(time.UTC, 2, 11, 0, 0), 1}} {
		e := h.entries[i]
		if e.Start != w.start.Unix() || !near(e.KWh, w.min*kwhPerMin(h), 1.5*tick) {
			t.Errorf("entry %d: %+v, want start %s and %.0f min", i, e, w.start.Format("15:04"), w.min)
		}
	}
	cs, _ := h.c.Cost()
	if !near(sumKWh(h.entries)+cs.Open.KWh+cs.UntimedKWh, h.c.Settings().EnergyTotalKWh, 1e-9) {
		t.Errorf("entries sum %v, total %v", sumKWh(h.entries), h.c.Settings().EnergyTotalKWh)
	}
}

func TestF2_4_ClockChangeDays(t *testing.T) {
	london, err := time.LoadLocation("Europe/London")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		date string
		want int
	}{{"2027-03-28", 46}, {"2027-10-31", 50}} {
		day, _ := time.ParseInLocation("2006-01-02", c.date, london)
		h := costHarness(t, model.ModeOn, day)
		h.car()
		h.runTo(day.AddDate(0, 0, 1).Add(time.Minute), 20*time.Second)
		n := 0
		for _, e := range h.entries {
			if time.Unix(e.Start, 0).In(london).Format("2006-01-02") == c.date {
				n++
			}
		}
		if n != c.want {
			t.Errorf("%s: %d entries, want %d", c.date, n, c.want)
		}
		if h.errLogs() != 0 {
			t.Errorf("%s: ERR logs %v", c.date, h.logs)
		}
	}
}

// blockEntry charges for a minute in the half-hour block starting at hh:mm local on 2 December in
// loc, mode On, and returns that block's entry.
func blockEntry(t *testing.T, loc *time.Location, hh, mm int, mut ...func(*model.Settings)) model.LogEntry {
	t.Helper()
	start := dt(loc, 2, hh, mm, 0)
	h := costHarness(t, model.ModeOn, start.Add(-time.Minute), mut...)
	h.runTo(start.Add(10*time.Second), 2*time.Second)
	h.car()
	h.runTo(start.Add(70*time.Second), 2*time.Second)
	h.idle()
	h.runTo(start.Add(31*time.Minute), 2*time.Second)
	if len(h.entries) != 1 {
		t.Fatalf("%d entries", len(h.entries))
	}
	return h.entries[0]
}

func TestF2_5_BandTable(t *testing.T) {
	plus1 := time.FixedZone("+01:00", 3600)
	for _, c := range []struct {
		hh, mm   int
		from, to uint16 // 0, 0: the default window
		offPeak  bool
		std      bool
	}{
		{23, 0, 0, 0, false, false}, {23, 30, 0, 0, true, true}, {5, 0, 0, 0, true, true}, {5, 30, 0, 0, false, false},
		{23, 30, 23*60 + 45, 5*60 + 15, true, true}, {5, 0, 23*60 + 45, 5*60 + 15, true, true},
		{23, 0, 23*60 + 45, 5*60 + 15, false, false}, {5, 30, 23*60 + 45, 5*60 + 15, false, false},
		{12, 0, 600, 600, false, false}, {10, 0, 600, 600, false, false}, // start == end: never standard
	} {
		e := blockEntry(t, plus1, c.hh, c.mm, func(s *model.Settings) {
			if c.from != 0 || c.to != 0 {
				s.Tariff.OffPeakStart, s.Tariff.OffPeakEnd = c.from, c.to
			}
		})
		if e.OffPeak != c.offPeak || e.Standard != c.std || e.Dispatch || e.OverCap || e.Untimed {
			t.Errorf("%02d:%02d window %d-%d: %+v", c.hh, c.mm, c.from, c.to, e)
		}
	}
	// Dispatch 14:05-14:20, held since 13:50: the block 14:00 is off-peak with flag d although the
	// window was pruned at 14:20.
	d := func(day int, hh, mm, ss int) time.Time { return dt(time.UTC, day, hh, mm, ss) }
	run := func(list func(h *harness), rates bool) *harness {
		var mut []func(*model.Settings)
		if rates {
			mut = append(mut, withRates(0.3, 0.07))
		}
		h := costHarness(t, model.ModeOn, d(2, 13, 49, 0), mut...)
		list(h)
		return h
	}
	finish := func(h *harness) {
		h.runTo(d(2, 14, 7, 0), 2*time.Second)
		h.car()
		h.runTo(d(2, 14, 9, 0), 2*time.Second)
		h.idle()
		h.runTo(d(2, 14, 31, 0), 2*time.Second)
	}
	w := win(d(2, 14, 5, 0), d(2, 14, 20, 0))
	h := run(func(h *harness) { h.setList(w) }, false)
	finish(h)
	if e := h.entry(d(2, 14, 0, 0)); !e.OffPeak || !e.Dispatch || e.Standard {
		t.Errorf("held window: %+v", e)
	}
	// Cancelled at 14:02 (a list without it): peak.
	h = run(func(h *harness) { h.setList(w) }, false)
	h.runTo(d(2, 14, 2, 0), 2*time.Second)
	h.setList()
	finish(h)
	if e := h.entry(d(2, 14, 0, 0)); e.OffPeak || e.Dispatch {
		t.Errorf("cancelled window: %+v", e)
	}
	// A list that arrives at 14:21 containing 14:05-14:20: off-peak.
	h = run(func(h *harness) {}, false)
	h.runTo(d(2, 14, 7, 0), 2*time.Second)
	h.car()
	h.runTo(d(2, 14, 9, 0), 2*time.Second)
	h.idle()
	h.runTo(d(2, 14, 21, 0), 2*time.Second)
	h.setList(w)
	h.runTo(d(2, 14, 31, 0), 2*time.Second)
	if e := h.entry(d(2, 14, 0, 0)); !e.OffPeak || !e.Dispatch {
		t.Errorf("late list: %+v", e)
	}
	// Rates changed at 14:25: the block is priced at the new rate.
	h = run(func(h *harness) { h.setList(w) }, true)
	h.runTo(d(2, 14, 7, 0), 2*time.Second)
	h.car()
	h.runTo(d(2, 14, 9, 0), 2*time.Second)
	h.idle()
	h.runTo(d(2, 14, 25, 0), 2*time.Second)
	h.do(model.SetRate{Value: 0.10})
	h.runTo(d(2, 14, 31, 0), 2*time.Second)
	e := h.entry(d(2, 14, 0, 0))
	if !e.Priced || e.Rate != 0.10 || e.Cost != math.Round(e.KWh*0.10*1e4)/1e4 {
		t.Errorf("rate change: %+v", e)
	}
}

func TestF2_5_DispatchMarkWithoutEnergy(t *testing.T) {
	d := func(hh, mm, ss int) time.Time { return dt(time.UTC, 2, hh, mm, ss) }
	h := costHarness(t, model.ModeOn, d(14, 5, 0))
	h.setList(win(d(14, 10, 0), d(14, 25, 0)))
	h.runTo(d(14, 27, 0), 2*time.Second)
	h.car()
	h.runTo(d(14, 28, 0), 2*time.Second)
	h.idle()
	h.runTo(d(14, 31, 0), 2*time.Second)
	if e := h.entry(d(14, 0, 0)); !e.OffPeak || !e.Dispatch {
		t.Errorf("block opened after the window: %+v", e)
	}
}

func TestF2_11_UnknownDispatchIsPeak(t *testing.T) {
	h := costHarness(t, model.ModeOn, dt(time.UTC, 2, 13, 59, 0))
	h.runTo(dt(time.UTC, 2, 14, 0, 0), 2*time.Second)
	h.car()
	h.runTo(dt(time.UTC, 2, 14, 30, 0), 2*time.Second)
	h.idle()
	h.runTo(dt(time.UTC, 2, 14, 32, 0), 2*time.Second)
	if e := h.entry(dt(time.UTC, 2, 14, 0, 0)); e.OffPeak || e.Dispatch || e.Standard {
		t.Errorf("%+v", e)
	}
}

// blocks checks the entries of the half-hours from..from+n-1 blocks against pred.
func (h *harness) blocks(from time.Time, n int, what string, pred func(model.LogEntry) bool) {
	h.t.Helper()
	for i := 0; i < n; i++ {
		at := from.Add(time.Duration(i) * config.BlockLength)
		if e := h.entry(at); !pred(e) {
			h.t.Errorf("%s: block %s: %+v", what, at.Format("15:04"), e)
		}
	}
}

func offPeakUncapped(e model.LogEntry) bool { return e.OffPeak && !e.OverCap }
func peakCapped(e model.LogEntry) bool      { return !e.OffPeak && e.OverCap }

// nightRun is a mode On run on the evening of 2 December (UTC): a dispatch window 20:00-23:30, then the
// standard window. The car charges from chargeFrom to 04:00 the next morning.
func nightRun(t *testing.T, rule bool, chargeFrom time.Time, evening bool, at3 func(h *harness)) *harness {
	t.Helper()
	d := func(day, hh, mm, ss int) time.Time { return dt(time.UTC, day, hh, mm, ss) }
	h := costHarness(t, model.ModeOn, d(2, 17, 59, 0), withRule(rule))
	h.setList(win(d(2, 20, 0, 0), d(2, 23, 30, 0)))
	if evening {
		h.runTo(d(2, 18, 0, 0), 20*time.Second)
		h.car()
		h.runTo(d(2, 19, 0, 0), 20*time.Second)
		h.idle()
	}
	h.runTo(chargeFrom, 20*time.Second)
	h.car()
	if at3 != nil {
		h.runTo(d(3, 3, 0, 10), 20*time.Second)
		at3(h)
	}
	h.runTo(d(3, 4, 0, 0), 20*time.Second)
	h.idle()
	h.runTo(d(3, 4, 40, 0), 20*time.Second)
	return h
}

func TestF2_6_SixHourRule(t *testing.T) {
	d := func(day, hh, mm, ss int) time.Time { return dt(time.UTC, day, hh, mm, ss) }
	t.Run("a", func(t *testing.T) {
		h := nightRun(t, true, d(2, 19, 50, 0), false, nil)
		if e := h.entry(d(2, 19, 30, 0)); e.OffPeak || e.OverCap || e.Dispatch {
			t.Errorf("19:30: %+v", e)
		}
		h.blocks(d(2, 20, 0, 0), 12, "20:00-01:30", offPeakUncapped)
		h.blocks(d(3, 2, 0, 0), 4, "02:00 on", peakCapped)
	})
	t.Run("b", func(t *testing.T) {
		h := nightRun(t, true, d(2, 20, 2, 0), false, nil)
		h.blocks(d(2, 20, 0, 0), 13, "20:00-02:00", offPeakUncapped)
		h.blocks(d(3, 2, 30, 0), 3, "02:30 on", peakCapped)
	})
	t.Run("c", func(t *testing.T) {
		h := costHarness(t, model.ModeOn, d(2, 5, 59, 0), withRule(true))
		h.setList(win(d(2, 6, 0, 0), d(2, 13, 0, 0)))
		h.runTo(d(2, 6, 0, 0), 20*time.Second)
		h.car()
		h.runTo(d(2, 13, 0, 0), 20*time.Second)
		h.idle()
		h.runTo(d(2, 13, 40, 0), 20*time.Second)
		h.blocks(d(2, 6, 0, 0), 12, "06:00-11:30", offPeakUncapped)
		h.blocks(d(2, 12, 0, 0), 2, "12:00 on (new counting day)", offPeakUncapped)
	})
	t.Run("d", func(t *testing.T) {
		h := nightRun(t, false, d(2, 19, 50, 0), false, nil)
		h.blocks(d(2, 20, 0, 0), 16, "rule off", offPeakUncapped)
	})
	t.Run("e", func(t *testing.T) {
		h := costHarness(t, model.ModeTimer, d(2, 23, 0, 0), withRule(true), func(s *model.Settings) {
			s.Timers[0] = tm(true, 1410, 330)
		})
		h.car()
		h.runTo(d(3, 6, 0, 0), 20*time.Second)
		h.blocks(d(2, 23, 30, 0), 12, "timer night", offPeakUncapped)
		if cs, _ := h.c.Cost(); cs.CapSeconds < 21500 || cs.CapSeconds > 21600 {
			t.Errorf("CapSeconds %v at 06:00", cs.CapSeconds)
		}
	})
	t.Run("f", func(t *testing.T) {
		h := costHarness(t, model.ModeTimer, d(2, 23, 0, 0), withRule(true), func(s *model.Settings) {
			s.Timers[0], s.Timers[1] = tm(true, 1410, 150), tm(true, 480, 720)
		})
		h.setList(win(d(3, 8, 0, 0), d(3, 12, 0, 0)))
		h.car()
		h.runTo(d(3, 12, 40, 0), 20*time.Second)
		h.blocks(d(2, 23, 30, 0), 6, "23:30-02:00", offPeakUncapped)
		h.blocks(d(3, 8, 0, 0), 6, "08:00-10:30", offPeakUncapped)
		h.blocks(d(3, 11, 0, 0), 2, "11:00 and 11:30", peakCapped)
	})
	t.Run("g", func(t *testing.T) {
		h := nightRun(t, true, d(2, 19, 50, 0), true, nil)
		h.blocks(d(2, 18, 0, 0), 2, "evening", func(e model.LogEntry) bool { return !e.OffPeak && !e.OverCap })
		h.blocks(d(2, 20, 0, 0), 12, "20:00-01:30", offPeakUncapped)
		h.blocks(d(3, 2, 0, 0), 4, "02:00 on", peakCapped)
	})
	t.Run("h", func(t *testing.T) {
		h := costHarness(t, model.ModeOn, d(2, 11, 59, 0), withRule(true))
		h.setList(win(d(2, 12, 0, 0), d(3, 12, 0, 0)))
		h.reply = func(duty uint16) PollResult {
			if h.wall.Add(h.now.Sub(t0)).Unix()%1800 < 600 {
				return PollResult{Addr: "0000ABCD", Record: rec(12, duty, 320)}
			}
			return PollResult{Addr: "0000ABCD", Record: rec(10, duty, 0)}
		}
		h.runTo(d(3, 6, 40, 0), 20*time.Second)
		h.blocks(d(2, 12, 0, 0), 36, "blocks 1-36", offPeakUncapped)
		if e := h.entry(d(3, 6, 0, 0)); !e.OverCap || e.OffPeak {
			t.Errorf("block 37: %+v", e)
		}
	})
	t.Run("i", func(t *testing.T) {
		h := nightRun(t, false, d(2, 19, 50, 0), false, func(h *harness) { h.do(model.SetSixHourRule{On: true}) })
		h.blocks(d(2, 20, 0, 0), 14, "20:00-02:30 (closed with the rule off)", offPeakUncapped)
		h.blocks(d(3, 3, 0, 0), 2, "03:00 and 03:30", peakCapped)
	})
}

func TestF2_6_SixHoursWithUnevenTicks(t *testing.T) {
	d := func(hh, mm, ss int) time.Time { return dt(time.UTC, 2, hh, mm, ss) }
	h := costHarness(t, model.ModeOn, d(11, 30, 3), withRule(true))
	h.setList(win(d(12, 0, 0), d(20, 0, 0)))
	h.runTo(d(11, 50, 0), 7*time.Second)
	h.car()
	prev := 0.0
	for h.wallNow().Before(d(18, 40, 0)) {
		h.tick()
		h.advance(7 * time.Second)
		cs, _ := h.c.Cost()
		if cs.CapSeconds-prev > 1800 {
			t.Fatalf("a block added %v s to the counter", cs.CapSeconds-prev)
		}
		prev = cs.CapSeconds
	}
	if e := h.entry(d(11, 30, 0)); e.OffPeak {
		t.Errorf("11:30: %+v", e)
	}
	h.blocks(d(12, 0, 0), 12, "12:00-17:30", offPeakUncapped)
	if e := h.entry(d(18, 0, 0)); !e.OverCap {
		t.Errorf("18:00: %+v", e)
	}
}

// pd40Run runs one case of TestF2_6_SixHourRuleNeverAffectsCharging and returns the harness and the
// duty of every tick with its wall time.
type dutyAt struct {
	at   time.Time
	duty uint16
}

func pd40Run(t *testing.T, which string, rule bool) (*harness, []dutyAt) {
	t.Helper()
	d := func(day, hh, mm, ss int) time.Time { return dt(time.UTC, day, hh, mm, ss) }
	mut := []func(*model.Settings){withRates(0.3, 0.07), withRule(rule)}
	mode := model.ModeTimer
	switch which {
	case "a":
		mut = append(mut, func(s *model.Settings) {
			s.Timers[0] = tm(true, 21*60, 6*60)
			s.Tariff.OffPeakStart, s.Tariff.OffPeakEnd = 21*60, 6*60
		})
	case "b":
		mode = model.ModeSmart
	}
	h := costHarness(t, mode, d(2, 20, 50, 0), mut...)
	h.car()
	if which != "a" {
		h.setList(win(d(2, 21, 0, 0), d(3, 6, 0, 0)))
	}
	var out []dutyAt
	boosted := false
	for h.wallNow().Before(d(3, 6, 10, 0)) {
		if which == "c" && !boosted && !h.wallNow().Before(d(2, 21, 0, 0)) {
			h.do(model.SetBoost{On: true})
			boosted = true
		}
		duty, _ := h.tick()
		out = append(out, dutyAt{h.wallNow(), duty})
		h.advance(20 * time.Second)
	}
	return h, out
}

func TestF2_6_SixHourRuleNeverAffectsCharging(t *testing.T) {
	d := func(day, hh, mm, ss int) time.Time { return dt(time.UTC, day, hh, mm, ss) }
	for _, which := range []string{"a", "b", "c"} {
		hOff, off := pd40Run(t, which, false)
		hOn, on := pd40Run(t, which, true)
		if !slices.Equal(off, on) {
			t.Fatalf("case %s: the duty differs between the runs", which)
		}
		for _, x := range on {
			switch {
			case !x.at.Before(d(2, 21, 1, 0)) && (which == "c" || x.at.Before(d(3, 6, 0, 0))):
				if x.duty != 0x215 {
					t.Fatalf("case %s: duty %#x at %s", which, x.duty, x.at.Format("15:04:05"))
				}
			case which != "c" && !x.at.Before(d(3, 6, 1, 0)):
				if x.duty != 0 {
					t.Fatalf("case %s: duty %#x at %s", which, x.duty, x.at.Format("15:04:05"))
				}
			}
		}
		if len(hOff.entries) != len(hOn.entries) {
			t.Fatalf("case %s: %d and %d entries", which, len(hOff.entries), len(hOn.entries))
		}
		for i := range hOff.entries {
			a, b := hOff.entries[i], hOn.entries[i]
			if a.Start != b.Start || !near(a.KWh, b.KWh, 1e-9) {
				t.Errorf("case %s: entry %d differs: %+v and %+v", which, i, a, b)
			}
		}
		if hOff.c.Settings().EnergyTotalKWh != hOn.c.Settings().EnergyTotalKWh {
			t.Errorf("case %s: energy %v and %v", which, hOff.c.Settings().EnergyTotalKWh, hOn.c.Settings().EnergyTotalKWh)
		}
		hOff.blocks(d(2, 21, 0, 0), 18, "rule off, case "+which, offPeakUncapped)
		hOn.blocks(d(2, 21, 0, 0), 12, "rule on, 21:00-02:30, case "+which, offPeakUncapped)
		hOn.blocks(d(3, 3, 0, 0), 6, "rule on, 03:00-05:30, case "+which, peakCapped)
		if cs, _ := hOn.c.Cost(); cs.PeakCost <= 0 {
			t.Errorf("case %s: PeakCost %v", which, cs.PeakCost)
		}
	}
}

func TestF2_7_SameInEveryMode(t *testing.T) {
	d := func(hh, mm, ss int) time.Time { return dt(time.UTC, 2, hh, mm, ss) }
	run := func(mode model.Mode, boost bool) []model.LogEntry {
		h := costHarness(t, mode, d(13, 55, 0), withRates(0.3, 0.07), func(s *model.Settings) {
			if mode == model.ModeTimer && !boost {
				s.Timers[0] = tm(true, 14*60, 15*60)
			}
		})
		h.setList(win(d(14, 0, 0), d(15, 0, 0)))
		h.runTo(d(14, 0, 0), 2*time.Second)
		h.car()
		if boost {
			h.do(model.SetBoost{On: true})
		}
		h.runTo(d(15, 0, 0), 2*time.Second)
		h.idle()
		h.do(model.SetMode{Mode: model.ModeOff})
		h.runTo(d(15, 31, 0), 2*time.Second)
		return h.entries
	}
	ref := run(model.ModeOn, false)
	if len(ref) != 2 || !ref[0].OffPeak || ref[0].KWh <= 0 {
		t.Fatalf("reference: %+v", ref)
	}
	for name, es := range map[string][]model.LogEntry{
		"Timer": run(model.ModeTimer, false), "Smart": run(model.ModeSmart, false), "Timer with Boost": run(model.ModeTimer, true),
	} {
		if len(es) != len(ref) {
			t.Errorf("%s: %d entries", name, len(es))
			continue
		}
		for i := range es {
			a, b := es[i], ref[i]
			if !near(a.KWh, b.KWh, 1e-9) {
				t.Errorf("%s: entry %d energy %v, On %v", name, i, a.KWh, b.KWh)
			}
			a.KWh, b.KWh = 0, 0
			a.Cost, b.Cost = math.Round(a.Cost*1e3), math.Round(b.Cost*1e3)
			if a != b {
				t.Errorf("%s: entry %d %+v, On %+v", name, i, a, b)
			}
		}
	}
}

func TestF2_8_NoRates(t *testing.T) {
	d := func(hh, mm, ss int) time.Time { return dt(time.UTC, 2, hh, mm, ss) }
	h := costHarness(t, model.ModeOn, d(9, 59, 0))
	h.car()
	known := func() bool { return h.c.Snapshot(h.now).SessionCostKnown }
	h.runTo(d(11, 0, 30), 20*time.Second)
	if known() {
		t.Error("session cost known without rates")
	}
	h.do(model.SetRate{Peak: true, Value: 0.3}) // only one rate
	h.runTo(d(12, 0, 30), 20*time.Second)
	if known() {
		t.Error("session cost known with one rate")
	}
	h.do(model.SetRate{Value: 0.07})
	h.runTo(d(13, 1, 0), 20*time.Second)
	for _, at := range []time.Time{d(10, 0, 0), d(10, 30, 0), d(11, 0, 0), d(11, 30, 0)} {
		if e := h.entry(at); e.Priced || e.Cost != 0 || e.KWh <= 0 {
			t.Errorf("%s: %+v", at.Format("15:04"), e)
		}
	}
	later := 0.0
	for _, at := range []time.Time{d(12, 0, 0), d(12, 30, 0)} {
		e := h.entry(at)
		if !e.Priced || e.Cost <= 0 {
			t.Errorf("%s: %+v", at.Format("15:04"), e)
		}
		later += e.Cost
	}
	cs, _ := h.c.Cost()
	if !near(cs.OffPeakCost+cs.PeakCost, later, 1e-9) || cs.PeakKWh <= 0 {
		t.Errorf("cost totals %+v, want %v", cs, later)
	}
}

func TestF2_4_UntimedEnergy(t *testing.T) {
	d := func(hh, mm, ss int) time.Time { return dt(time.UTC, 2, hh, mm, ss) }
	h := costHarness(t, model.ModeOn, d(1, 40, 0))
	h.trusted = false
	h.car()
	h.runTo(d(1, 50, 0), 20*time.Second)
	cs, _ := h.c.Cost()
	if cs.UntimedKWh <= 0 || cs.Open.Start != 0 || len(h.entries) != 0 {
		t.Fatalf("untrusted: %+v, %d entries", cs, len(h.entries))
	}
	h.trusted = true
	h.wall = h.wall.Add(20 * time.Minute) // 02:10 by the wall clock
	h.runTo(d(2, 40, 0), 20*time.Second)
	e := h.entry(d(2, 0, 0))
	if !e.Untimed || e.OffPeak || e.Standard != true || e.KWh <= cs.UntimedKWh {
		t.Errorf("block 02:00: %+v", e)
	}
	n := 0
	for _, l := range h.logs {
		if l.Level == logx.Warn && strings.Contains(l.Msg, "untimed energy") {
			n++
		}
	}
	if n != 1 {
		t.Errorf("%d untimed WRN lines", n)
	}
	// Trust never returns: it stays untimed.
	u := costHarness(t, model.ModeOn, d(1, 40, 0))
	u.trusted = false
	u.car()
	u.runTo(d(3, 0, 0), 20*time.Second)
	cs, _ = u.c.Cost()
	if !near(cs.UntimedKWh, u.c.Settings().EnergyTotalKWh, 1e-9) || cs.Open.Start != 0 || len(u.entries) != 0 {
		t.Errorf("never trusted: %+v", cs)
	}
}

func TestF2_4_ClockSteps(t *testing.T) {
	d := func(hh, mm, ss int) time.Time { return dt(time.UTC, 2, hh, mm, ss) }
	increasing := func(h *harness) {
		t.Helper()
		for i := 1; i < len(h.entries); i++ {
			if h.entries[i].Start <= h.entries[i-1].Start {
				t.Errorf("starts not increasing: %d then %d", h.entries[i-1].Start, h.entries[i].Start)
			}
		}
	}
	// Back 10 minutes inside a block: the same block continues.
	h := costHarness(t, model.ModeOn, d(10, 14, 0))
	h.car()
	h.runTo(d(10, 15, 0), 20*time.Second)
	open := func() model.Block { cs, _ := h.c.Cost(); return cs.Open }
	b0 := open()
	h.wall = h.wall.Add(-10 * time.Minute)
	h.runTo(d(10, 8, 0), 20*time.Second)
	if open().Start != b0.Start || len(h.entries) != 0 {
		t.Errorf("back 10 min: %+v then %+v", b0, open())
	}
	// Back 45 minutes: energy stays in the open block until the wall clock passes its end.
	h = costHarness(t, model.ModeOn, d(10, 39, 0))
	h.car()
	h.runTo(d(10, 40, 0), 20*time.Second)
	b0 = open()
	h.wall = h.wall.Add(-45 * time.Minute) // 09:55
	h.runTo(d(10, 59, 0), 20*time.Second)
	if open().Start != b0.Start || open().KWh <= b0.KWh || len(h.entries) != 0 {
		t.Errorf("back 45 min: %+v then %+v", b0, open())
	}
	h.runTo(d(11, 5, 0), 20*time.Second)
	if len(h.entries) != 1 || h.entries[0].Start != d(10, 30, 0).Unix() {
		t.Errorf("after passing the end: %+v", h.entries)
	}
	increasing(h)
	// Forward 3 hours: the open block closes on the next tick and energy goes to the new half-hour.
	h = costHarness(t, model.ModeOn, d(10, 39, 0))
	h.car()
	h.runTo(d(10, 40, 0), 20*time.Second)
	h.wall = h.wall.Add(3 * time.Hour)
	h.runTo(d(13, 41, 0), 20*time.Second)
	if len(h.entries) != 1 || h.entries[0].Start != d(10, 30, 0).Unix() || open().Start != d(13, 30, 0).Unix() {
		t.Errorf("forward 3 h: entries %+v, open %+v", h.entries, open())
	}
	increasing(h)
	// Back 45 minutes with no block open, to before the last closed block (start L).
	h = costHarness(t, model.ModeOn, d(9, 59, 0))
	h.runTo(d(10, 0, 0), 20*time.Second)
	h.car()
	h.runTo(d(10, 20, 0), 20*time.Second)
	h.idle()
	h.runTo(d(10, 40, 0), 20*time.Second)
	if len(h.entries) != 1 || open().Start != 0 {
		t.Fatalf("setup: %+v, open %+v", h.entries, open())
	}
	h.wall = h.wall.Add(-45 * time.Minute) // 09:55
	h.car()
	for _, at := range []time.Time{d(10, 0, 0), d(10, 29, 40)} {
		h.runTo(at.Add(20*time.Second), 20*time.Second)
		cs, _ := h.c.Cost()
		if cs.Open.Start != 0 || cs.UntimedKWh <= 0 {
			t.Errorf("at %s: %+v", at.Format("15:04:05"), cs)
		}
	}
	h.runTo(d(10, 30, 20), 20*time.Second)
	cs, _ := h.c.Cost()
	if cs.Open.Start != d(10, 30, 0).Unix() || !cs.Open.Untimed || cs.UntimedKWh != 0 {
		t.Errorf("from L+30 min: %+v", cs)
	}
	increasing(h)
}

func TestF2_4_FutureBlockStart(t *testing.T) {
	d := func(hh, mm, ss int) time.Time { return dt(time.UTC, 2, hh, mm, ss) }
	count := func(h *harness, sub string) (n int) {
		for _, l := range h.logs {
			if l.Level == logx.Warn && strings.Contains(l.Msg, sub) {
				n++
			}
		}
		return n
	}
	now := d(10, 0, 0)
	cur := blockStart(now.Unix())
	// LastStart three days ahead.
	h := newHarness(t, settings(model.ModeOn, false), nil)
	h.wall, h.reply = now, nil
	h.idle()
	h.c.RestoreCost(model.CostState{LastStart: cur + 3*86400}, nil)
	h.tick()
	if !h.c.TakeSweep() || h.c.TakeSweep() {
		t.Error("TakeSweep: want true once, then false")
	}
	h.advance(2 * time.Second)
	h.pastStartup()
	h.car()
	h.runTo(d(10, 50, 0), 20*time.Second)
	if n := count(h, "more than a day ahead"); n != 1 {
		t.Errorf("%d WRN lines", n)
	}
	if len(h.entries) != 1 || h.entries[0].Start != cur || h.entries[0].Untimed {
		t.Errorf("entries %+v", h.entries)
	}
	// An open block three days ahead holding 1 kWh.
	h = newHarness(t, settings(model.ModeOn, false), nil)
	h.wall = now
	h.idle()
	h.c.RestoreCost(model.CostState{Open: model.Block{Start: cur + 3*86400, KWh: 1}}, nil)
	h.runStep(time.Minute, 20*time.Second)
	h.runTo(d(10, 50, 0), 20*time.Second)
	if len(h.entries) != 1 || !h.entries[0].Untimed || h.entries[0].KWh < 1 || h.entries[0].Start != cur {
		t.Errorf("open block ahead: %+v", h.entries)
	}
	// LastStart 23 h ahead: no WRN, the energy is untimed.
	h = newHarness(t, settings(model.ModeOn, false), nil)
	h.wall = now
	h.car()
	h.c.RestoreCost(model.CostState{LastStart: cur + 23*3600}, nil)
	h.runStep(5*time.Minute, 20*time.Second)
	if cs, _ := h.c.Cost(); count(h, "more than a day ahead") != 0 || cs.UntimedKWh <= 0 || cs.Open.Start != 0 {
		t.Errorf("23 h ahead: %+v", cs)
	}
	// Queued entries.
	h = newHarness(t, settings(model.ModeOn, false), nil)
	h.wall, h.noDrain = now, true
	h.idle()
	q := []model.LogEntry{{Start: cur - 7200, KWh: 1}, {Start: cur + 20*3600, KWh: 1}, {Start: cur + 3*86400, KWh: 1}}
	h.c.RestoreCost(model.CostState{LastStart: q[2].Start}, q)
	h.tick()
	cs, left := h.c.Cost()
	if len(left) != 1 || left[0].Start != cur-7200 || cs.LastStart != cur-1800 {
		t.Errorf("queue %+v, LastStart %d (want %d)", left, cs.LastStart, cur-1800)
	}
	if !h.hasLog(logx.Warn, "(2 entries waiting for the log dropped)") {
		t.Errorf("logs: %+v", h.logs)
	}
}

func TestF2_10_TotalsSumHolds(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	start := dt(time.UTC, 2, 6, 0, 0)
	h := costHarness(t, model.ModeOn, start)
	h.car()
	const ticks = 48 * 3600 / 20
	var untrustedUntil int
	charging := true
	for i := 0; i < ticks; i++ {
		switch {
		case i == 3000:
			h.wall = h.wall.Add(3 * 24 * time.Hour)
		case i == 3600:
			h.wall = h.wall.Add(-3 * 24 * time.Hour)
		case rng.IntN(700) == 0:
			steps := []time.Duration{-10 * time.Minute, -45 * time.Minute, 3 * time.Hour, 20 * time.Minute}
			h.wall = h.wall.Add(steps[rng.IntN(len(steps))])
		}
		if rng.IntN(60) == 0 {
			charging = !charging
			if charging {
				h.car()
			} else {
				h.idle()
			}
		}
		if untrustedUntil == 0 && rng.IntN(200) == 0 {
			h.trusted, untrustedUntil = false, i+5+rng.IntN(60)
		} else if untrustedUntil != 0 && i >= untrustedUntil {
			h.trusted, untrustedUntil = true, 0
		}
		if rng.IntN(100) == 0 {
			var ws []model.Window
			for k := rng.IntN(4); k > 0; k-- {
				s := h.wallNow().Add(time.Duration(rng.IntN(7200)-1800) * time.Second)
				ws = append(ws, win(s, s.Add(time.Duration(300+rng.IntN(5400))*time.Second)))
			}
			if l, err := model.NewDispatchList(ws); err == nil {
				h.do(model.SetDispatches{List: l})
			}
		}
		h.tick()
		h.advance(20 * time.Second)
		cs, _ := h.c.Cost()
		sum := cs.OffPeakKWh + cs.PeakKWh + cs.Open.KWh + cs.UntimedKWh
		if rise := h.c.Settings().EnergyTotalKWh; !near(sum, rise, 1e-9) {
			t.Fatalf("tick %d: parts %v, total %v", i, sum, rise)
		}
	}
	if len(h.entries) < 10 || h.c.Settings().EnergyTotalKWh <= 0 {
		t.Errorf("the run did too little: %d entries", len(h.entries))
	}
}

func TestF2_12_SessionCost(t *testing.T) {
	d := func(hh, mm, ss int) time.Time { return dt(time.UTC, 2, hh, mm, ss) }
	snap := func(h *harness) model.Snapshot { return h.c.Snapshot(h.now) }
	h := costHarness(t, model.ModeOn, d(13, 59, 0))
	h.runTo(d(14, 0, 0), 20*time.Second)
	h.car()
	h.runTo(d(14, 10, 0), 20*time.Second)
	if snap(h).SessionCostKnown {
		t.Error("known without rates")
	}
	// With both rates set, the open block counts at the rate of its band.
	h.runTo(d(14, 20, 0), 20*time.Second)
	h.do(model.SetRate{Peak: true, Value: 0.30})
	h.do(model.SetRate{Value: 0.07})
	h.runTo(d(14, 21, 0), 20*time.Second)
	s := snap(h)
	if !s.SessionCostKnown || !near(s.SessionCost, s.SessionKWh*0.30, 1e-9) {
		t.Errorf("open block at the peak rate: %+v", s)
	}
	// A block closes priced: still known, same value.
	h.runTo(d(14, 35, 0), 20*time.Second)
	s = snap(h)
	if !s.SessionCostKnown || !near(s.SessionCost, s.SessionKWh*0.30, 1e-9) {
		t.Errorf("after the close: %+v", s)
	}
	// Unplug and plug in again: a new session starts at 0 and is known.
	h.unplugged()
	h.runTo(d(14, 36, 0), 20*time.Second)
	h.car()
	h.runTo(d(14, 36, 20), 20*time.Second)
	if s = snap(h); !s.SessionCostKnown || s.SessionKWh > 0.1 || s.SessionCost > 0.04 {
		t.Errorf("new session: %+v", s)
	}
	// A block that closes unpriced makes the rest of the session unknown, rates or not.
	u := costHarness(t, model.ModeOn, d(14, 59, 0))
	u.runTo(d(15, 0, 0), 20*time.Second)
	u.car()
	u.runTo(d(15, 40, 0), 20*time.Second)
	u.do(model.SetRate{Peak: true, Value: 0.30})
	u.do(model.SetRate{Value: 0.07})
	u.runTo(d(16, 10, 0), 20*time.Second)
	if snap(u).SessionCostKnown {
		t.Error("known in a session with an unpriced block")
	}
	u.unplugged()
	u.runTo(d(16, 11, 0), 20*time.Second)
	u.car()
	u.runTo(d(16, 12, 0), 20*time.Second)
	if s = snap(u); !s.SessionCostKnown {
		t.Errorf("not known in the next session: %+v", s)
	}
}

func TestF2_12_PriceBand(t *testing.T) {
	d := func(hh, mm, ss int) time.Time { return dt(time.UTC, 2, hh, mm, ss) }
	band := func(h *harness) model.Band { return h.c.Snapshot(h.now).PriceBand }
	h := costHarness(t, model.ModeOff, d(13, 59, 0))
	h.trusted = false
	h.tick()
	if b := band(h); b != model.BandUnknown {
		t.Errorf("untrusted: %v", b)
	}
	h.trusted = true
	h.runTo(d(14, 4, 0), 20*time.Second)
	if b := band(h); b != model.BandPeak {
		t.Errorf("14:04: %v", b)
	}
	h.setList(win(d(14, 10, 0), d(14, 20, 0)))
	for _, c := range []struct {
		at   time.Time
		want model.Band
	}{{d(14, 9, 0), model.BandPeak}, {d(14, 12, 0), model.BandOffPeak}, {d(14, 25, 0), model.BandOffPeak}, {d(14, 31, 0), model.BandPeak}} {
		h.runTo(c.at, 20*time.Second)
		h.tick()
		if b := band(h); b != c.want {
			t.Errorf("%s: %v, want %v", c.at.Format("15:04"), b, c.want)
		}
		h.advance(20 * time.Second)
	}
	s := costHarness(t, model.ModeOff, d(23, 44, 0))
	s.runTo(d(23, 45, 0), 20*time.Second)
	s.tick()
	if b := band(s); b != model.BandOffPeak {
		t.Errorf("standard window: %v", b)
	}
	// With the rule on: peak at 21,540 s or more, off-peak below.
	day := countingDay(blockStart(d(23, 45, 0).Unix()), time.UTC)
	for _, c := range []struct {
		capS float64
		want model.Band
	}{{21540, model.BandPeak}, {21539, model.BandOffPeak}} {
		r := costHarness(t, model.ModeOff, d(23, 44, 0), withRule(true))
		r.c.RestoreCost(model.CostState{CapDay: day, CapSeconds: c.capS}, nil)
		r.runTo(d(23, 45, 0), 20*time.Second)
		r.tick()
		if b := band(r); b != c.want {
			t.Errorf("counter %v: %v, want %v", c.capS, b, c.want)
		}
	}
}

func TestF2_9_SaveOnBlockClose(t *testing.T) {
	d := func(hh, mm, ss int) time.Time { return dt(time.UTC, 2, hh, mm, ss) }
	h := costHarness(t, model.ModeOn, d(10, 29, 0))
	h.car()
	step := func() Outcome {
		_, out := h.tick()
		h.c.MarkSaved(h.now) // saved: only a closing block can ask for a save now
		h.advance(20 * time.Second)
		return out
	}
	for h.wallNow().Before(d(10, 29, 40)) {
		if out := step(); out.Save {
			t.Fatalf("save requested at %s", h.wallNow().Format("15:04:05"))
		}
	}
	step() // 10:29:40
	h.fail = true
	if out := step(); !out.Save { // 10:30:00 closes the block, and the poll fails
		t.Error("no save on the tick that closed a block")
	}
	h.fail = false
	if len(h.entries) != 1 {
		t.Errorf("%d entries", len(h.entries))
	}
	if out := step(); out.Save {
		t.Error("save on the tick after")
	}
}

func TestF2_9_UnloggedQueueBounded(t *testing.T) {
	d := func(hh, mm, ss int) time.Time { return dt(time.UTC, 2, hh, mm, ss) }
	h := costHarness(t, model.ModeOn, d(10, 0, 0))
	h.noDrain = true
	h.car()
	h.runTo(d(14, 31, 0), 20*time.Second) // blocks 10:00 to 14:00: nine closes
	_, q := h.c.Cost()
	if len(q) != config.CostUnloggedMax || q[0].Start != d(10, 30, 0).Unix() || q[len(q)-1].Start != d(14, 0, 0).Unix() {
		t.Fatalf("queue of %d, first %d", len(q), q[0].Start)
	}
	n := 0
	for _, l := range h.logs {
		if l.Level == logx.Error && strings.Contains(l.Msg, "half-hour log: entry") {
			n++
		}
	}
	if n != 1 {
		t.Errorf("%d ERR lines", n)
	}
	h.c.MarkLogged(d(12, 0, 0).Unix())
	_, q = h.c.Cost()
	if len(q) != 4 || q[0].Start != d(12, 30, 0).Unix() {
		t.Errorf("after MarkLogged: %d entries, first %d", len(q), q[0].Start)
	}
}

func TestF2_9_RestoreCost(t *testing.T) {
	c := NewCore(model.DefaultSettings(), t0, rand.New(fixedSource(1)))
	c.RestoreCost(model.CostState{LastStart: 18000, UntimedKWh: 1, Open: model.Block{Start: 18000, KWh: 2}}, nil)
	if cs, _ := c.Cost(); cs.Open != (model.Block{}) || cs.UntimedKWh != 3 {
		t.Errorf("open block at LastStart: %+v", cs)
	}
	c.RestoreCost(model.CostState{LastStart: 18000, Open: model.Block{Start: 16200, KWh: 0.5}}, nil)
	if cs, _ := c.Cost(); cs.Open.Start != 0 || cs.UntimedKWh != 0.5 {
		t.Errorf("open block before LastStart: %+v", cs)
	}
	c.RestoreCost(model.CostState{LastStart: 18000, Open: model.Block{Start: 19800, KWh: 0.5}}, nil)
	if cs, _ := c.Cost(); cs.Open.Start != 19800 || cs.UntimedKWh != 0 {
		t.Errorf("a later open block must stay: %+v", cs)
	}
	var ten []model.LogEntry
	for i := 0; i < 10; i++ {
		ten = append(ten, model.LogEntry{Start: int64(1800 * (i + 1))})
	}
	c.RestoreCost(model.CostState{}, ten)
	if _, q := c.Cost(); len(q) != 8 || q[0].Start != 1800*3 || q[7].Start != 1800*10 {
		t.Errorf("queue %+v", q)
	}
}

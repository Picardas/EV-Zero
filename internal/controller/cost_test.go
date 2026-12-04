// SPDX-License-Identifier: MIT

package controller

import (
	"errors"
	"math"
	"testing"
	"time"

	"github.com/Picardas/ev-zero/internal/model"
)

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

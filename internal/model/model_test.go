// SPDX-License-Identifier: MIT

package model

import (
	"math"
	"testing"

	"github.com/Picardas/ev-zero/internal/config"
)

func TestF1_1_ModeSmart(t *testing.T) {
	if ModeSmart.String() != "Smart" {
		t.Errorf("String = %q", ModeSmart.String())
	}
	if m, err := ParseMode("Smart", false); err != nil || m != ModeSmart {
		t.Errorf("ParseMode(Smart) = %v, %v", m, err)
	}
	if _, err := ParseMode("smart", false); err == nil {
		t.Error("ParseMode(smart, false) accepted")
	}
	if m, err := ParseMode("smart", true); err != nil || m != ModeSmart {
		t.Errorf("ParseMode(smart, true) = %v, %v", m, err)
	}
	if got := Mode(4).String(); got != "Mode(4)" {
		t.Errorf("Mode(4) = %q", got)
	}
}

func wins(n int) []Window {
	ws := make([]Window, n)
	for i := range ws {
		ws[i] = Window{Start: int64(1000 + i*100), End: int64(1050 + i*100)}
	}
	return ws
}

func TestF1_9_NewDispatchList(t *testing.T) {
	for _, n := range []int{0, 1, 16} {
		d, err := NewDispatchList(wins(n))
		if err != nil || int(d.N) != n || !d.Valid() {
			t.Errorf("%d windows: %v, N=%d, valid=%v", n, err, d.N, d.Valid())
		}
	}
	if _, err := NewDispatchList(wins(17)); err == nil || err.Error() != "17 windows, at most 16" {
		t.Errorf("17 windows: %v", err)
	}
	bad := []struct {
		name string
		ws   []Window
		want string
	}{
		{"equal", []Window{{100, 100}}, "window 1: end is not after start"},
		{"before", []Window{{100, 50}}, "window 1: end is not after start"},
		{"second of three", []Window{{10, 20}, {30, 30}, {50, 60}}, "window 2: end is not after start"},
		{"24h+1", []Window{{100, 100 + 86401}}, "window 1: longer than 24 h"},
		{"start 0", []Window{{0, 10}}, "window 1: bad start time"},
		{"end max+1", []Window{{MaxTime - 10, MaxTime + 1}}, "window 1: bad end time"},
	}
	for _, c := range bad {
		if _, err := NewDispatchList(c.ws); err == nil || err.Error() != c.want {
			t.Errorf("%s: err = %v, want %q", c.name, err, c.want)
		}
	}
	if d, err := NewDispatchList([]Window{{100, 100 + 86400}}); err != nil || !d.Valid() {
		t.Errorf("exactly 24 h: %v", err)
	}
	if d, err := NewDispatchList([]Window{{MaxTime - 10, MaxTime}}); err != nil || !d.Valid() {
		t.Errorf("end MaxTime: %v", err)
	}
	d, err := NewDispatchList([]Window{{300, 400}, {100, 200}, {100, 150}, {100, 150}, {120, 400}})
	if err != nil || !d.Valid() {
		t.Fatalf("unsorted: %v", err)
	}
	want := []Window{{100, 150}, {100, 150}, {100, 200}, {120, 400}, {300, 400}}
	got := d.Windows()
	if len(got) != len(want) {
		t.Fatalf("got %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("got %v, want %v", got, want)
			break
		}
	}
	if (DispatchList{N: 1, W: [config.MaxDispatchWindows]Window{{5, 6}}}).Valid() != true {
		t.Error("simple list not valid")
	}
	if (DispatchList{N: 2, W: [config.MaxDispatchWindows]Window{{9, 10}, {5, 6}}}).Valid() {
		t.Error("unsorted list valid")
	}
	if (DispatchList{N: 1, W: [config.MaxDispatchWindows]Window{{5, 6}, {7, 8}}}).Valid() {
		t.Error("non-zero tail valid")
	}
	big := DispatchList{N: 17}
	if big.Valid() || big.Windows() != nil || big.Active(1) || big.Prune(1) != (DispatchList{}) {
		t.Error("a list with N > 16 is not handled as empty and invalid")
	}
}

func TestF1_10_Prune(t *testing.T) {
	d, _ := NewDispatchList([]Window{{10, 100}, {50, 101}, {60, 200}})
	p := d.Prune(100)
	want, _ := NewDispatchList([]Window{{50, 101}, {60, 200}})
	if p != want {
		t.Errorf("Prune(100) = %v", p.Windows())
	}
	if p := d.Prune(99); p != d {
		t.Error("End == now+1 dropped")
	}
	if p := d.Prune(200); p != (DispatchList{}) {
		t.Errorf("all dropped = %v", p)
	}
	if p := d.Prune(5); p != d {
		t.Error("nothing dropped changed the list")
	}
}

func TestDispatchActive(t *testing.T) {
	d, _ := NewDispatchList([]Window{{100, 200}, {300, 400}})
	for _, c := range []struct {
		now  int64
		want bool
	}{{100, true}, {199, true}, {200, false}, {250, false}, {300, true}, {400, false}, {50, false}} {
		if got := d.Active(c.now); got != c.want {
			t.Errorf("Active(%d) = %v", c.now, got)
		}
	}
	if (DispatchList{}).Active(100) {
		t.Error("empty list active")
	}
}

func TestParseTime(t *testing.T) {
	const ref = 1796254200 // 2026-12-02T23:30:00Z
	for _, s := range []string{
		"2026-12-02T23:30:00Z", "2026-12-02T23:30:00+00:00", "2026-12-03T00:30:00+01:00",
		"2026-12-02T23:30:00.123456+00:00",
		"2026-12-02T23:30:00.12345678901234+00:00", // 40 bytes: the longest accepted
	} {
		if v, err := ParseTime(s); err != nil || v != ref {
			t.Errorf("ParseTime(%q) = %d, %v", s, v, err)
		}
	}
	for _, s := range []string{
		"2026-12-02T23:30:00", "2026-12-02 23:30:00Z", "",
		"2026-12-02T23:30:00.123456789012345+00:00", // 41 bytes: valid RFC 3339, over the limit
		"1969-12-31T23:59:59Z", "9999-12-31T23:00:00-02:00",
	} {
		if _, err := ParseTime(s); err == nil {
			t.Errorf("ParseTime(%q) accepted", s)
		}
	}
	if v, err := ParseTime("9999-12-31T23:59:59Z"); err != nil || v != MaxTime {
		t.Errorf("MaxTime = %d, %v", v, err)
	}
	if got := FormatTime(ref); got != "2026-12-02T23:30:00Z" {
		t.Errorf("FormatTime = %q", got)
	}
	for _, v := range []int64{1, 1e9, MaxTime} {
		if got, err := ParseTime(FormatTime(v)); err != nil || got != v {
			t.Errorf("round trip %d = %d, %v", v, got, err)
		}
	}
}

func TestParseWindow(t *testing.T) {
	w, err := ParseWindow("2026-12-02T23:30:00Z/2026-12-03T05:30:00Z")
	if err != nil || w.End-w.Start != 6*3600 {
		t.Fatalf("ParseWindow = %v, %v", w, err)
	}
	if got, err := ParseWindow(w.String()); err != nil || got != w {
		t.Errorf("round trip = %v, %v", got, err)
	}
	for _, s := range []string{"2026-12-02T23:30:00Z", "", "/2026-12-03T05:30:00Z", "2026-12-02T23:30:00Z/", "x/y"} {
		if _, err := ParseWindow(s); err == nil {
			t.Errorf("ParseWindow(%q) accepted", s)
		}
	}
}

func TestSettingsComparable(t *testing.T) {
	a, _ := NewDispatchList([]Window{{10, 20}, {30, 40}})
	b, _ := NewDispatchList([]Window{{30, 40}, {10, 20}})
	c, _ := NewDispatchList([]Window{{10, 20}, {30, 41}})
	s1, s2, s3 := DefaultSettings(), DefaultSettings(), DefaultSettings()
	s1.Dispatches, s2.Dispatches, s3.Dispatches = a, b, c
	if s1 != s2 {
		t.Error("equal lists differ")
	}
	if s1 == s3 {
		t.Error("different lists equal")
	}
}

func TestRoundRate(t *testing.T) {
	if got := RoundRate(0.07000000029); got != 0.07 {
		t.Errorf("0.07000000029 -> %v", got)
	}
	if got := RoundRate(1.23456); got != 1.2346 {
		t.Errorf("1.23456 -> %v", got)
	}
	if got := RoundRate(-0.00001); got != 0 || math.Signbit(got) {
		t.Errorf("-0.00001 -> %v (signbit %v)", got, math.Signbit(got))
	}
}

func TestF2_1_TariffDefaults(t *testing.T) {
	tf := DefaultSettings().Tariff
	if tf.OffPeakStart != 1410 || tf.OffPeakEnd != 330 || tf.Currency != "GBP" || tf.SixHourRule {
		t.Errorf("defaults = %+v", tf)
	}
	if tf.PeakSet || tf.OffPeakSet || tf.RatesSetAt != 0 || tf.Priced() {
		t.Errorf("rates set by default: %+v", tf)
	}
	tf.PeakSet = true
	if tf.Priced() {
		t.Error("Priced with only the peak rate")
	}
	tf.OffPeakSet = true
	if !tf.Priced() {
		t.Error("not Priced with both rates")
	}
}

func TestBandString(t *testing.T) {
	for b, want := range map[Band]string{BandUnknown: "", BandOffPeak: "off-peak", BandPeak: "peak"} {
		if b.String() != want {
			t.Errorf("Band(%d) = %q, want %q", b, b.String(), want)
		}
	}
}

func TestParseHalfHour(t *testing.T) {
	const ref = 1796254200 // 2026-12-02T23:30:00Z
	for _, s := range []string{"2026-12-02T23:30:00Z", "2026-12-03T00:30:00+01:00", "2026-12-02T23:00:00+00:00"} {
		if u, err := ParseHalfHour(s); err != nil || u%1800 != 0 {
			t.Errorf("ParseHalfHour(%q) = %d, %v", s, u, err)
		}
	}
	if u, err := ParseHalfHour("2026-12-02T23:30:00Z"); err != nil || u != ref {
		t.Errorf("ParseHalfHour ref = %d, %v", u, err)
	}
	for _, s := range []string{
		"2026-12-02T23:30:01Z",
		"2026-12-02T23:15:00Z",
		"2026-12-02T23:30:00",
		"1970-01-01T00:00:00Z",
		"10000-01-01T00:00:00Z",
	} {
		if _, err := ParseHalfHour(s); err == nil {
			t.Errorf("ParseHalfHour(%q) accepted", s)
		}
	}
	if v, err := ParseHalfHour("9999-12-31T23:30:00Z"); err != nil || v != MaxTime-1799 {
		t.Errorf("9999-12-31T23:30:00Z = %d, %v", v, err)
	}
}

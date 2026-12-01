// SPDX-License-Identifier: MIT

package controller

import (
	"strings"
	"testing"
	"time"

	"github.com/Picardas/ev-zero/internal/config"
	"github.com/Picardas/ev-zero/internal/logx"
	"github.com/Picardas/ev-zero/internal/model"
)

const otherBootID = "00000000-0000-4000-8000-000000000000"

func TestClockTrustVerdicts(t *testing.T) {
	const week = config.ClockTrustWindow
	grace := config.ClockUntrustedGrace
	mine := func(bt time.Duration) model.ClockSync { return model.ClockSync{BootID: testBootID, Boottime: bt} }
	type obs struct {
		synced bool
		bt     time.Duration
		btOK   bool
		want   ClockVerdict
	}
	trusted, failOpen, wait := ClockVerdict{Trusted: true}, ClockVerdict{FailOpen: true}, ClockVerdict{}
	cases := []struct {
		name      string
		bootID    string
		persisted model.ClockSync
		steps     []obs
	}{
		{"fresh boot, grace then fail-open", testBootID, model.ClockSync{}, []obs{
			{false, 0, true, wait},
			{false, grace - time.Nanosecond, true, wait},
			{false, grace, true, failOpen},
		}},
		{"sync within the grace", testBootID, model.ClockSync{}, []obs{
			{false, time.Minute, true, wait},
			{true, 2 * time.Minute, true, trusted},
			{false, 3 * time.Minute, true, trusted},
		}},
		{"window boundary", testBootID, model.ClockSync{}, []obs{
			{true, time.Hour, true, trusted},
			{false, time.Hour + 9*time.Hour, true, trusted}, // past STA_UNSYNC's ~9 h
			{false, time.Hour + week - time.Nanosecond, true, trusted},
			{false, time.Hour + week, true, failOpen},
			{true, time.Hour + week + time.Second, true, trusted}, // a sync re-establishes trust
		}},
		{"restart within the window", testBootID, mine(100 * time.Second), []obs{
			{false, 100*time.Second + week - time.Second, true, trusted},
			{false, 100*time.Second + week, true, failOpen},
		}},
		{"record from another boot", testBootID, model.ClockSync{BootID: otherBootID, Boottime: 100 * time.Second}, []obs{
			{false, 200 * time.Second, true, wait},
			{false, grace, true, failOpen},
		}},
		{"record from the future", testBootID, mine(time.Hour), []obs{
			{false, 10 * time.Minute, true, failOpen},
			{false, 2 * time.Hour, true, failOpen}, // dropped, not revived
		}},
		{"unknown boot ID ignores the file but tracks in memory", "", mine(time.Hour), []obs{
			{false, 2 * time.Hour, true, failOpen},
			{true, 3 * time.Hour, true, trusted},
			{false, 4 * time.Hour, true, trusted},
		}},
		{"no boottime: raw adjtimex, never fail-open", testBootID, mine(time.Hour), []obs{
			{false, 0, false, wait},
			{true, 0, false, trusted},
			{false, 0, false, wait},
		}},
	}
	for _, c := range cases {
		ct := NewClockTrust(c.bootID, c.persisted)
		for i, o := range c.steps {
			if got := ct.Observe(t0, o.synced, o.bt, o.btOK); got != o.want {
				t.Errorf("%s: step %d (synced=%v bt=%v ok=%v): got %+v, want %+v", c.name, i, o.synced, o.bt, o.btOK, got, o.want)
			}
		}
	}
}

func TestClockTrustRecordAndSaveDue(t *testing.T) {
	ct := NewClockTrust(testBootID, model.ClockSync{})
	ct.Observe(t0, false, time.Minute, true)
	if ct.SaveDue() || ct.Unsaved() || ct.Record() != (model.ClockSync{}) {
		t.Fatal("no sync yet, nothing to save")
	}
	if _, ok := ct.LastSync(); ok {
		t.Fatal("LastSync without a sync")
	}
	ct.Observe(t0, true, 2*time.Minute, true)
	rec := model.ClockSync{BootID: testBootID, Boottime: 2 * time.Minute}
	if ct.Record() != rec || !ct.SaveDue() || !ct.Unsaved() {
		t.Fatal("first sync on this boot is due at once")
	}
	ct.MarkPersisted(rec)
	ct.Observe(t0, true, 2*time.Minute+config.ClockPersistEvery-time.Nanosecond, true)
	if ct.SaveDue() || !ct.Unsaved() {
		t.Fatal("due within the interval")
	}
	ct.Observe(t0, false, 3*time.Hour, true)
	if age, ok := ct.LastSync(); !ok || age != 3*time.Hour-(2*time.Minute+config.ClockPersistEvery-time.Nanosecond) {
		t.Fatalf("age %v %v", age, ok)
	}
	ct.Observe(t0, true, 3*time.Hour, true)
	if !ct.SaveDue() {
		t.Fatal("not due after the interval")
	}
	// A failed write is still marked, so it is not retried every tick.
	ct.MarkPersisted(ct.Record())
	ct.Observe(t0, true, 3*time.Hour+2*time.Second, true)
	if ct.SaveDue() {
		t.Fatal("retried every tick")
	}

	// A matching record from the file is already saved; another boot's is replaced.
	ct = NewClockTrust(testBootID, model.ClockSync{BootID: testBootID, Boottime: time.Hour})
	ct.Observe(t0, false, 2*time.Hour, true)
	if ct.SaveDue() || ct.Unsaved() {
		t.Fatal("restart re-saved an unchanged record")
	}
	ct = NewClockTrust(testBootID, model.ClockSync{BootID: otherBootID, Boottime: time.Hour})
	ct.Observe(t0, false, 2*time.Hour, true)
	if ct.SaveDue() || !ct.Unsaved() {
		t.Fatal("stale record: not due, but dropped at the next save")
	}
	// Without a boot ID nothing is ever written.
	ct = NewClockTrust("", model.ClockSync{})
	ct.Observe(t0, true, time.Hour, true)
	if ct.SaveDue() || ct.Unsaved() || ct.Record() != (model.ClockSync{}) {
		t.Fatal("record without a boot ID")
	}
}

func TestClockTrustLogs(t *testing.T) {
	ct := NewClockTrust(testBootID, model.ClockSync{})
	step := func(synced bool, bt time.Duration) []LogLine {
		ct.Observe(t0, synced, bt, true)
		return ct.TakeLogs()
	}
	expect := func(got []LogLine, level logx.Level, substr string) {
		t.Helper()
		if len(got) != 1 || got[0].Level != level || !strings.Contains(got[0].Msg, substr) {
			t.Fatalf("got %+v, want %v %q", got, level, substr)
		}
	}
	expect(step(false, time.Minute), logx.Info, "no NTP sync on this boot yet (wall 2026-11-28 00:00:00 UTC, boottime 1m0s)")
	if l := step(false, 2*time.Minute); l != nil {
		t.Fatalf("repeated: %+v", l)
	}
	expect(step(false, config.ClockUntrustedGrace), logx.Warn, "no NTP sync seen on this boot after 5 min of uptime")
	expect(step(true, time.Hour), logx.Info, "clock trusted: last NTP sync 0s ago")
	// adjtimex flapping does not log; only expiry does.
	for i := range 100 {
		if l := step(i%2 == 0, time.Hour+time.Duration(i)*time.Minute); l != nil {
			t.Fatalf("flap logged: %+v", l)
		}
	}
	expect(step(false, time.Hour+98*time.Minute+config.ClockTrustWindow), logx.Warn, "trust expired, no NTP sync for 7 days")
	expect(step(true, 2*config.ClockTrustWindow), logx.Info, "clock trusted")

	// No boottime: one warning, however often.
	ct = NewClockTrust(testBootID, model.ClockSync{})
	expect(step2(ct, false), logx.Warn, "CLOCK_BOOTTIME unavailable")
	for i := range 10 {
		if l := step2(ct, i%2 == 0); l != nil {
			t.Fatalf("repeated: %+v", l)
		}
	}
}

func step2(ct *ClockTrust, synced bool) []LogLine {
	ct.Observe(t0, synced, 0, false)
	return ct.TakeLogs()
}

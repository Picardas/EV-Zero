// SPDX-License-Identifier: MIT

package controller

import (
	"fmt"
	"time"

	"github.com/Picardas/ev-zero/internal/config"
	"github.com/Picardas/ev-zero/internal/logx"
	"github.com/Picardas/ev-zero/internal/model"
)

// ClockVerdict is ClockTrust's answer for one tick (SPEC §8.1.1).
type ClockVerdict struct {
	Trusted  bool // the wall clock can be used for the timer windows
	FailOpen bool // untrusted past the boot grace: Timer mode charges regardless of its windows
}

type clockPhase uint8

const (
	phaseUnknown  clockPhase = iota // nothing logged yet
	phaseTrusted                    // synced within ClockTrustWindow on this boot
	phaseGrace                      // untrusted, within ClockUntrustedGrace of boot
	phaseFailOpen                   // untrusted, past the grace
)

// ClockTrust decides whether the wall clock is trusted (SPEC §8.1.1). It does no I/O: the Runner
// passes in the adjtimex result and CLOCK_BOOTTIME on every tick, and persists Record.
type ClockTrust struct {
	bootID    string
	syncedAt  time.Duration // CLOCK_BOOTTIME of the last sync observed on this boot; valid if have
	have      bool
	persisted model.ClockSync // the record last handed to the state file
	bt        time.Duration   // CLOCK_BOOTTIME at the last Observe; valid if btOK
	btOK      bool
	phase     clockPhase
	warnedBT  bool
	logs      []LogLine
}

// NewClockTrust returns a ClockTrust for the boot bootID ("" if unknown). persisted is the record
// from the state file; it is used only if it belongs to this boot.
func NewClockTrust(bootID string, persisted model.ClockSync) *ClockTrust {
	t := &ClockTrust{bootID: bootID, persisted: persisted}
	if bootID != "" && persisted.BootID == bootID {
		t.syncedAt, t.have = persisted.Boottime, true
	}
	return t
}

// Observe records this tick's adjtimex sync state at boottime bt and returns the verdict. wall
// is used only in log lines. Without a boottime (btOK false) trust is the raw adjtimex state and
// Timer mode never fails open.
func (t *ClockTrust) Observe(wall time.Time, synced bool, bt time.Duration, btOK bool) ClockVerdict {
	t.bt, t.btOK = bt, btOK
	if !btOK {
		if !t.warnedBT {
			t.warnedBT = true
			t.logf(logx.Warn, "CLOCK_BOOTTIME unavailable: clock trust follows adjtimex only and Timer mode never fails open")
		}
		return ClockVerdict{Trusted: synced}
	}
	if t.have && bt < t.syncedAt {
		t.have = false // a record from the future is not from this boot
	}
	if synced {
		t.syncedAt, t.have = bt, true
	}
	var v ClockVerdict
	phase := phaseGrace
	switch {
	case t.have && bt-t.syncedAt < config.ClockTrustWindow:
		v.Trusted, phase = true, phaseTrusted
	case bt >= config.ClockUntrustedGrace:
		v.FailOpen, phase = true, phaseFailOpen
	}
	if phase != t.phase {
		t.logPhase(phase, wall, bt)
		t.phase = phase
	}
	return v
}

// logPhase logs a trust transition. Phases change at most a few times per boot: trust is only lost
// when ClockTrustWindow passes without a sync, so adjtimex flapping cannot cause spam.
func (t *ClockTrust) logPhase(p clockPhase, wall time.Time, bt time.Duration) {
	at := fmt.Sprintf("wall %s, boottime %s", wall.Format("2006-01-02 15:04:05 MST"), bt.Truncate(time.Second))
	switch p {
	case phaseTrusted:
		t.logf(logx.Info, "clock trusted: last NTP sync %s ago (%s); timer windows apply",
			(bt - t.syncedAt).Truncate(time.Second), at)
	case phaseGrace:
		t.logf(logx.Info, "clock not trusted: no NTP sync on this boot yet (%s); Timer mode waits until %.0f min of uptime",
			at, config.ClockUntrustedGrace.Minutes())
	case phaseFailOpen:
		why := fmt.Sprintf("no NTP sync seen on this boot after %.0f min of uptime", config.ClockUntrustedGrace.Minutes())
		if t.have {
			why = fmt.Sprintf("trust expired, no NTP sync for %.0f days", config.ClockTrustWindow.Hours()/24)
		}
		t.logf(logx.Warn, "clock not trusted: %s (%s); Timer mode charges regardless of its windows", why, at)
	}
}

func (t *ClockTrust) logf(l logx.Level, format string, a ...any) {
	t.logs = append(t.logs, LogLine{l, fmt.Sprintf(format, a...)})
}

// TakeLogs returns and clears the pending log lines.
func (t *ClockTrust) TakeLogs() []LogLine {
	l := t.logs
	t.logs = nil
	return l
}

// Record returns the record to persist: zero if there is none or the boot ID is unknown.
func (t *ClockTrust) Record() model.ClockSync {
	if t.bootID == "" || !t.have {
		return model.ClockSync{}
	}
	return model.ClockSync{BootID: t.bootID, Boottime: t.syncedAt}
}

// SaveDue reports whether the record should be written now: the first sync on this boot, or
// ClockPersistEvery after the record last persisted. A stale file only shortens trust after a
// restart, so this coarse policy spares the SD card.
func (t *ClockTrust) SaveDue() bool {
	r := t.Record()
	return r.BootID != "" && (t.persisted.BootID != r.BootID || r.Boottime-t.persisted.Boottime >= config.ClockPersistEvery)
}

// Unsaved reports whether Record differs from the record last persisted.
func (t *ClockTrust) Unsaved() bool { return t.Record() != t.persisted }

// MarkPersisted records that r was handed to the state file. The Runner calls it whether or not
// the write succeeded, so a failing card is not rewritten every tick.
func (t *ClockTrust) MarkPersisted(r model.ClockSync) { t.persisted = r }

// LastSync returns the time since the last sync observed on this boot, as of the last Observe.
func (t *ClockTrust) LastSync() (age time.Duration, ok bool) {
	if !t.have || !t.btOK {
		return 0, false
	}
	return t.bt - t.syncedAt, true
}

// SPDX-License-Identifier: MIT

package controller

import (
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"time"

	"github.com/Picardas/ev-zero/internal/config"
	"github.com/Picardas/ev-zero/internal/eoproto"
	"github.com/Picardas/ev-zero/internal/logx"
	"github.com/Picardas/ev-zero/internal/model"
)

// ErrInvalid is wrapped by every command rejection.
var ErrInvalid = errors.New("invalid command")

// minCorrectionChange is the smallest voltage-correction change that is applied (SPEC §8.5).
const minCorrectionChange = 0.01

// LogLine is a message produced by Core, emitted by the Runner.
type LogLine struct {
	Level logx.Level
	Msg   string
}

// Inputs are the per-tick inputs gathered by the Runner (SPEC §8.1 step 1).
type Inputs struct {
	Now          time.Time // tick time; only differences are used, so a monotonic reading is fine
	Minute       int       // local minute of day, 0..1439, or -1 if unknown
	ClockTrusted bool      // Minute can be used for the timer windows (SPEC §8.1.1)
	FailOpen     bool      // untrusted past the boot grace: Timer mode charges regardless of windows
	// Wall is the wall-clock time of this tick in the local zone; used only if ClockTrusted.
	// Zero: unknown.
	Wall time.Time
}

// PollResult is the outcome of a tick's board transaction (SPEC §8.3).
type PollResult struct {
	Addr string // board address used; "" if discovery failed
	// Record is the last reply decoded. It is valid if Err is nil, or if HaveRecord is set
	// (the board answered but did not confirm the duty).
	Record     eoproto.Record
	HaveRecord bool
	Err        error
}

// Outcome tells the Runner what to do after Apply.
type Outcome struct {
	ResetBridge bool // reset the bridge; the cached address is already cleared (SPEC §8.4)
	Save        bool // persist the settings now
	Retick      bool // run another tick at once, because applied dropped to 0
}

// TimerActive reports whether t covers minute m (SPEC §8.2). Windows may cross midnight;
// start == end is never active.
func TimerActive(t model.Timer, m int) bool {
	if !t.Enabled || m < 0 {
		return false
	}
	s, e := int(t.Start), int(t.End)
	switch {
	case s < e:
		return s <= m && m < e
	case s > e:
		return m >= s || m < e
	}
	return false
}

// EchoAccepted applies the duty echo rule of SPEC §8.3: equal, or a non-zero board-side cap.
func EchoAccepted(sent, echo uint16) bool {
	return echo == sent || (echo != 0 && echo < sent)
}

// TargetDuty is max_current_raw when it is a sane charging duty, else 0x215 (SPEC §7.2).
func TargetDuty(maxRaw uint16, known bool) uint16 {
	if known && maxRaw >= config.MinChargeDuty && maxRaw <= config.MaxDuty {
		return maxRaw
	}
	return config.MaxDuty
}

// Core is the pure tick state machine of SPEC §8.1–8.5. It does no I/O: the Runner passes in time
// and inputs, performs the transaction Plan asks for, and hands the result to Apply.
type Core struct {
	s       model.Settings
	rng     *rand.Rand
	started time.Time

	desired, applied bool
	everChanged      bool
	lastChange       time.Time
	clockTrusted     bool
	minute           int       // local minute of day from the last Plan
	wall             time.Time // in.Wall of the last Plan if the clock was trusted and Wall was given, else zero
	hold             bool      // reboot pending: duty 0 (SPEC §8.8)

	prevTimerDesired bool
	delayPending     bool
	delayUntil       time.Time
	delayLeft        time.Duration

	duty      uint16 // duty requested by the last Plan
	addr      string
	connected bool
	failTicks int
	rec       eoproto.Record
	maxRaw    uint16
	haveMax   bool
	capLogged uint16

	fallback           bool  // mode Smart, wall clock known, no window held (SPEC §8.9.2)
	planState          uint8 // 0 none logged, 1 fallback, 2 list
	listRx             int64 // wall second a valid list last arrived; 0 unknown
	nextDispatchMinute int

	boost      bool
	boostSince time.Time // zero until the first Plan after switch-on
	boostTook  bool
	boostIdle  time.Time // start of the current no-power run; zero: none

	cost            model.CostState
	unlogged        []model.LogEntry
	loc             *time.Location
	cur             int64 // start of the current half-hour; 0 without a trusted clock
	curDispatch     bool
	saveNow         bool
	sweepNow        bool
	sessionCost     float64
	sessionBlockKWh float64
	sessionUnpriced bool

	sessionKWh                float64
	lastMeas                  time.Time
	prevVehicle, prevCharging bool

	dirty    bool
	lastSave time.Time

	logs []LogLine
}

// NewCore returns a Core with settings s, started at start. rng drives the randomised start delay.
func NewCore(s model.Settings, start time.Time, rng *rand.Rand) *Core {
	return &Core{s: s, rng: rng, started: start, lastSave: start, nextDispatchMinute: -1}
}

func (c *Core) logf(l logx.Level, format string, a ...any) {
	c.logs = append(c.logs, LogLine{l, fmt.Sprintf(format, a...)})
}

// TakeLogs returns and clears the pending log lines.
func (c *Core) TakeLogs() []LogLine {
	l := c.logs
	c.logs = nil
	return l
}

// Settings returns the current settings, including the running energy total.
func (c *Core) Settings() model.Settings { return c.s }

// Addr returns the cached board address, or "" if discovery is needed.
func (c *Core) Addr() string { return c.addr }

// TrustedWall returns the current trusted wall-clock time if known.
func (c *Core) TrustedWall() (time.Time, bool) {
	return c.wall, c.clockTrusted && !c.wall.IsZero()
}

// ClearAddr forgets the board address so the next tick re-discovers.
func (c *Core) ClearAddr() { c.addr = "" }

// Dirty reports whether settings or energy changed since the last save.
func (c *Core) Dirty() bool { return c.dirty }

// MarkDirty records an unsaved change (for example the power-loss downgrade at load).
func (c *Core) MarkDirty() { c.dirty = true }

// MarkSaved records a successful save at now.
func (c *Core) MarkSaved(now time.Time) { c.dirty, c.lastSave = false, now }

func (c *Core) setApplied(v bool, now time.Time) {
	if v != c.applied {
		c.applied, c.lastChange, c.everChanged = v, now, true
	}
}

func (c *Core) cancelDelay() {
	if c.delayPending {
		c.logf(logx.Info, "randomised start delay cancelled")
	}
	c.delayPending, c.delayLeft = false, 0
}

func (c *Core) drawDelay(now time.Time) {
	// Uniform over [0, 600] s inclusive (SPEC §8.2.1).
	d := time.Duration(c.rng.Int64N(int64(config.MaxStartDelay) + 1))
	c.delayPending, c.delayUntil = true, now.Add(d)
	c.logf(logx.Info, "timer start: randomised start delay %.0f s", d.Seconds())
}

// Plan runs SPEC §8.1 steps 2–4 and returns the duty to send this tick.
func (c *Core) Plan(in Inputs) uint16 {
	c.clockTrusted, c.minute = in.ClockTrusted, in.Minute
	c.wall = time.Time{}
	if in.ClockTrusted && !in.Wall.IsZero() {
		c.wall = in.Wall
		c.costPlan(in.Wall) // before pruning: a window that has just ended still marks this half-hour
		// One-shot windows (SPEC §8.9.1). Not saved by itself.
		c.s.Dispatches = c.s.Dispatches.Prune(in.Wall.Unix())
	} else {
		c.cur, c.curDispatch = 0, false
	}
	haveWall := !c.wall.IsZero()
	mode := c.s.Mode
	timers := TimerActive(c.s.Timers[0], in.Minute) || TimerActive(c.s.Timers[1], in.Minute)
	c.fallback = false
	switch mode {
	case model.ModeOn:
		c.desired = true
	case model.ModeTimer:
		if in.ClockTrusted {
			c.desired = timers
		} else {
			c.desired = in.FailOpen // the time of day is unknown: charge rather than miss (SPEC §8.1.1)
		}
	case model.ModeSmart:
		switch {
		case !haveWall:
			c.desired = in.FailOpen // as Timer with an untrusted clock (SPEC §8.9.2)
		case c.s.Dispatches.N == 0:
			c.fallback, c.desired = true, timers // fallback: exactly Timer (SPEC §8.9.2)
		default:
			c.desired = c.s.Dispatches.Active(c.wall.Unix())
		}
	default:
		c.desired = false
	}
	c.logPlan(mode, haveWall)
	c.nextDispatchMinute = -1
	if haveWall && c.s.Dispatches.N > 0 {
		t := time.Unix(c.s.Dispatches.W[0].Start, 0).In(c.wall.Location())
		c.nextDispatchMinute = t.Hour()*60 + t.Minute()
	}

	boost := c.planBoost(in.Now)
	if boost {
		c.desired = true
	}

	// Randomised start delay: drawn on each timer-window start, cancelled when the window ends,
	// the mode changes or trust is lost. A fail-open start is a fallback, not a scheduled start,
	// so it is not delayed. A start only happens if nothing is applied yet, so On -> Timer while
	// charging is not delayed. Smart is "timer-like" in fallback and with an untrusted clock; a
	// dispatch start and Boost are never delayed and cancel a pending delay (SPEC §8.9.2).
	timerLike := mode == model.ModeTimer || (mode == model.ModeSmart && (c.fallback || !haveWall))
	timerDesired := timerLike && c.desired && !boost
	switch {
	case !timerDesired || !in.ClockTrusted:
		c.cancelDelay()
	case !c.prevTimerDesired && !c.applied && c.s.RandomStartDelay:
		c.drawDelay(in.Now)
	}
	c.prevTimerDesired = timerDesired
	if c.delayPending {
		c.delayLeft = c.delayUntil.Sub(in.Now)
		if c.delayLeft <= 0 {
			c.delayPending, c.delayLeft = false, 0
		}
	}

	want := c.desired && !c.delayPending
	// Timer hold-off: anti-flap for timer-driven changes only (SPEC §8.1).
	if (mode == model.ModeTimer || mode == model.ModeSmart) && want != c.applied && c.everChanged && in.Now.Sub(c.lastChange) < config.TimerHoldOff {
		want = c.applied
	}
	// Immediate overrides to 0, with no hold-off.
	if mode == model.ModeOff || !c.connected || eoproto.MainsFault(c.rec.ChargerState) || c.hold {
		want = false
	}
	// Start-up hold-off: no current for 15 s after process start, in any mode.
	if want && in.Now.Sub(c.started) < config.StartupHoldOff {
		want = false
	}
	c.setApplied(want, in.Now)

	c.duty = 0
	if c.applied {
		c.duty = TargetDuty(c.maxRaw, c.haveMax)
	}
	return c.duty
}

// planBoost starts the 12 h clock on the first tick of a Boost, ends it at the limit and reports
// whether Boost is on (SPEC §8.9.3).
func (c *Core) planBoost(now time.Time) bool {
	if !c.boost {
		return false
	}
	if c.boostSince.IsZero() {
		c.boostSince = now
	}
	if now.Sub(c.boostSince) >= config.BoostMax {
		c.endBoost("12 h limit")
	}
	return c.boost
}

func (c *Core) endBoost(why string) {
	c.boost, c.boostTook = false, false
	c.boostSince, c.boostIdle = time.Time{}, time.Time{}
	c.logf(logx.Info, "Boost ended: %s", why)
}

// logPlan logs each change between "following the list" and "fallback" (SPEC §8.9.2).
func (c *Core) logPlan(mode model.Mode, haveWall bool) {
	var state uint8
	if mode == model.ModeSmart && haveWall {
		state = 2
		if c.fallback {
			state = 1
		}
	}
	if state == c.planState {
		return
	}
	c.planState = state
	switch state {
	case 1:
		c.logf(logx.Info, "Smart: no dispatch window held; following the timers")
	case 2:
		c.logf(logx.Info, "Smart: following the dispatch list (%d held)", c.s.Dispatches.N)
	}
}

// Apply runs SPEC §8.1 step 5 with the result of the transaction for the duty Plan returned:
// comms accounting (§8.4), the cap log, mains-fault halt, measurements and energy (§8.5).
func (c *Core) Apply(now time.Time, res PollResult) Outcome {
	out := Outcome{Save: c.saveNow}
	c.saveNow = false
	if res.Addr != "" {
		c.addr = res.Addr
	}
	if res.Err != nil {
		c.boostIdle = time.Time{}
		// The board answered with a fault but did not confirm the duty: still halt at once.
		if res.HaveRecord {
			c.checkFault(now, res.Record, &out)
		}
		c.failTicks++
		if c.failTicks >= config.LostAfterFailedTicks && c.connected {
			c.connected = false
			c.setApplied(false, now)
			c.logf(logx.Error, "lost communication with EO board (%d consecutive errors)", c.failTicks)
		}
		if c.failTicks%config.ResetEveryFailures == 0 {
			c.logf(logx.Warn, "attempting SC16IS7xx bridge reset after %d errors", c.failTicks)
			c.addr = ""
			out.ResetBridge = true
		}
		return out
	}

	rec := res.Record
	c.failTicks = 0
	if !c.connected {
		c.connected = true
		c.logf(logx.Info, "connected to EO board %s (fw=0x%02X, len=%d, wd_cur=0x%03X, wd_time=0x%03X)",
			c.addr, rec.FirmwareVersion, rec.Len, rec.WatchdogCurrent, rec.WatchdogTime)
	}
	c.rec = rec
	if rec.Extended() {
		c.maxRaw, c.haveMax = rec.MaxCurrentRaw, true
	}

	echo := rec.HubDutyLimit
	switch {
	case echo == c.duty:
		c.capLogged = 0
	case echo != 0 && echo < c.duty && echo != c.capLogged:
		c.capLogged = echo
		c.logf(logx.Warn, "board capped duty to 0x%03X (~%.1f A) < requested 0x%03X",
			echo, eoproto.DutyToAmps(echo), c.duty)
	}

	c.checkFault(now, rec, &out)

	charging := eoproto.Charging(rec.ChargerState)
	vehicle := eoproto.VehicleConnected(rec.ChargerState)
	if vehicle && !c.prevVehicle {
		c.sessionKWh = 0
		c.sessionCost, c.sessionBlockKWh, c.sessionUnpriced = 0, 0, false
	}
	if charging && rec.Phases() && !c.lastMeas.IsZero() {
		dt := now.Sub(c.lastMeas)
		p := c.power(rec)
		if dt > 0 && dt <= config.EnergyMaxDt && p > 0 {
			kwh := p / 1000 * dt.Hours()
			c.sessionKWh += kwh
			c.s.EnergyTotalKWh += kwh
			c.costAdd(kwh, dt)
			c.dirty = true
		}
	}
	c.lastMeas = now
	if c.prevCharging && !charging && c.dirty {
		out.Save = true
	}
	if c.boost {
		taking := charging && (!rec.Phases() || float64(rec.P1x10)/10 >= config.BoostMinCurrentA)
		switch {
		case c.prevVehicle && !vehicle:
			c.endBoost("vehicle unplugged")
		case taking:
			c.boostTook, c.boostIdle = true, time.Time{}
		case !c.boostTook || !c.applied:
			c.boostIdle = time.Time{}
		case c.boostIdle.IsZero():
			c.boostIdle = now
		case now.Sub(c.boostIdle) >= config.BoostIdleEnd:
			c.endBoost("the car stopped taking power")
		}
	}
	c.prevVehicle, c.prevCharging = vehicle, charging

	if c.dirty && now.Sub(c.lastSave) >= config.EnergySaveInterval {
		out.Save = true
	}
	return out
}

func (c *Core) checkFault(now time.Time, rec eoproto.Record, out *Outcome) {
	if eoproto.MainsFault(rec.ChargerState) && c.applied {
		c.logf(logx.Error, "EO reported mains fault (state=%d); halting charge", rec.ChargerState)
		c.setApplied(false, now)
		c.rec.ChargerState = rec.ChargerState // keep the override until a clean record arrives
		out.Retick = true
	}
}

func (c *Core) voltage(rec eoproto.Record) float64 {
	return eoproto.Voltage(rec.LiveVoltageRaw, c.s.VoltageCorrection)
}

func (c *Core) power(rec eoproto.Record) float64 {
	return c.voltage(rec) * float64(rec.P1x10) / 10
}

// SetHold sets or lifts the reboot hold, an immediate override to duty 0 (SPEC §8.8). A pending
// start delay keeps running, so a lifted hold does not skip it.
func (c *Core) SetHold(on bool) { c.hold = on }

// Held reports whether the reboot hold is set.
func (c *Core) Held() bool { return c.hold }

// DutyZeroConfirmed reports whether the last tick sent duty 0 and the board echoed 0.
func (c *Core) DutyZeroConfirmed() bool {
	return c.duty == 0 && c.connected && c.failTicks == 0 && c.rec.HubDutyLimit == 0
}

// Shutdown forces applied to 0 and cancels any pending delay (SPEC §8.7).
func (c *Core) Shutdown(now time.Time) {
	c.setApplied(false, now)
	c.delayPending, c.delayLeft = false, 0
	c.duty = 0
}

// Snapshot returns the core's part of a Snapshot. The Runner adds RS-485 and host fields.
func (c *Core) Snapshot(now time.Time) model.Snapshot {
	s := model.Snapshot{
		At:                  now,
		Settings:            c.s,
		Desired:             c.desired,
		Applied:             c.applied,
		ClockTrusted:        c.clockTrusted,
		Minute:              c.minute,
		StartDelayPending:   c.delayPending,
		StartDelayRemaining: c.delayLeft,
		ControllerConnected: c.connected,
		SessionKWh:          c.sessionKWh,
		TotalKWh:            c.s.EnergyTotalKWh,
		Boost:               c.boost,
		SmartFallback:       c.fallback,
		NextDispatchMinute:  c.nextDispatchMinute,
		DispatchesReceived:  c.listRx,
		Cost:                c.cost,
		Unlogged:            len(c.unlogged),
		PriceBand:           c.bandNow(),
	}
	s.SessionCost, s.SessionCostKnown = c.sessionCostNow()
	if !c.connected {
		return s // measurements are missing (SPEC §8.4, §9.5)
	}
	r := c.rec
	s.BoardAddr = c.addr
	s.RecordLen = r.Len
	s.FirmwareVersion = r.FirmwareVersion
	s.SwitchSetting = r.SwitchSetting
	s.ChargerState = r.ChargerState
	s.PilotDuty = r.ChargeDuty
	s.HubDutyLimit = r.HubDutyLimit
	s.RelayState = r.RelayState
	s.PlugState = r.PlugState
	s.FrequencyHz = r.FrequencyHz
	s.VoltageV = c.voltage(r)
	if r.Extended() {
		s.HasExtended = true
		s.MaxCurrentRaw = r.MaxCurrentRaw
		s.WatchdogCurrent = r.WatchdogCurrent
		s.WatchdogTime = r.WatchdogTime
		s.PersistentID = r.PersistentID
	}
	if r.Phases() {
		s.HasPhases = true
		s.CurrentA = float64(r.P1x10) / 10
		s.PowerW = c.power(r)
	}
	return s
}

func checkIndex(i int) error {
	if i != 0 && i != 1 {
		return fmt.Errorf("%w: timer index %d", ErrInvalid, i)
	}
	return nil
}

func checkMinute(m uint16) error {
	if m >= config.MinutesPerDay {
		return fmt.Errorf("%w: minute %d", ErrInvalid, m)
	}
	return nil
}

// Command validates and applies a settings command. It reports whether anything changed (and so
// must be saved). ResetBridge is not a settings command; the Runner handles it.
func (c *Core) Command(cmd model.Command) (changed bool, err error) {
	before := c.s
	switch v := cmd.(type) {
	case model.SetMode:
		if v.Mode > model.ModeSmart {
			return false, fmt.Errorf("%w: mode %d", ErrInvalid, v.Mode)
		}
		if v.Mode != c.s.Mode {
			c.logf(logx.Info, "mode changed: %s -> %s", c.s.Mode, v.Mode)
			c.s.Mode = v.Mode
			c.cancelDelay()
			if c.boost {
				c.endBoost("mode changed")
			}
		}
	case model.SetDispatches:
		if !v.List.Valid() {
			return false, fmt.Errorf("%w: dispatch list", ErrInvalid)
		}
		l := v.List
		c.listRx = 0
		if !c.wall.IsZero() {
			c.latchDispatch(v.List, c.wall.Unix())
			l = l.Prune(c.wall.Unix())
			c.listRx = c.wall.Unix()
		}
		if l != c.s.Dispatches {
			c.s.Dispatches = l
			if l.N == 0 {
				c.logf(logx.Info, "dispatch list cleared")
			} else {
				c.logf(logx.Info, "dispatch list updated: %d windows held (next %s)", l.N, l.W[0])
			}
		}
	case model.SetBoost:
		switch {
		case v.On && c.s.Mode != model.ModeTimer && c.s.Mode != model.ModeSmart:
			return false, fmt.Errorf("%w: Boost needs mode Timer or Smart", ErrInvalid)
		case v.On && !c.boost:
			c.boost, c.boostTook = true, false
			c.boostSince, c.boostIdle = time.Time{}, time.Time{}
			c.logf(logx.Info, "Boost on (ends after 12 h, on unplug, or when the car stops taking power)")
		case !v.On && c.boost:
			c.endBoost("switched off")
		}
	case model.SetRate:
		p := v.Value
		if math.IsNaN(p) || p < 0 || p > config.RateMax {
			return false, fmt.Errorf("%w: rate %v", ErrInvalid, p)
		}
		p = model.RoundRate(p)
		t, name := &c.s.Tariff, "off-peak"
		if v.Peak {
			t.PeakRate, t.PeakSet, name = p, true, "peak"
		} else {
			t.OffPeakRate, t.OffPeakSet = p, true
		}
		t.RatesSetAt = 0 // unknown unless the clock is trusted (SPEC §8.10.1)
		if !c.wall.IsZero() {
			t.RatesSetAt = c.wall.Unix()
		}
		c.logf(logx.Info, "%s rate -> %.4f %s/kWh", name, p, t.Currency)
	case model.SetOffPeakStart:
		if err := checkMinute(v.Minute); err != nil {
			return false, err
		}
		if t := &c.s.Tariff; v.Minute != t.OffPeakStart {
			t.OffPeakStart = v.Minute
			c.logOffPeak()
		}
	case model.SetOffPeakEnd:
		if err := checkMinute(v.Minute); err != nil {
			return false, err
		}
		if t := &c.s.Tariff; v.Minute != t.OffPeakEnd {
			t.OffPeakEnd = v.Minute
			c.logOffPeak()
		}
	case model.SetCurrency:
		if !slices.Contains(config.Currencies, v.Code) {
			return false, fmt.Errorf("%w: currency %q", ErrInvalid, v.Code)
		}
		if v.Code != c.s.Tariff.Currency {
			c.s.Tariff.Currency = v.Code
			c.logf(logx.Warn, "currency -> %s (the cost totals are not converted)", v.Code)
		}
	case model.SetSixHourRule:
		if v.On != c.s.Tariff.SixHourRule {
			c.s.Tariff.SixHourRule = v.On
			if v.On {
				c.logf(logx.Info, "six-hour rule on")
			} else {
				c.logf(logx.Info, "six-hour rule off")
			}
		}
	case model.SetTimerEnabled:
		if err := checkIndex(v.Index); err != nil {
			return false, err
		}
		if c.s.Timers[v.Index].Enabled != v.Enabled {
			c.s.Timers[v.Index].Enabled = v.Enabled
			c.logf(logx.Info, "timer %d %s", v.Index+1, onOff(v.Enabled, "enabled", "disabled"))
		}
	case model.SetTimerStart:
		if err := errors.Join(checkIndex(v.Index), checkMinute(v.Minute)); err != nil {
			return false, err
		}
		if c.s.Timers[v.Index].Start != v.Minute {
			c.s.Timers[v.Index].Start = v.Minute
			c.logf(logx.Info, "timer %d start -> %02d:%02d", v.Index+1, v.Minute/60, v.Minute%60)
		}
	case model.SetTimerEnd:
		if err := errors.Join(checkIndex(v.Index), checkMinute(v.Minute)); err != nil {
			return false, err
		}
		if c.s.Timers[v.Index].End != v.Minute {
			c.s.Timers[v.Index].End = v.Minute
			c.logf(logx.Info, "timer %d end -> %02d:%02d", v.Index+1, v.Minute/60, v.Minute%60)
		}
	case model.SetTimerWindow:
		if err := errors.Join(checkIndex(v.Index), checkMinute(v.Start), checkMinute(v.End)); err != nil {
			return false, err
		}
		t := model.Timer{Enabled: true, Start: v.Start, End: v.End}
		if c.s.Timers[v.Index] != t {
			c.s.Timers[v.Index] = t
			c.logf(logx.Info, "timer %d enabled (%02d:%02d - %02d:%02d)", v.Index+1,
				v.Start/60, v.Start%60, v.End/60, v.End%60)
		}
	case model.SetVoltageCorrection:
		p := v.Percent
		if math.IsNaN(p) || p < config.VoltageCorrMin || p > config.VoltageCorrMax {
			return false, fmt.Errorf("%w: voltage correction %v", ErrInvalid, p)
		}
		if math.Abs(p-c.s.VoltageCorrection) >= minCorrectionChange {
			c.s.VoltageCorrection = p
			c.logf(logx.Info, "mains_voltage_correction -> %.1f%%", p)
		}
	case model.SetRandomStartDelay:
		if v.On != c.s.RandomStartDelay {
			c.s.RandomStartDelay = v.On
			c.logf(logx.Info, "randomised start delay %s", onOff(v.On, "on", "off"))
			if !v.On {
				c.cancelDelay() // a pending start begins on the next tick (SPEC §8.2.1)
			}
		}
	default:
		return false, fmt.Errorf("%w: unsupported command %T", ErrInvalid, cmd)
	}
	changed = c.s != before
	if changed {
		c.dirty = true
	}
	return changed, nil
}

func (c *Core) logOffPeak() {
	t := c.s.Tariff
	c.logf(logx.Info, "off-peak window -> %02d:%02d - %02d:%02d",
		t.OffPeakStart/60, t.OffPeakStart%60, t.OffPeakEnd/60, t.OffPeakEnd%60)
}

func onOff(b bool, on, off string) string {
	if b {
		return on
	}
	return off
}

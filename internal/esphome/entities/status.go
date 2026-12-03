// SPDX-License-Identifier: MIT

package entities

import (
	"fmt"
	"math"

	"github.com/Picardas/ev-zero/internal/eoproto"
	"github.com/Picardas/ev-zero/internal/model"
)

// minutesPerDay is the length of the timer clock (SPEC §8.2).
const minutesPerDay = 24 * 60

// Status is the Status text sensor (SPEC §9.6.1): one line saying what the charger is doing,
// and why it isn't charging when a car is plugged in.
func Status(s *model.Snapshot) string {
	st := s.ChargerState
	switch {
	case !s.ControllerConnected:
		return "Controller not answering"
	case eoproto.MainsFault(st):
		return "Mains fault"
	case eoproto.Charging(st) && s.Boost:
		return "Charging · Boost"
	case eoproto.Charging(st) && s.SmartFallback && s.Desired:
		return "Charging · no plan, on timer"
	case eoproto.Charging(st):
		return "Charging"
	case eoproto.VehicleConnected(st):
		return "Plugged in" + pluggedIn(s)
	case eoproto.CableConnected(st):
		return "Cable connected"
	}
	return "Ready"
}

// pluggedIn says why a plugged-in car isn't charging, or nothing if there is no clear reason.
func pluggedIn(s *model.Snapshot) string {
	mode := s.Settings.Mode
	switch {
	case mode == model.ModeOff:
		return " · charging off"
	case s.StartDelayPending:
		return fmt.Sprintf(" · starts within %d min", delayMinutes(s))
	case (mode == model.ModeTimer || mode == model.ModeSmart) && !s.Desired && !s.ClockTrusted:
		return " · waiting for clock" // in the boot grace (SPEC §8.1.1)
	case mode == model.ModeSmart && !s.Desired && s.Settings.Dispatches.N > 0 && s.NextDispatchMinute >= 0:
		return fmt.Sprintf(" · next dispatch %02d:%02d", s.NextDispatchMinute/60, s.NextDispatchMinute%60)
	case mode == model.ModeSmart && !s.Desired && s.SmartFallback:
		if m, ok := nextStart(s.Settings.Timers, s.Minute); ok {
			return fmt.Sprintf(" · no plan · charges from %02d:%02d", m/60, m%60)
		}
		return " · no plan · no timers on"
	case mode == model.ModeTimer && !s.Desired:
		if m, ok := nextStart(s.Settings.Timers, s.Minute); ok {
			return fmt.Sprintf(" · charges from %02d:%02d", m/60, m%60)
		}
		return " · no timers on"
	case eoproto.ChargeComplete(s.ChargerState):
		return " · charge complete"
	case s.Applied:
		return " · waiting for car" // current is offered; the car isn't taking it
	}
	return ""
}

// delayMinutes is the start delay left in whole minutes, rounded up so it never shows 0.
func delayMinutes(s *model.Snapshot) int {
	return max(1, int(math.Ceil(s.StartDelayRemaining.Minutes())))
}

// nextStart returns the start of the enabled timer that starts soonest after minute, counting
// across midnight. A timer whose start equals its end never runs, so it is skipped.
func nextStart(timers [2]model.Timer, minute int) (int, bool) {
	best, found := 0, false
	for _, t := range timers {
		if !t.Enabled || t.Start == t.End {
			continue
		}
		in := (int(t.Start) - minute + minutesPerDay) % minutesPerDay
		if !found || in < (best-minute+minutesPerDay)%minutesPerDay {
			best, found = int(t.Start), true
		}
	}
	return best, found
}

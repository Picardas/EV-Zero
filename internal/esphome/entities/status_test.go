// SPDX-License-Identifier: MIT

package entities

import (
	"testing"
	"time"

	"github.com/Picardas/ev-zero/internal/eoproto"
	"github.com/Picardas/ev-zero/internal/model"
)

// TestStatus covers each line of SPEC §9.6.1.
func TestStatus(t *testing.T) {
	night := [2]model.Timer{{Enabled: true, Start: 22 * 60, End: 6 * 60}, {Enabled: true, Start: 13 * 60, End: 14 * 60}}
	snap := func(mode model.Mode, state uint8, f func(s *model.Snapshot)) *model.Snapshot {
		s := &model.Snapshot{ControllerConnected: true, ChargerState: state, ClockTrusted: true, Minute: 18 * 60}
		s.Settings = model.DefaultSettings()
		s.Settings.Mode, s.Settings.Timers = mode, night
		if f != nil {
			f(s)
		}
		return s
	}
	const (
		idle      = 6
		plug      = eoproto.StatePlugPresent
		car       = eoproto.StateCarConnected
		charging  = eoproto.StateCharging
		complete  = eoproto.StateChargeComplete
		suspended = eoproto.StateChargeSuspended
		fault     = eoproto.StateMainsFault
	)
	list, _ := model.NewDispatchList([]model.Window{{Start: 1000, End: 2000}})
	for _, tc := range []struct {
		name string
		s    *model.Snapshot
		want string
	}{
		{"board lost", snap(model.ModeOn, charging, func(s *model.Snapshot) { s.ControllerConnected = false }),
			"Controller not answering"},
		{"mains fault", snap(model.ModeOn, fault, nil), "Mains fault"},
		{"charging", snap(model.ModeOn, charging, nil), "Charging"},
		{"nothing plugged in", snap(model.ModeTimer, idle, nil), "Ready"},
		{"cable only", snap(model.ModeOn, plug, nil), "Cable connected"},
		{"mode off", snap(model.ModeOff, car, nil), "Plugged in · charging off"},
		// A 6 min 10 s delay rounds up; a few seconds left still reads 1 min.
		{"start delay", snap(model.ModeTimer, car, func(s *model.Snapshot) {
			s.Desired, s.StartDelayPending, s.StartDelayRemaining = true, true, 6*time.Minute+10*time.Second
		}), "Plugged in · starts within 7 min"},
		{"start delay ending", snap(model.ModeTimer, car, func(s *model.Snapshot) {
			s.Desired, s.StartDelayPending, s.StartDelayRemaining = true, true, 3*time.Second
		}), "Plugged in · starts within 1 min"},
		// Timers at 22:00 and 13:00: the next one from 18:00, from 10:00, and from 23:00 (tomorrow's).
		{"next timer tonight", snap(model.ModeTimer, car, nil), "Plugged in · charges from 22:00"},
		{"nearer timer", snap(model.ModeTimer, car, func(s *model.Snapshot) { s.Minute = 10 * 60 }),
			"Plugged in · charges from 13:00"},
		{"next timer tomorrow", snap(model.ModeTimer, car, func(s *model.Snapshot) { s.Minute = 23 * 60 }),
			"Plugged in · charges from 13:00"},
		{"timer that never runs", snap(model.ModeTimer, car, func(s *model.Snapshot) {
			s.Settings.Timers = [2]model.Timer{{Enabled: true, Start: 60, End: 60}, {}}
		}), "Plugged in · no timers on"},
		{"clock not yet trusted", snap(model.ModeTimer, car, func(s *model.Snapshot) { s.ClockTrusted = false }),
			"Plugged in · waiting for clock"},
		{"car full", snap(model.ModeOn, complete, func(s *model.Snapshot) { s.Desired, s.Applied = true, true }),
			"Plugged in · charge complete"},
		{"car not drawing", snap(model.ModeOn, suspended, func(s *model.Snapshot) { s.Desired, s.Applied = true, true }),
			"Plugged in · waiting for car"},
		{"about to start", snap(model.ModeOn, car, func(s *model.Snapshot) { s.Desired = true }), "Plugged in"},
		{"F1_18 charging on Boost", snap(model.ModeTimer, charging, func(s *model.Snapshot) {
			s.Boost, s.Desired, s.Applied = true, true, true
		}), "Charging · Boost"},
		{"F1_18 charging on the fallback timer", snap(model.ModeSmart, charging, func(s *model.Snapshot) {
			s.SmartFallback, s.Desired, s.Applied = true, true, true
		}), "Charging · no plan, on timer"},
		{"F1_18 charging in a dispatch window", snap(model.ModeSmart, charging, func(s *model.Snapshot) {
			s.Settings.Dispatches, s.Desired, s.Applied = list, true, true
		}), "Charging"},
		{"F1_18 smart waiting for clock", snap(model.ModeSmart, car, func(s *model.Snapshot) {
			s.Settings.Dispatches, s.ClockTrusted = list, false
		}), "Plugged in · waiting for clock"},
		{"F1_18 next dispatch", snap(model.ModeSmart, car, func(s *model.Snapshot) {
			s.Settings.Dispatches, s.NextDispatchMinute = list, 23*60+30
		}), "Plugged in · next dispatch 23:30"},
		{"F1_18 fallback, timer later", snap(model.ModeSmart, car, func(s *model.Snapshot) {
			s.SmartFallback = true
		}), "Plugged in · no plan · charges from 22:00"},
		{"F1_18 fallback, no timers", snap(model.ModeSmart, car, func(s *model.Snapshot) {
			s.SmartFallback, s.Settings.Timers = true, [2]model.Timer{}
		}), "Plugged in · no plan · no timers on"},
		{"F1_18 fallback start delay", snap(model.ModeSmart, car, func(s *model.Snapshot) {
			s.SmartFallback, s.Desired, s.StartDelayPending, s.StartDelayRemaining = true, true, true, 90*time.Second
		}), "Plugged in · starts within 2 min"},
		{"F1_18 Boost before the hold-off ends", snap(model.ModeTimer, car, func(s *model.Snapshot) {
			s.Boost, s.Desired = true, true
		}), "Plugged in"},
		{"F1_18 smart, car not drawing", snap(model.ModeSmart, suspended, func(s *model.Snapshot) {
			s.Settings.Dispatches, s.Desired, s.Applied = list, true, true
		}), "Plugged in · waiting for car"},
		{"F1_18 smart, car full", snap(model.ModeSmart, complete, func(s *model.Snapshot) {
			s.Settings.Dispatches, s.Desired, s.Applied = list, true, true
		}), "Plugged in · charge complete"},
	} {
		if got := Status(tc.s); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

// TestStatusEntity checks the Status sensor is never missing, so it can say the board is lost.
func TestStatusEntity(t *testing.T) {
	st := ByKey(KeyStatus).State(&model.Snapshot{})
	if st.Missing || st.Text != "Controller not answering" {
		t.Errorf("status with no board: %+v", st)
	}
}

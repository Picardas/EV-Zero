// SPDX-License-Identifier: MIT

package ctrl

import (
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/Picardas/ev-zero/internal/eoproto"
	"github.com/Picardas/ev-zero/internal/model"
)

// missing is printed for a value the Snapshot marks as missing (ESPHome missing_state).
const missing = "-"

// Status renders the "status" report (SPEC §10). Every line is "label:" padded to 20 columns.
func Status(s model.Snapshot, version string, apiSessions int) string {
	var b strings.Builder
	line := func(label, format string, a ...any) {
		fmt.Fprintf(&b, "%-20s%s\n", label+":", fmt.Sprintf(format, a...))
	}
	yn := func(v bool) string {
		if v {
			return "yes"
		}
		return "no"
	}
	conn := s.ControllerConnected
	board := func(format string, a ...any) string { // a board-derived value, missing while disconnected
		if !conn {
			return missing
		}
		return fmt.Sprintf(format, a...)
	}

	line("version", "%s", version)
	line("mode", "%s", s.Settings.Mode)
	line("desired_charging", "%s", yn(s.Desired))
	line("applied_charging", "%s", yn(s.Applied))
	line("clock_synced", "%s", yn(s.ClockTrusted)) // clock trust (SPEC §8.1.1)
	if s.ClockSyncKnown {
		line("clock_last_sync", "%s ago", age(s.ClockSyncAge))
	} else {
		line("clock_last_sync", "none this boot")
	}
	for i, t := range s.Settings.Timers {
		state := "disabled"
		if t.Enabled {
			state = "enabled"
		}
		line(fmt.Sprintf("timer_%d", i+1), "%s (%02d:%02d - %02d:%02d)", state, t.Start/60, t.Start%60, t.End/60, t.End%60)
	}
	if conn {
		line("controller", "connected (addr=%s, len=%d)", s.BoardAddr, s.RecordLen)
	} else {
		line("controller", "disconnected")
	}
	line("charger_state", "%s", board("%d (%s)", s.ChargerState, eoproto.StateName(s.ChargerState)))
	// Pilot PWM in per-mille; 1000 is static +12 V, so it is shown as %, never as amps (SPEC §7.4).
	line("pilot_duty", "%s", board("%.1f %% (0x%03X)", float64(s.PilotDuty)/10, s.PilotDuty))
	line("hub_duty_limit", "%s", board("0x%03X (~%.1f A)", s.HubDutyLimit, eoproto.DutyToAmps(s.HubDutyLimit)))
	if conn && s.HasExtended {
		line("hw_max_current", "0x%03X (~%.1f A, switch=0x%X)", s.MaxCurrentRaw, eoproto.DutyToAmps(s.MaxCurrentRaw), s.SwitchSetting)
	} else {
		line("hw_max_current", "%s", missing)
	}
	line("voltage", "%s (correction=%.1f%%)", board("%.1f V", s.VoltageV), s.Settings.VoltageCorrection)
	if conn && s.HasPhases {
		line("current", "%.1f A", s.CurrentA)
		line("power", "%.1f W", s.PowerW)
	} else {
		line("current", "%s", missing)
		line("power", "%s", missing)
	}
	line("frequency", "%s", board("%d Hz", s.FrequencyHz))
	line("session_energy", "%.3f kWh", s.SessionKWh)
	line("energy_total", "%.3f kWh", s.TotalKWh)
	line("rs485_errors", "%d", s.RS485Errors)
	line("firmware_version", "%s", board("0x%02X", s.FirmwareVersion))
	if conn && s.HasExtended {
		line("watchdog", "cur=0x%03X time=0x%03X", s.WatchdogCurrent, s.WatchdogTime)
	} else {
		line("watchdog", "%s", missing)
	}
	if s.CPUTempOK {
		line("cpu_temp", "%.1f C", s.CPUTempC)
	} else {
		line("cpu_temp", "%s", missing)
	}
	if s.RSSIOK {
		line("wifi_rssi", "%.0f dBm", s.RSSIdBm)
	} else {
		line("wifi_rssi", "%s", missing)
	}
	switch {
	case !s.Settings.RandomStartDelay:
		line("start_delay", "off")
	case s.StartDelayPending:
		line("start_delay", "on (pending %d s)", int64(math.Ceil(s.StartDelayRemaining.Seconds())))
	default:
		line("start_delay", "on (none pending)")
	}
	line("api_sessions", "%d", apiSessions)
	line("boost", "%s", onOff(s.Boost))
	plan := missing
	if s.Settings.Mode == model.ModeSmart {
		switch {
		case !s.ClockTrusted:
			plan = "waiting for clock"
		case s.SmartFallback:
			plan = "timer fallback"
		default:
			plan = "dispatch list"
		}
	}
	line("smart_plan", "%s", plan)
	line("dispatches", "%d", s.Settings.Dispatches.N)
	if s.DispatchesReceived == 0 {
		line("list_received", "%s", missing)
	} else {
		line("list_received", "%s", model.FormatTime(s.DispatchesReceived))
	}
	for i, w := range s.Settings.Dispatches.Windows() {
		line(fmt.Sprintf("dispatch_%d", i+1), "%s", w)
	}
	t, cs := s.Settings.Tariff, s.Cost
	rate := func(v float64, set bool) string {
		if !set {
			return "not set"
		}
		return fmt.Sprintf("%.4f %s/kWh", v, t.Currency)
	}
	money := func(v float64, known bool) string {
		if !known {
			return missing
		}
		return fmt.Sprintf("%.2f %s", v, t.Currency)
	}
	line("peak_rate", "%s", rate(t.PeakRate, t.PeakSet))
	line("off_peak_rate", "%s", rate(t.OffPeakRate, t.OffPeakSet))
	if t.RatesSetAt > 0 {
		line("rates_set", "%s", model.FormatTime(t.RatesSetAt))
	} else {
		line("rates_set", "%s", missing)
	}
	line("off_peak_window", "%02d:%02d - %02d:%02d", t.OffPeakStart/60, t.OffPeakStart%60, t.OffPeakEnd/60, t.OffPeakEnd%60)
	if t.SixHourRule {
		line("six_hour_rule", "on (%s counted, day %d)", age(time.Duration(cs.CapSeconds)*time.Second), cs.CapDay)
	} else {
		line("six_hour_rule", "off")
	}
	if s.PriceBand == model.BandUnknown {
		line("price_band", "%s", missing)
	} else {
		line("price_band", "%s", s.PriceBand)
	}
	if cs.Open.Start == 0 {
		line("block", "none")
	} else {
		line("block", "%s %.3f kWh", model.FormatTime(cs.Open.Start), cs.Open.KWh)
	}
	line("energy_off_peak", "%.3f kWh", cs.OffPeakKWh)
	line("energy_peak", "%.3f kWh", cs.PeakKWh)
	line("energy_untimed", "%.3f kWh", cs.UntimedKWh)
	line("cost_off_peak", "%s", money(cs.OffPeakCost, t.Priced()))
	line("cost_peak", "%s", money(cs.PeakCost, t.Priced()))
	line("session_cost", "%s", money(s.SessionCost, s.SessionCostKnown))
	line("halfhour_log", "%d entries, %d waiting", s.LogEntries, s.Unlogged)
	if s.HasNextBackfill {
		line("backfill_pending", "%d (oldest %s)", s.UnconfirmedBlocks, model.FormatTime(s.NextBackfill.Entry.Start))
	} else {
		line("backfill_pending", "0")
	}
	return b.String()
}

func onOff(v bool) string {
	if v {
		return "on"
	}
	return "off"
}

// age renders d coarsely: "45 s", "12 min", "3 h 05 min", "6 d 23 h".
func age(d time.Duration) string {
	d = max(d, 0)
	switch s := int64(d / time.Second); {
	case s < 60:
		return fmt.Sprintf("%d s", s)
	case s < 3600:
		return fmt.Sprintf("%d min", s/60)
	case s < 86400:
		return fmt.Sprintf("%d h %02d min", s/3600, s%3600/60)
	default:
		return fmt.Sprintf("%d d %d h", s/86400, s%86400/3600)
	}
}

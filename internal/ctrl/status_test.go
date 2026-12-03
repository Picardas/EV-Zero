// SPDX-License-Identifier: MIT

package ctrl

import (
	"regexp"
	"strings"
	"testing"

	"github.com/Picardas/ev-zero/internal/model"
)

// TestStatusWatchdogContract pins the status lines that deploy/ev-zero-wifi-watchdog.sh parses to
// decide whether a reboot is allowed (SPEC §12.5). Changing any of them breaks the watchdog: update
// the script and scripts/test-wifi-watchdog.sh together with this test.
func TestStatusWatchdogContract(t *testing.T) {
	// The same patterns as the script's read_status.
	pats := map[string]*regexp.Regexp{
		"mode":             regexp.MustCompile(`^mode:[[:space:]]+(Off|On|Timer|Smart)$`),
		"applied_charging": regexp.MustCompile(`^applied_charging:[[:space:]]+(yes|no)$`),
		"clock_synced":     regexp.MustCompile(`^clock_synced:[[:space:]]+(yes|no)$`),
		"charger_state":    regexp.MustCompile(`^charger_state:[[:space:]]+([0-9]{1,3})[[:space:]]`),
		"api_sessions":     regexp.MustCompile(`^api_sessions:[[:space:]]+([0-9]{1,6})$`),
		"boost":            regexp.MustCompile(`^boost:[[:space:]]+(on|off)$`),
	}
	find := func(t *testing.T, out, label string) string {
		t.Helper()
		for _, l := range strings.Split(out, "\n") {
			if m := pats[label].FindStringSubmatch(l); m != nil {
				return m[1]
			}
		}
		return ""
	}

	cases := []struct {
		name                                                            string
		mode                                                            model.Mode
		applied, clock, conn, boost                                     bool
		state                                                           uint8
		sessions                                                        int
		wantMode, wantApplied, wantClock, wantState, wantAPI, wantBoost string
	}{
		{"timer charging", model.ModeTimer, true, true, true, false, 12, 2, "Timer", "yes", "yes", "12", "2", "off"},
		{"on idle", model.ModeOn, false, false, true, false, 10, 0, "On", "no", "no", "10", "0", "off"},
		{"off, board disconnected", model.ModeOff, false, true, false, false, 0, 1, "Off", "no", "yes", "", "1", "off"},
		{"F1_25 smart plugged", model.ModeSmart, false, true, true, false, 10, 1, "Smart", "no", "yes", "10", "1", "off"},
		{"F1_25 timer boost", model.ModeTimer, false, false, true, true, 10, 0, "Timer", "no", "no", "10", "0", "on"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := model.Snapshot{Settings: model.DefaultSettings()}
			s.Settings.Mode = c.mode
			s.Applied, s.ClockTrusted = c.applied, c.clock
			s.Boost = c.boost
			s.ControllerConnected, s.ChargerState = c.conn, c.state
			out := Status(s, "0.1.0", c.sessions)
			got := []string{find(t, out, "mode"), find(t, out, "applied_charging"), find(t, out, "clock_synced"),
				find(t, out, "charger_state"), find(t, out, "api_sessions"), find(t, out, "boost")}
			want := []string{c.wantMode, c.wantApplied, c.wantClock, c.wantState, c.wantAPI, c.wantBoost}
			for i := range got {
				if got[i] != want[i] {
					t.Errorf("field %d = %q, want %q\n%s", i, got[i], want[i], out)
				}
			}
			if !c.conn && !strings.Contains(out, "charger_state:      -\n") {
				t.Errorf("disconnected board: want charger_state shown as -\n%s", out)
			}
		})
	}
}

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
		"mode":             regexp.MustCompile(`^mode:[[:space:]]+(Off|On|Timer)$`),
		"applied_charging": regexp.MustCompile(`^applied_charging:[[:space:]]+(yes|no)$`),
		"clock_synced":     regexp.MustCompile(`^clock_synced:[[:space:]]+(yes|no)$`),
		"charger_state":    regexp.MustCompile(`^charger_state:[[:space:]]+([0-9]{1,3})[[:space:]]`),
		"api_sessions":     regexp.MustCompile(`^api_sessions:[[:space:]]+([0-9]{1,6})$`),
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
		name                                                 string
		mode                                                 model.Mode
		applied, clock, conn                                 bool
		state                                                uint8
		sessions                                             int
		wantMode, wantApplied, wantClock, wantState, wantAPI string
	}{
		{"timer charging", model.ModeTimer, true, true, true, 12, 2, "Timer", "yes", "yes", "12", "2"},
		{"on idle", model.ModeOn, false, false, true, 10, 0, "On", "no", "no", "10", "0"},
		{"off, board disconnected", model.ModeOff, false, true, false, 0, 1, "Off", "no", "yes", "", "1"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := model.Snapshot{Settings: model.DefaultSettings()}
			s.Settings.Mode = c.mode
			s.Applied, s.ClockTrusted = c.applied, c.clock
			s.ControllerConnected, s.ChargerState = c.conn, c.state
			out := Status(s, "0.1.0", c.sessions)
			got := []string{find(t, out, "mode"), find(t, out, "applied_charging"), find(t, out, "clock_synced"),
				find(t, out, "charger_state"), find(t, out, "api_sessions")}
			want := []string{c.wantMode, c.wantApplied, c.wantClock, c.wantState, c.wantAPI}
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

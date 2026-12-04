// SPDX-License-Identifier: MIT

package ctrl

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Picardas/ev-zero/internal/model"
)

// fakeController applies commands to a Snapshot, like the Runner would, and records them.
type fakeController struct {
	mu       sync.Mutex
	snap     model.Snapshot
	cmds     []model.Command
	resetErr error
}

func newFake() *fakeController {
	return &fakeController{snap: model.Snapshot{Settings: model.DefaultSettings()}}
}

func (f *fakeController) Do(ctx context.Context, cmd model.Command) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cmds = append(f.cmds, cmd)
	s := &f.snap.Settings
	switch c := cmd.(type) {
	case model.SetMode:
		s.Mode = c.Mode
	case model.SetTimerEnabled:
		s.Timers[c.Index].Enabled = c.Enabled
	case model.SetTimerWindow:
		s.Timers[c.Index] = model.Timer{Enabled: true, Start: c.Start, End: c.End}
	case model.SetRandomStartDelay:
		s.RandomStartDelay = c.On
	case model.ResetBridge:
		return f.resetErr
	case model.SetBoost:
		if c.On && s.Mode != model.ModeTimer && s.Mode != model.ModeSmart {
			return errors.New("invalid command: Boost needs mode Timer or Smart")
		}
		f.snap.Boost = c.On
	case model.SetDispatches:
		s.Dispatches = c.List
	case model.ConfirmBlocks:
		if !f.snap.ClockTrusted {
			return errors.New("clock is not trusted")
		}
		if f.snap.HasNextBackfill {
			for _, u := range c.Starts {
				if u == f.snap.NextBackfill.Entry.Start {
					f.snap.UnconfirmedBlocks = max(0, f.snap.UnconfirmedBlocks-1)
					if f.snap.UnconfirmedBlocks == 0 {
						f.snap.HasNextBackfill = false
						f.snap.NextBackfill = model.BackfillBlock{}
					}
				}
			}
		}
	default:
		return errors.New("unexpected command")
	}
	return nil
}

func (f *fakeController) Latest() model.Snapshot {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.snap
}

func (f *fakeController) Subscribe() (<-chan model.Snapshot, func()) { return nil, func() {} }

// exampleSnapshot holds the example values of the SPEC §10 status report.
func exampleSnapshot() model.Snapshot {
	s := model.Snapshot{Settings: model.DefaultSettings()}
	s.Settings.Mode = model.ModeTimer
	s.Settings.Timers[0] = model.Timer{Enabled: true, Start: 30, End: 330}
	s.ClockTrusted = true
	s.ClockSyncAge, s.ClockSyncKnown = 12*time.Second, true
	s.ControllerConnected = true
	s.BoardAddr = "0000ABCD"
	s.RecordLen = 76
	s.ChargerState = 6
	s.PilotDuty = 0x3E8
	s.SwitchSetting = 0xF
	s.HasExtended, s.MaxCurrentRaw, s.WatchdogTime = true, 0x215, 0xA60
	s.HasPhases = true
	s.VoltageV = 240.96
	s.FrequencyHz = 50
	s.FirmwareVersion = 0x53
	s.CPUTempC, s.CPUTempOK = 23.4, true
	s.RSSIdBm, s.RSSIOK = -70, true
	return s
}

const exampleStatus = `version:            0.1.0
mode:               Timer
desired_charging:   no
applied_charging:   no
clock_synced:       yes
clock_last_sync:    12 s ago
timer_1:            enabled (00:30 - 05:30)
timer_2:            disabled (00:00 - 00:00)
controller:         connected (addr=0000ABCD, len=76)
charger_state:      6 (idle)
pilot_duty:         100.0 % (0x3E8)
hub_duty_limit:     0x000 (~0.0 A)
hw_max_current:     0x215 (~32.0 A, switch=0xF)
voltage:            241.0 V (correction=77.8%)
current:            0.0 A
power:              0.0 W
frequency:          50 Hz
session_energy:     0.000 kWh
energy_total:       0.000 kWh
rs485_errors:       0
firmware_version:   0x53
watchdog:           cur=0x000 time=0xA60
cpu_temp:           23.4 C
wifi_rssi:          -70 dBm
start_delay:        on (none pending)
api_sessions:       1
boost:              off
smart_plan:         -
dispatches:         0
list_received:      -
peak_rate:          not set
off_peak_rate:      not set
rates_set:          -
off_peak_window:    23:30 - 05:30
six_hour_rule:      off
price_band:         -
block:              none
energy_off_peak:    0.000 kWh
energy_peak:        0.000 kWh
energy_untimed:     0.000 kWh
cost_off_peak:      -
cost_peak:          -
session_cost:       -
halfhour_log:       0 entries, 0 waiting
backfill_pending:   0
`

func TestStatusExample(t *testing.T) {
	if got := Status(exampleSnapshot(), "0.1.0", 1); got != exampleStatus {
		t.Errorf("status mismatch\n got:\n%s\nwant:\n%s", got, exampleStatus)
	}
}

func TestStatusVariants(t *testing.T) {
	s := exampleSnapshot()
	s.StartDelayPending, s.StartDelayRemaining = true, 311200*time.Millisecond
	s.ChargerState, s.PilotDuty, s.HubDutyLimit = 12, 0x215, 0x215
	s.CurrentA, s.PowerW = 31.8, 7662.5
	got := Status(s, "0.1.0", 0)
	for _, want := range []string{
		"start_delay:        on (pending 312 s)\n",
		"charger_state:      12 (charging)\n",
		"pilot_duty:         53.3 % (0x215)\n",
		"hub_duty_limit:     0x215 (~32.0 A)\n",
		"current:            31.8 A\n",
		"power:              7662.5 W\n",
		"api_sessions:       0\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in\n%s", want, got)
		}
	}

	s.Settings.RandomStartDelay = false
	s.ControllerConnected = false
	s.CPUTempOK, s.RSSIOK = false, false
	got = Status(s, "0.1.0", 0)
	for _, want := range []string{
		"start_delay:        off\n",
		"controller:         disconnected\n",
		"charger_state:      -\n",
		"pilot_duty:         -\n",
		"hw_max_current:     -\n",
		"voltage:            - (correction=77.8%)\n",
		"current:            -\n",
		"frequency:          -\n",
		"watchdog:           -\n",
		"cpu_temp:           -\n",
		"wifi_rssi:          -\n",
		"energy_total:       0.000 kWh\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in\n%s", want, got)
		}
	}

	s = exampleSnapshot()
	s.HasExtended, s.HasPhases, s.RecordLen = false, false, 31
	got = Status(s, "0.1.0", 0)
	for _, want := range []string{"hw_max_current:     -\n", "watchdog:           -\n", "current:            -\n", "power:              -\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("short record: missing %q", want)
		}
	}
	if n := strings.Count(got, "\n"); n != 45 {
		t.Errorf("status has %d lines, want 45", n)
	}
}

func TestF1_19_StatusDispatches(t *testing.T) {
	s := exampleSnapshot()
	s.Settings.Mode = model.ModeSmart
	s.Settings.Dispatches = transcriptList
	s.Boost = true
	s.DispatchesReceived = 1796246045 // 2026-12-02T21:14:05Z
	got := Status(s, "0.1.0", 1)
	for _, want := range []string{
		"boost:              on\n",
		"smart_plan:         dispatch list\n",
		"dispatches:         2\n",
		"list_received:      " + model.FormatTime(1796246045) + "\n",
		"dispatch_1:         " + transcriptList.W[0].String() + "\n",
		"dispatch_2:         " + transcriptList.W[1].String() + "\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in\n%s", want, got)
		}
	}
	if n := strings.Count(got, "\n"); n != 47 {
		t.Errorf("status has %d lines, want 47", n)
	}
	for _, c := range []struct {
		name   string
		mode   model.Mode
		fb, ok bool
		want   string
	}{
		{"fallback", model.ModeSmart, true, true, "timer fallback"},
		{"untrusted", model.ModeSmart, false, false, "waiting for clock"},
		{"timer", model.ModeTimer, false, true, "-"},
	} {
		v := s
		v.Settings.Mode, v.SmartFallback, v.ClockTrusted = c.mode, c.fb, c.ok
		if got := Status(v, "0.1.0", 1); !strings.Contains(got, "smart_plan:         "+c.want+"\n") {
			t.Errorf("%s: %s", c.name, got)
		}
	}
}

func TestF2_15_StatusCost(t *testing.T) {
	s := exampleSnapshot()
	s.Settings.Tariff = model.Tariff{PeakRate: 0.3, PeakSet: true, OffPeakRate: 0.07, OffPeakSet: true,
		RatesSetAt: time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC).Unix(), OffPeakStart: 1410, OffPeakEnd: 330,
		Currency: "EUR", SixHourRule: true}
	s.Cost = model.CostState{OffPeakKWh: 123.4561, PeakKWh: 12.3449, OffPeakCost: 8.6419, PeakCost: 3.7,
		CapSeconds: 11520, CapDay: 20261202,
		Open: model.Block{Start: time.Date(2026, 12, 2, 23, 30, 0, 0, time.UTC).Unix(), KWh: 1.2344}}
	s.PriceBand = model.BandOffPeak
	s.SessionCost, s.SessionCostKnown = 0.2599, true
	s.LogEntries, s.Unlogged = 1234, 1
	const want = `peak_rate:          0.3000 EUR/kWh
off_peak_rate:      0.0700 EUR/kWh
rates_set:          2026-12-01T09:00:00Z
off_peak_window:    23:30 - 05:30
six_hour_rule:      on (3 h 12 min counted, day 20261202)
price_band:         off-peak
block:              2026-12-02T23:30:00Z 1.234 kWh
energy_off_peak:    123.456 kWh
energy_peak:        12.345 kWh
energy_untimed:     0.000 kWh
cost_off_peak:      8.64 EUR
cost_peak:          3.70 EUR
session_cost:       0.26 EUR
halfhour_log:       1234 entries, 1 waiting
backfill_pending:   0
`
	if got := Status(s, "0.1.0", 1); !strings.HasSuffix(got, want) {
		t.Errorf("status:\n%s", got)
	}
}

func TestStatusClock(t *testing.T) {
	s := exampleSnapshot()
	for _, c := range []struct {
		known   bool
		age     time.Duration
		trusted bool
		want    string
	}{
		{false, 0, false, "clock_synced:       no\nclock_last_sync:    none this boot\n"},
		{true, 0, true, "clock_synced:       yes\nclock_last_sync:    0 s ago\n"},
		{true, 59*time.Second + 999*time.Millisecond, true, "clock_last_sync:    59 s ago\n"},
		{true, 12*time.Minute + 30*time.Second, true, "clock_last_sync:    12 min ago\n"},
		{true, 3*time.Hour + 5*time.Minute, true, "clock_last_sync:    3 h 05 min ago\n"},
		{true, 7 * 24 * time.Hour, false, "clock_synced:       no\nclock_last_sync:    7 d 0 h ago\n"},
		{true, -time.Second, true, "clock_last_sync:    0 s ago\n"},
	} {
		s.ClockSyncKnown, s.ClockSyncAge, s.ClockTrusted = c.known, c.age, c.trusted
		if got := Status(s, "0.1.0", 0); !strings.Contains(got, c.want) {
			t.Errorf("missing %q in\n%s", c.want, got)
		}
	}
}

func startServer(t *testing.T, opt Options) (path string, done <-chan error, cancel func()) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "ctrl.sock")
	opt.Path = path
	if opt.Version == "" {
		opt.Version = "0.1.0"
	}
	ctx, cancelFn := context.WithCancel(context.Background())
	ch := make(chan error, 1)
	go func() { ch <- Serve(ctx, opt) }()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, err := os.Stat(path); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("socket did not appear")
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Cleanup(cancelFn)
	return path, ch, cancelFn
}

func rawRequest(t *testing.T, path, req string) string {
	t.Helper()
	c, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.Write([]byte(req)); err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	buf := make([]byte, 4096)
	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	for {
		n, err := c.Read(buf)
		b.Write(buf[:n])
		if err != nil {
			break
		}
	}
	return b.String()
}

// TestTranscript replays the requests in docs/reference/test-vectors/ctrl-socket-transcript.txt
// against a fake controller and checks the replies and the commands it receives (SPEC §13.1).
func TestTranscript(t *testing.T) {
	fc := newFake()
	path, _, _ := startServer(t, Options{Controller: fc})
	steps := []struct{ req, want string }{
		{"timer\n", "OK mode=Timer\n"},
		{"t1 on 23:30 06:15\n", "OK timer updated\n"},
		{"t2 on 12:00 13:00\n", "OK timer updated\n"},
		{"t1 off\n", "OK timer updated\n"},
		{"t1 on\n", "OK timer updated\n"},
		{"t1 on 7:5 8:00\n", "OK timer updated\n"},
		{"t1 on 24:00 01:00\n", "ERR invalid HH:MM\n"},
		{"t1 on 23:59 00:00x\n", "ERR invalid HH:MM\n"},
		{"t2 on 10:00\n", "ERR usage: t1|t2 on|off [HH:MM HH:MM]\n"},
		{"t2 maybe\n", "ERR usage: t1|t2 on|off [HH:MM HH:MM]\n"},
		{"t1\n", replyUnknown + "\n"},
		{"STATUS\n", replyUnknown + "\n"},
		{"on extra\n", replyUnknown + "\n"},
	}
	for _, s := range steps {
		if got := rawRequest(t, path, s.req); got != s.want {
			t.Errorf("%q: got %q, want %q", s.req, got, s.want)
		}
	}
	got := rawRequest(t, path, "status\r\n")
	for _, want := range []string{
		"mode:               Timer\n",
		"timer_1:            enabled (07:05 - 08:00)\n",
		"timer_2:            enabled (12:00 - 13:00)\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("status missing %q:\n%s", want, got)
		}
	}
	for _, s := range []struct{ req, want string }{
		{"on\n", "OK mode=On\n"},
		{"reset\n", "OK bridge reset\n"},
		{"off\n", "OK mode=Off\n"},
		{"delay off\n", "OK start delay off\n"},
		{"delay on\n", "OK start delay on\n"},
		{"delay maybe\n", replyUnknown + "\n"},
		{"mock plug\n", replyUnknown + "\n"}, // not --mock
		{"reboot\n", replyUnknown + "\n"},    // only the ESPHome API can reboot (SPEC §8.8)
		{"restart\n", replyUnknown + "\n"},
		{"smart\n", "OK mode=Smart\n"},
		{"boost on\n", "OK boost on\n"},
		{"boost off\n", "OK boost off\n"},
		{"boost\n", "ERR usage: boost on|off\n"},
		{"dispatch 2030-01-01T23:30:00Z/2030-01-02T05:30:00Z 2030-01-02T13:00:00Z/2030-01-02T13:30:00Z\n", "OK dispatches set (2 held)\n"},
		{"dispatch clear\n", "OK dispatches cleared\n"},
		{"dispatch tomorrow\n", "ERR usage: dispatch clear | dispatch START/END [START/END ...]\n"},
		{"off\n", "OK mode=Off\n"},
		{"boost on\n", "ERR invalid command: Boost needs mode Timer or Smart\n"},
	} {
		if got := rawRequest(t, path, s.req); got != s.want {
			t.Errorf("%q: got %q, want %q", s.req, got, s.want)
		}
	}
	if got := rawRequest(t, path, "status\n"); !strings.Contains(got, "mode:               Off\n") {
		t.Errorf("final status:\n%s", got)
	}
	want := []model.Command{
		model.SetMode{Mode: model.ModeTimer},
		model.SetTimerWindow{Index: 0, Start: 23*60 + 30, End: 6*60 + 15},
		model.SetTimerWindow{Index: 1, Start: 12 * 60, End: 13 * 60},
		model.SetTimerEnabled{Index: 0, Enabled: false},
		model.SetTimerEnabled{Index: 0, Enabled: true},
		model.SetTimerWindow{Index: 0, Start: 7*60 + 5, End: 8 * 60},
		model.SetMode{Mode: model.ModeOn},
		model.ResetBridge{},
		model.SetMode{Mode: model.ModeOff},
		model.SetRandomStartDelay{On: false},
		model.SetRandomStartDelay{On: true},
		model.SetMode{Mode: model.ModeSmart},
		model.SetBoost{On: true},
		model.SetBoost{On: false},
		model.SetDispatches{List: transcriptList},
		model.SetDispatches{},
		model.SetMode{Mode: model.ModeOff},
		model.SetBoost{On: true},
	}
	fc.mu.Lock()
	defer fc.mu.Unlock()
	if len(fc.cmds) != len(want) {
		t.Fatalf("commands = %v", fc.cmds)
	}
	for i := range want {
		if fc.cmds[i] != want[i] {
			t.Errorf("command %d = %#v, want %#v", i, fc.cmds[i], want[i])
		}
	}
}

// transcriptList is the list sent by the two-window dispatch request of the transcript.
var transcriptList = func() model.DispatchList {
	l, err := model.NewDispatchList([]model.Window{
		{Start: 1893540600, End: 1893562200}, {Start: 1893589200, End: 1893591000}})
	if err != nil {
		panic(err)
	}
	return l
}()

func TestF1_19_SmartAndBoost(t *testing.T) {
	fc := newFake()
	opt := Options{Controller: fc}
	h := func(line string) string { return Handle(context.Background(), opt, line) }
	if got := h("smart"); got != "OK mode=Smart" {
		t.Errorf("smart: %q", got)
	}
	if got := h("boost on"); got != "OK boost on" {
		t.Errorf("boost on: %q", got)
	}
	if got := h("boost off"); got != "OK boost off" {
		t.Errorf("boost off: %q", got)
	}
	fc.mu.Lock()
	if fc.cmds[0] != (model.SetMode{Mode: model.ModeSmart}) || fc.cmds[1] != (model.SetBoost{On: true}) || fc.cmds[2] != (model.SetBoost{On: false}) {
		t.Errorf("commands %v", fc.cmds)
	}
	fc.mu.Unlock()
	h("off")
	if got := h("boost on"); got != "ERR invalid command: Boost needs mode Timer or Smart" {
		t.Errorf("boost on in Off: %q", got)
	}
	for _, l := range []string{"boost", "boost maybe", "boost on now"} {
		if got := h(l); got != replyBoostUsage {
			t.Errorf("%q: %q", l, got)
		}
	}
	if got := h("Smart"); got != replyUnknown {
		t.Errorf("Smart: %q", got)
	}
}

func TestF1_19_Dispatch(t *testing.T) {
	const w = "2030-01-01T00:00:00Z/2030-01-01T01:00:00Z"
	fc := newFake()
	opt := Options{Controller: fc}
	h := func(line string) string { return Handle(context.Background(), opt, line) }
	received := func() []model.Command {
		fc.mu.Lock()
		defer fc.mu.Unlock()
		return append([]model.Command(nil), fc.cmds...)
	}

	if got := h("dispatch 2030-01-01T23:30:00Z/2030-01-02T05:30:00Z 2030-01-02T13:00:00Z/2030-01-02T13:30:00Z"); got != "OK dispatches set (2 held)" {
		t.Errorf("two pairs: %q", got)
	}
	if c := received(); len(c) != 1 || c[0] != (model.SetDispatches{List: transcriptList}) {
		t.Errorf("received %v", c)
	}
	if got := h("dispatch clear"); got != "OK dispatches cleared" {
		t.Errorf("clear: %q", got)
	}
	if c := received(); len(c) != 2 || c[1] != (model.SetDispatches{}) {
		t.Errorf("received %v", c)
	}
	n := len(received())
	for _, l := range []string{"dispatch", "dispatch x", "dispatch 2030-01-01T00:00:00Z", "dispatch clear now"} {
		if got := h(l); got != replyDispatchUsage {
			t.Errorf("%q: %q", l, got)
		}
	}
	if got := h("dispatch 2030-01-01T01:00:00Z/2030-01-01T00:00:00Z"); got != "ERR invalid dispatch list: window 1: end is not after start" {
		t.Errorf("end before start: %q", got)
	}
	if len(received()) != n {
		t.Errorf("rejected requests reached the controller: %v", received()[n:])
	}
	line := func(k int) string { return "dispatch" + strings.Repeat(" "+w, k) }
	if len(line(5)) != 218 || len(line(6)) != 260 {
		t.Fatalf("line lengths %d, %d", len(line(5)), len(line(6)))
	}
	if got := h(line(5)); got != "OK dispatches set (5 held)" {
		t.Errorf("five pairs: %q", got)
	}
	n = len(received())
	if got := h(line(6)); got != replyDispatchLong {
		t.Errorf("six pairs: %q", got)
	}
	path, _, _ := startServer(t, Options{Controller: fc})
	if got := rawRequest(t, path, line(6)+"\n"); got != replyDispatchLong+"\n" {
		t.Errorf("six pairs through the socket: %q", got)
	}
	if got := rawRequest(t, path, line(5)+"\n"); got != "OK dispatches set (5 held)\n" {
		t.Errorf("five pairs through the socket: %q", got)
	}
	if c := received(); len(c) != n+1 {
		t.Errorf("commands after the long requests: %v", c[n:])
	}
}

func TestResetFailed(t *testing.T) {
	fc := newFake()
	fc.resetErr = errors.New("SPI bridge chip not responding (SPR=0x00)")
	if got := Handle(context.Background(), Options{Controller: fc}, "reset"); got != "ERR bridge reset failed" {
		t.Errorf("got %q", got)
	}
}

func TestMockPassthrough(t *testing.T) {
	var got []string
	opt := Options{Controller: newFake(), Mock: func(arg string) error {
		if arg == "bogus" {
			return errors.New("unknown mock scenario \"bogus\"")
		}
		got = append(got, arg)
		return nil
	}}
	for _, c := range []struct{ req, want string }{
		{"mock plug", "OK mock plug"},
		{"mock offline", "OK mock offline"},
		{"mock bogus", `ERR unknown mock scenario "bogus"`},
		{"mock ", replyMockUsage},
		{"mock a b", replyMockUsage},
		{"mock", replyUnknown},
	} {
		if r := Handle(context.Background(), opt, c.req); r != c.want {
			t.Errorf("%q: got %q, want %q", c.req, r, c.want)
		}
	}
	if strings.Join(got, ",") != "plug,offline" {
		t.Errorf("mock calls = %v", got)
	}
}

func TestParseHHMM(t *testing.T) {
	for in, want := range map[string]int{"00:00": 0, "7:5": 425, "23:59": 1439, "07:05": 425} {
		if v, ok := ParseHHMM(in); !ok || int(v) != want {
			t.Errorf("%q = %d,%v", in, v, ok)
		}
	}
	for _, in := range []string{"24:00", "12:60", "1:2:3", "", ":", "12", "123:00", "12:000", "-1:00", "+1:00", "1 :00", "00:00x"} {
		if _, ok := ParseHHMM(in); ok {
			t.Errorf("%q accepted", in)
		}
	}
}

func TestSocketLifecycle(t *testing.T) {
	path, done, cancel := startServer(t, Options{Controller: newFake()})
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&os.ModeSocket == 0 || fi.Mode().Perm() != 0o660 {
		t.Errorf("socket mode = %v, want socket 0660", fi.Mode())
	}
	// An over-long request without a newline is cut at 255 bytes and rejected.
	if got := rawRequest(t, path, strings.Repeat("a", 300)); got != replyUnknown+"\n" {
		t.Errorf("long request: %q", got)
	}
	// A request with no newline, closed by the client, still gets its reply.
	c, _ := net.Dial("unix", path)
	c.Write([]byte("on"))
	c.(*net.UnixConn).CloseWrite()
	buf := make([]byte, 64)
	n, _ := c.Read(buf)
	c.Close()
	if string(buf[:n]) != "OK mode=On\n" {
		t.Errorf("half-closed request: %q", buf[:n])
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Serve did not return")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("socket not removed: %v", err)
	}
}

func TestSilentClientTimesOut(t *testing.T) {
	path, _, _ := startServer(t, Options{Controller: newFake()})
	c, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	start := time.Now()
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	n, _ := c.Read(make([]byte, 16))
	if n != 0 || time.Since(start) > 3*time.Second {
		t.Errorf("silent client: n=%d after %v", n, time.Since(start))
	}
}

func TestStaleSocketReplaced(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ctrl.sock")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, Options{Path: path, Controller: newFake()}) }()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if fi, err := os.Stat(path); err == nil && fi.Mode()&os.ModeSocket != 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("socket did not replace the stale file")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
}

func TestRequest(t *testing.T) {
	path, _, _ := startServer(t, Options{Controller: newFake()})
	reply, isErr, err := Request(path, "timer")
	if err != nil || isErr || reply != "OK mode=Timer\n" {
		t.Errorf("timer: %q %v %v", reply, isErr, err)
	}
	reply, isErr, err = Request(path, "bogus")
	if err != nil || !isErr || reply != replyUnknown+"\n" {
		t.Errorf("bogus: %q %v %v", reply, isErr, err)
	}
	if _, _, err := Request(filepath.Join(t.TempDir(), "none.sock"), "status"); err == nil {
		t.Error("expected connect error")
	}
}

func FuzzCtrlLine(f *testing.F) {
	for _, s := range []string{"status", "t1 on 00:30 05:30", "t2 off", "mock plug", "delay on", "t1 on 7:5 8:00", "\x00", "t1 on : :",
		"boost on", "dispatch clear", "dispatch 2030-01-01T23:30:00Z/2030-01-02T05:30:00Z",
		"confirm 2030-01-01T23:30:00Z"} {
		f.Add(s)
	}
	opt := Options{Controller: newFake(), Mock: func(string) error { return nil }}
	f.Fuzz(func(t *testing.T, line string) {
		r := Handle(context.Background(), opt, line)
		if r == "" {
			t.Fatal("empty reply")
		}
		if _, err := readRequest(strings.NewReader(line)); err != nil && line != "" {
			t.Fatal(err)
		}
	})
}

func TestF3_2_ConfirmCommand(t *testing.T) {
	ts := time.Date(2030, 1, 1, 23, 30, 0, 0, time.UTC).Unix()
	fc := newFake()
	fc.snap.ClockTrusted = true
	fc.snap.UnconfirmedBlocks = 2
	fc.snap.HasNextBackfill = true
	fc.snap.NextBackfill = model.BackfillBlock{Entry: model.LogEntry{Start: ts, KWh: 1.5, OffPeak: true}}
	opt := Options{Controller: fc}
	h := func(line string) string { return Handle(context.Background(), opt, line) }

	if st := h("status"); !strings.Contains(st, "backfill_pending:   2 (oldest 2030-01-01T23:30:00Z)\n") {
		t.Fatalf("status missing backfill_pending:\n%s", st)
	}
	if got := h("confirm"); got != replyConfirmUsage {
		t.Errorf("confirm usage: %q", got)
	}
	if got := h("confirm 2030-01-01T23:15:00Z"); !strings.HasPrefix(got, "ERR bad half-hour ") {
		t.Errorf("non-half-hour: %q", got)
	}
	if got := h("confirm " + strings.Repeat("2030-01-01T23:30:00Z ", 12)); got != replyConfirmLong {
		t.Errorf("overlong confirm: %q", got)
	}
	many := strings.Repeat("a ", 65)
	if got := h("confirm " + strings.TrimSpace(many)); got != "ERR too many blocks (at most 64)" {
		t.Errorf(">64 confirm: %q", got)
	}

	// Out-of-order + duplicate timestamps normalized to sorted unique starts.
	ts2 := ts + 1800
	if got := h("confirm 2030-01-02T01:00:00+01:00 2030-01-01T23:30:00Z 2030-01-01T23:30:00+00:00"); got != "OK confirmed (1 unconfirmed remaining)" {
		t.Fatalf("valid confirm: %q", got)
	}
	fc.mu.Lock()
	last := fc.cmds[len(fc.cmds)-1].(model.ConfirmBlocks)
	fc.mu.Unlock()
	if len(last.Starts) != 2 || last.Starts[0] != ts || last.Starts[1] != ts2 {
		t.Fatalf("ConfirmBlocks.Starts = %v, want [%d %d]", last.Starts, ts, ts2)
	}

	// Untrusted clock propagates controller error cleanly.
	fc.mu.Lock()
	fc.snap.ClockTrusted = false
	fc.mu.Unlock()
	if got := h("confirm 2030-01-02T00:00:00Z"); got != "ERR clock is not trusted" {
		t.Errorf("untrusted clock confirm: %q", got)
	}
}

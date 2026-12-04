// SPDX-License-Identifier: MIT

package state

import (
	"bytes"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Picardas/ev-zero/internal/model"
)

// Settings-only wrappers for the tests that predate the clock record.
func loadSettings(path string) (model.Settings, []string, error) {
	f, w, err := Load(path)
	return f.Settings, w, err
}

func parseSettings(b []byte) (model.Settings, []string) {
	f, w := Parse(b)
	return f.Settings, w
}

func formatSettings(s model.Settings) []byte { return Format(File{Settings: s}) }

func saveSettings(path string, s model.Settings) error { return Save(path, File{Settings: s}) }

// exampleFile reads state-file-example.txt from docs/reference/test-vectors.
func exampleFile(t testing.TB) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "docs", "reference", "test-vectors", "state-file-example.txt"))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestLoadStateFileExample(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state")
	if err := os.WriteFile(path, exampleFile(t), 0o600); err != nil {
		t.Fatal(err)
	}
	s, warns, err := loadSettings(path)
	if err != nil || len(warns) != 0 {
		t.Fatalf("Load: %v %q", err, warns)
	}
	want := model.Settings{
		Mode: model.ModeOff,
		Timers: [2]model.Timer{
			{Enabled: true, Start: 425, End: 480},
			{Enabled: true, Start: 720, End: 780},
		},
		VoltageCorrection: 77.8,
		EnergyTotalKWh:    0.003731,
		RandomStartDelay:  true, // key absent, so the default applies
		Tariff:            model.DefaultSettings().Tariff,
	}
	if s != want {
		t.Fatalf("got %+v\nwant %+v", s, want)
	}
}

func TestMissingFileIsSilent(t *testing.T) {
	s, warns, err := loadSettings(filepath.Join(t.TempDir(), "nope"))
	if err != nil || warns != nil || s != model.DefaultSettings() {
		t.Fatalf("got %+v %q %v", s, warns, err)
	}
}

func TestLoadErrors(t *testing.T) {
	dir := t.TempDir()
	// A directory cannot be read as a file.
	if s, _, err := loadSettings(dir); err == nil || s != model.DefaultSettings() {
		t.Errorf("Load(dir) = %+v, %v", s, err)
	}
	big := filepath.Join(dir, "big")
	if err := os.WriteFile(big, bytes.Repeat([]byte("x"), maxFileBytes+1), 0o600); err != nil {
		t.Fatal(err)
	}
	if s, _, err := loadSettings(big); err == nil || s != model.DefaultSettings() {
		t.Errorf("Load(big) = %+v, %v", s, err)
	}
	if os.Geteuid() != 0 {
		noread := filepath.Join(dir, "noread")
		if err := os.WriteFile(noread, []byte("mode=Timer\n"), 0o000); err != nil {
			t.Fatal(err)
		}
		if s, _, err := loadSettings(noread); err == nil || s != model.DefaultSettings() {
			t.Errorf("Load(noread) = %+v, %v", s, err)
		}
	}
}

func TestDefaults(t *testing.T) {
	s, warns := parseSettings(nil)
	d := model.DefaultSettings()
	if s != d || warns != nil {
		t.Fatalf("got %+v %q", s, warns)
	}
	if d.Mode != model.ModeOff || d.Timers[0] != (model.Timer{Start: 30, End: 270}) ||
		d.Timers[1] != (model.Timer{}) || d.VoltageCorrection != 77.8 || !d.RandomStartDelay {
		t.Fatalf("defaults %+v", d)
	}
}

func TestPowerLossDowngrade(t *testing.T) {
	for _, mode := range []string{"On", "on", "ON"} {
		s, warns := parseSettings([]byte("mode=" + mode + "\n"))
		if s.Mode != model.ModeOff || !slices.Contains(warns, PowerLossWarning) {
			t.Errorf("mode=%s: got %v %q", mode, s.Mode, warns)
		}
	}
	for in, want := range map[string]model.Mode{"Timer": model.ModeTimer, "timer": model.ModeTimer, "off": model.ModeOff} {
		s, warns := parseSettings([]byte("mode=" + in))
		if s.Mode != want || len(warns) != 0 {
			t.Errorf("mode=%s: got %v %q", in, s.Mode, warns)
		}
	}
}

func TestInvalidFieldsKeepDefaults(t *testing.T) {
	cases := []string{
		"mode=Charging",
		"mode=",
		"t1_enabled=2",
		"t1_enabled=yes",
		"t2_enabled=",
		"t1_start=1440",
		"t1_start=-1",
		"t1_end=abc",
		"t2_start=99999",
		"t2_end=4.5",
		"voltage_correction=49.99",
		"voltage_correction=150.01",
		"voltage_correction=NaN",
		"voltage_correction=Inf",
		"voltage_correction=x",
		"energy_total_kwh=-0.1",
		"energy_total_kwh=1e10",
		"energy_total_kwh=NaN",
		"energy_total_kwh=+Inf",
		"random_start_delay=true",
	}
	for _, c := range cases {
		s, warns := parseSettings([]byte(c + "\n"))
		if s != model.DefaultSettings() || len(warns) != 1 || !strings.Contains(warns[0], "invalid") {
			t.Errorf("%q: got %+v %q", c, s, warns)
		}
	}
	// Invalid lines do not disturb valid ones.
	s, warns := parseSettings([]byte("t1_start=9999\nt1_end=100\n"))
	if s.Timers[0].Start != 30 || s.Timers[0].End != 100 || len(warns) != 1 {
		t.Errorf("mixed: %+v %q", s, warns)
	}
}

func TestBoundaries(t *testing.T) {
	s, warns := parseSettings([]byte("t1_start=0\nt1_end=1439\nvoltage_correction=50\nt2_start=1439\n" +
		"energy_total_kwh=1e9\nrandom_start_delay=0\n"))
	if len(warns) != 0 || s.Timers[0].Start != 0 || s.Timers[0].End != 1439 || s.Timers[1].Start != 1439 ||
		s.VoltageCorrection != 50 || s.EnergyTotalKWh != 1e9 || s.RandomStartDelay {
		t.Fatalf("got %+v %q", s, warns)
	}
	s, _ = parseSettings([]byte("voltage_correction=150\n"))
	if s.VoltageCorrection != 150 {
		t.Fatalf("150: %v", s.VoltageCorrection)
	}
}

func TestToleratesCRLFUnknownAndTruncation(t *testing.T) {
	ex := exampleFile(t)
	crlf := bytes.ReplaceAll(ex, []byte("\n"), []byte("\r\n"))
	crlf = append(crlf, []byte("future_key=whatever\r\n\r\n# comment\r\nnoequals\r\n")...)
	want, _ := parseSettings(ex)
	if got, warns := parseSettings(crlf); got != want || len(warns) != 0 {
		t.Fatalf("CRLF: %+v %q", got, warns)
	}
	// Truncating anywhere never panics and only loses or keeps fields.
	for i := range ex {
		s, _ := parseSettings(ex[:i])
		if s.Mode != model.ModeOff {
			t.Fatalf("truncated at %d: mode %v", i, s.Mode)
		}
	}
	// A truncated last line still yields a valid prefix value.
	s, _ := parseSettings([]byte("t1_enabled=1\nt1_start=42"))
	if !s.Timers[0].Enabled || s.Timers[0].Start != 42 {
		t.Fatalf("truncated: %+v", s)
	}
}

func TestVersionWarning(t *testing.T) {
	_, warns := parseSettings([]byte("version=2\n"))
	if len(warns) != 1 || !strings.Contains(warns[0], "version") {
		t.Fatalf("got %q", warns)
	}
}

func TestRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state")
	in := model.Settings{
		Mode: model.ModeTimer,
		Timers: [2]model.Timer{
			{Enabled: true, Start: 30, End: 330},
			{Enabled: false, Start: 1380, End: 60},
		},
		VoltageCorrection: 101.25,
		EnergyTotalKWh:    1234.567891,
		RandomStartDelay:  false,
		Tariff:            model.DefaultSettings().Tariff,
	}
	if err := saveSettings(path, in); err != nil {
		t.Fatal(err)
	}
	got, warns, err := loadSettings(path)
	if err != nil || len(warns) != 0 || got != in {
		t.Fatalf("got %+v %q %v", got, warns, err)
	}
	fi, err := os.Stat(path)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v %v", fi.Mode(), err)
	}
	entries, _ := os.ReadDir(filepath.Dir(path))
	if len(entries) != 1 {
		t.Fatalf("temp file left behind: %v", entries)
	}
	b, _ := os.ReadFile(path)
	wantText := "version=1\nmode=Timer\nt1_enabled=1\nt1_start=30\nt1_end=330\nt2_enabled=0\nt2_start=1380\n" +
		"t2_end=60\nvoltage_correction=101.25\nenergy_total_kwh=1234.567891\nrandom_start_delay=0\n"
	if string(b) != wantText {
		t.Fatalf("file:\n%s", b)
	}

	// On is written as On and comes back as Off.
	in.Mode = model.ModeOn
	if err := saveSettings(path, in); err != nil {
		t.Fatal(err)
	}
	got, warns, _ = loadSettings(path)
	if got.Mode != model.ModeOff || !slices.Equal(warns, []string{PowerLossWarning}) {
		t.Fatalf("On reload: %v %q", got.Mode, warns)
	}
}

func TestSaveReplacesStaleTemp(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state")
	tmp := path + ".tmp." + strconv.Itoa(os.Getpid())
	if err := os.WriteFile(tmp, []byte("junk junk junk junk junk junk junk junk"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := saveSettings(path, model.DefaultSettings()); err != nil {
		t.Fatal(err)
	}
	fi, _ := os.Stat(path)
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", fi.Mode())
	}
	if _, err := os.Stat(tmp); !os.IsNotExist(err) {
		t.Fatalf("temp still exists: %v", err)
	}
}

func TestSaveErrors(t *testing.T) {
	dir := t.TempDir()
	if err := saveSettings(filepath.Join(dir, "missing", "state"), model.DefaultSettings()); err == nil {
		t.Error("save into missing dir succeeded")
	}
	// Renaming over a directory fails; the temp file must be cleaned up.
	target := filepath.Join(dir, "isdir")
	if err := os.MkdirAll(filepath.Join(target, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := saveSettings(target, model.DefaultSettings()); err == nil {
		t.Error("rename over non-empty dir succeeded")
	}
	if m, _ := filepath.Glob(target + ".tmp.*"); len(m) != 0 {
		t.Errorf("temp left: %v", m)
	}
}

func TestFormatNonFinite(t *testing.T) {
	s := model.DefaultSettings()
	s.VoltageCorrection = math.NaN()
	s.EnergyTotalKWh = math.NaN()
	got, warns := parseSettings(formatSettings(s))
	if len(warns) != 0 || got != model.DefaultSettings() {
		t.Fatalf("got %+v %q", got, warns)
	}
}

const testBootID = "6f1c9a3e-2b4d-4e8f-9a1b-0c2d3e4f5a6b"

func TestClockRecord(t *testing.T) {
	rec := model.ClockSync{BootID: testBootID, Boottime: 3725 * time.Second}
	cases := []struct {
		name  string
		in    string
		want  model.ClockSync
		warns int
	}{
		{"absent", "mode=Timer\n", model.ClockSync{}, 0},
		{"valid", "clock_sync_boot_id=" + testBootID + "\nclock_sync_boottime_s=3725\n", rec, 0},
		{"either order, CRLF", "clock_sync_boottime_s=3725\r\nclock_sync_boot_id=" + testBootID + "\r\n", rec, 0},
		{"zero boottime", "clock_sync_boot_id=" + testBootID + "\nclock_sync_boottime_s=0\n", model.ClockSync{BootID: testBootID}, 0},
		{"id only", "clock_sync_boot_id=" + testBootID + "\n", model.ClockSync{}, 1},
		{"boottime only", "clock_sync_boottime_s=3725\n", model.ClockSync{}, 1},
		{"upper-case id", "clock_sync_boot_id=" + strings.ToUpper(testBootID) + "\nclock_sync_boottime_s=1\n", model.ClockSync{}, 1},
		{"short id", "clock_sync_boot_id=6f1c9a3e\nclock_sync_boottime_s=1\n", model.ClockSync{}, 1},
		{"negative", "clock_sync_boot_id=" + testBootID + "\nclock_sync_boottime_s=-1\n", model.ClockSync{}, 1},
		{"fraction", "clock_sync_boot_id=" + testBootID + "\nclock_sync_boottime_s=1.5\n", model.ClockSync{}, 1},
		{"too large", "clock_sync_boot_id=" + testBootID + "\nclock_sync_boottime_s=99999999999\n", model.ClockSync{}, 1},
	}
	for _, c := range cases {
		f, warns := Parse([]byte(c.in))
		if f.Clock != c.want || len(warns) != c.warns {
			t.Errorf("%s: got %+v %q", c.name, f.Clock, warns)
		}
		if f.Settings.Mode == model.ModeOn {
			t.Errorf("%s: mode", c.name)
		}
	}
}

func TestClockRecordRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state")
	in := File{Settings: model.DefaultSettings(), Clock: model.ClockSync{BootID: testBootID, Boottime: 90*time.Minute + 999*time.Millisecond}}
	if err := Save(path, in); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	if !strings.HasSuffix(string(b), "random_start_delay=1\nclock_sync_boot_id="+testBootID+"\nclock_sync_boottime_s=5400\n") {
		t.Fatalf("file:\n%s", b)
	}
	got, warns, err := Load(path)
	// Floored to whole seconds: the record can only look older.
	if err != nil || len(warns) != 0 || got.Settings != in.Settings || got.Clock != (model.ClockSync{BootID: testBootID, Boottime: 90 * time.Minute}) {
		t.Fatalf("got %+v %q %v", got, warns, err)
	}
	// No record, or an invalid one, writes no clock keys.
	for _, c := range []model.ClockSync{{}, {BootID: "nope", Boottime: time.Hour}, {BootID: testBootID, Boottime: -time.Second}} {
		if out := string(Format(File{Settings: model.DefaultSettings(), Clock: c})); strings.Contains(out, "clock_sync") {
			t.Errorf("%+v written:\n%s", c, out)
		}
	}
}

func FuzzStateFile(f *testing.F) {
	f.Add(exampleFile(f))
	f.Add(formatSettings(model.DefaultSettings()))
	f.Add(Format(File{Settings: model.DefaultSettings(), Clock: model.ClockSync{BootID: testBootID, Boottime: time.Hour}}))
	f.Add([]byte("mode=Smart\ndispatch=2026-12-02T23:30:00Z/2026-12-03T05:30:00Z\ndispatch=2026-12-01T01:00:00+01:00/2026-12-01T02:00:00Z\n"))
	f.Add([]byte("dispatch=9999-12-31T22:00:00Z/9999-12-31T23:59:59Z\n"))
	f.Add([]byte("peak_rate=0.3000\noff_peak_rate=0.0700\ncost_off_peak_kwh=12.345678\ncost_peak_kwh=3.500000\ncost_off_peak=0.8642\ncost_peak=1.0500\ncost_untimed_kwh=0.250000\ncost_last_block=1796254200\ncap_day=20261202\ncap_seconds=3600\nblock_start=1796256000\nblock_kwh=1.234567\nblock_charge_s=600\nblock_cap_s=3600\nblock_flags=du\n"))
	f.Add([]byte("unlogged=2026-12-02T23:30:00Z 3.712345 off-peak 0.0700 0.2599 s -\nunlogged=2026-12-03T00:00:00Z 3.700000 off-peak 0.0700 0.2590 sd -\n"))
	f.Add([]byte("cost_peak_kwh=0.0000004\n"))
	f.Add([]byte("cost_off_peak=0.00004\n"))
	f.Add([]byte("peak_rate=0.3000\noff_peak_rate=0.0700\nrates_set_unix=1796254200\noff_peak_start=1380\noff_peak_end=300\ncurrency=EUR\nsix_hour_rule=1\n"))
	f.Add([]byte("mode=On\r\nt1_start=1439\r\nvoltage_correction=1e308\n=\n==\nrandom_start_delay=1"))
	f.Fuzz(func(t *testing.T, data []byte) {
		file, _ := Parse(data)
		s := file.Settings
		if s.Mode == model.ModeOn || s.Mode > model.ModeSmart {
			t.Fatalf("mode %v", s.Mode)
		}
		for _, tm := range s.Timers {
			if tm.Start >= 1440 || tm.End >= 1440 {
				t.Fatalf("timer %+v", tm)
			}
		}
		if !(s.VoltageCorrection >= 50 && s.VoltageCorrection <= 150) || !(s.EnergyTotalKWh >= 0 && s.EnergyTotalKWh <= 1e9) {
			t.Fatalf("range %+v", s)
		}
		if c := file.Clock; c != (model.ClockSync{}) && (!model.ValidBootID(c.BootID) || c.Boottime < 0) {
			t.Fatalf("clock %+v", c)
		}
		// Format is a fixed point after one round trip.
		out := Format(file)
		f2, warns := Parse(out)
		if len(warns) != 0 || !bytes.Equal(Format(f2), out) {
			t.Fatalf("round trip %q -> %q (%q)", out, Format(f2), warns)
		}
	})
}

func smartSettings(t *testing.T) model.Settings {
	t.Helper()
	d, err := model.NewDispatchList([]model.Window{
		{Start: 1796254200, End: 1796275800},
		{Start: 1796300000, End: 1796310000},
		{Start: 1796200000, End: 1796210000},
	})
	if err != nil {
		t.Fatal(err)
	}
	s := model.DefaultSettings()
	s.Mode = model.ModeSmart
	s.Dispatches = d
	return s
}

func TestF1_5_DispatchRoundTrip(t *testing.T) {
	s := smartSettings(t)
	out := Format(File{Settings: s})
	f, warns := Parse(out)
	if len(warns) != 0 || f.Settings != s {
		t.Fatalf("round trip: %v, %+v", warns, f.Settings)
	}
	text := string(out)
	if !strings.Contains(text, "mode=Smart\n") || strings.Count(text, "dispatch=") != 3 {
		t.Fatalf("file text %q", text)
	}
	prev := -1
	for _, w := range s.Dispatches.Windows() {
		i := strings.Index(text, "dispatch="+w.String())
		if i <= prev {
			t.Fatalf("windows not in start order: %q", text)
		}
		prev = i
	}
}

func TestF1_5_SmartPersists(t *testing.T) {
	for _, m := range []string{"Smart", "smart"} {
		f, warns := Parse([]byte("version=1\nmode=" + m + "\n"))
		if len(warns) != 0 || f.Settings.Mode != model.ModeSmart {
			t.Errorf("mode=%s: %v, %v", m, f.Settings.Mode, warns)
		}
	}
}

func TestF1_24_OldFileLoadsSilently(t *testing.T) {
	f, warns := Parse(exampleFile(t))
	if len(warns) != 0 || f.Settings.Dispatches != (model.DispatchList{}) {
		t.Errorf("warnings %q, list %+v", warns, f.Settings.Dispatches)
	}
}

func TestF1_9_DispatchInvalidInFile(t *testing.T) {
	const good = "dispatch=2026-12-02T23:30:00Z/2026-12-03T05:30:00Z\n"
	var many strings.Builder
	for i := 0; i < 17; i++ {
		fmt.Fprintf(&many, "dispatch=%s\n", model.Window{Start: int64(1000 + i*100), End: int64(1050 + i*100)})
	}
	cases := map[string]string{
		"17 lines":      many.String(),
		"unparsable":    good + "dispatch=nonsense\n" + good,
		"end before":    good + "dispatch=2026-12-03T05:30:00Z/2026-12-02T23:30:00Z\n",
		"18 lines":      many.String() + many.String(),
		"bad then many": "dispatch=x\n" + many.String(),
	}
	for name, body := range cases {
		f, warns := Parse([]byte("version=1\nmode=Smart\nt1_start=425\n" + body + "voltage_correction=90.00\n"))
		if len(warns) != 1 || !strings.HasPrefix(warns[0], "state file: invalid dispatch list (ignored): ") {
			t.Errorf("%s: warnings %q", name, warns)
		}
		if f.Settings.Dispatches != (model.DispatchList{}) || f.Settings.Mode != model.ModeSmart ||
			f.Settings.Timers[0].Start != 425 || f.Settings.VoltageCorrection != 90 {
			t.Errorf("%s: settings %+v", name, f.Settings)
		}
	}
}

func nonDefaultTariff() model.Tariff {
	return model.Tariff{PeakRate: 0.3, PeakSet: true, OffPeakRate: 0.07, OffPeakSet: true,
		RatesSetAt: 1796254200, OffPeakStart: 1380, OffPeakEnd: 300, Currency: "EUR", SixHourRule: true}
}

func TestF2_1_TariffRoundTrip(t *testing.T) {
	s := model.DefaultSettings()
	s.Tariff = nonDefaultTariff()
	out := formatSettings(s)
	got, warns := parseSettings(out)
	if len(warns) != 0 || got != s {
		t.Fatalf("got %+v %q\nfile %q", got, warns, out)
	}
	def := string(formatSettings(model.DefaultSettings()))
	for _, k := range []string{"peak_rate", "off_peak_rate", "rates_set_unix", "off_peak_start", "off_peak_end", "currency", "six_hour_rule"} {
		if strings.Contains(def, k+"=") {
			t.Errorf("default settings write %s", k)
		}
	}
}

func TestF2_1_TariffInvalidInFile(t *testing.T) {
	for _, line := range []string{
		"peak_rate=-0.1", "peak_rate=10.0001", "peak_rate=NaN", "peak_rate=abc",
		"off_peak_rate=-0.1", "off_peak_rate=10.0001", "off_peak_rate=NaN", "off_peak_rate=abc",
		"off_peak_start=1440", "off_peak_end=1440", "currency=XXX", "currency=gbp",
		"six_hour_rule=2", "rates_set_unix=0", "rates_set_unix=-5",
	} {
		s, warns := parseSettings([]byte("version=1\nmode=Timer\n" + line + "\n"))
		if len(warns) != 1 || !strings.HasPrefix(warns[0], "state file: invalid ") {
			t.Errorf("%s: warnings %q", line, warns)
		}
		want := model.DefaultSettings()
		want.Mode = model.ModeTimer
		if s != want {
			t.Errorf("%s: settings %+v", line, s)
		}
	}
}

func costState(open bool) model.CostState {
	c := model.CostState{OffPeakKWh: 12.345678, PeakKWh: 3.5, OffPeakCost: 0.8642, PeakCost: 1.05, UntimedKWh: 0.25,
		LastStart: 1796254200, CapDay: 20261202, CapSeconds: 3600}
	if open {
		c.Open = model.Block{Start: 1796256000, KWh: 1.234567, ChargeS: 600, CapS: 3600, Dispatch: true, Untimed: true}
	}
	return c
}

func TestF2_10_CostStateRoundTrip(t *testing.T) {
	for _, open := range []bool{false, true} {
		in := File{Settings: model.DefaultSettings(), Cost: costState(open)}
		out := Format(in)
		got, warns := Parse(out)
		if len(warns) != 0 || got.Settings != in.Settings || got.Cost != in.Cost {
			t.Errorf("open=%v: got %+v %q\nfile %q", open, got.Cost, warns, out)
		}
	}
	for _, flags := range []struct {
		d, u bool
		want string
	}{{false, false, "-"}, {true, false, "d"}, {false, true, "u"}, {true, true, "du"}} {
		c := costState(true)
		c.Open.Dispatch, c.Open.Untimed = flags.d, flags.u
		out := Format(File{Settings: model.DefaultSettings(), Cost: c})
		if !strings.Contains(string(out), "block_flags="+flags.want+"\n") {
			t.Errorf("flags %q missing in %q", flags.want, out)
		}
		if got, warns := Parse(out); len(warns) != 0 || got.Cost != c {
			t.Errorf("flags %q: %+v %q", flags.want, got.Cost, warns)
		}
	}
	zero := string(Format(File{Settings: model.DefaultSettings()}))
	for _, k := range []string{"cost_", "cap_", "block_"} {
		if strings.Contains(zero, k) {
			t.Errorf("a zero cost state writes %s keys: %q", k, zero)
		}
	}
}

func TestF2_10_CostStateRounding(t *testing.T) {
	for _, c := range []struct {
		in, key string
		want    float64
		written bool
	}{
		{"cost_peak_kwh=0.0000001\n", "cost_peak_kwh", 0, false},
		{"cost_off_peak=0.00004\n", "cost_off_peak", 0, false},
		{"cost_peak_kwh=0.0000006\n", "cost_peak_kwh", 0.000001, true},
		{"cap_day=20261202\ncap_seconds=12.5\n", "cap_seconds", 13, true},
		{"cost_peak=-0\n", "cost_peak", 0, false},
	} {
		f, warns := Parse([]byte(c.in))
		if len(warns) != 0 {
			t.Errorf("%q: warnings %q", c.in, warns)
		}
		var got float64
		switch c.key {
		case "cost_peak_kwh":
			got = f.Cost.PeakKWh
		case "cost_off_peak":
			got = f.Cost.OffPeakCost
		case "cost_peak":
			got = f.Cost.PeakCost
		case "cap_seconds":
			got = f.Cost.CapSeconds
		}
		if got != c.want || math.Signbit(got) {
			t.Errorf("%q: loaded %v, want %v", c.in, got, c.want)
		}
		out := Format(f)
		if strings.Contains(string(out), c.key+"=") != c.written {
			t.Errorf("%q: written=%v in %q", c.in, !c.written, out)
		}
		f2, _ := Parse(out)
		if !bytes.Equal(Format(f2), out) {
			t.Errorf("%q: not a fixed point: %q then %q", c.in, out, Format(f2))
		}
	}
}

func TestF2_10_CostStateInvalid(t *testing.T) {
	const rest = "t1_start=425\nvoltage_correction=90.00\nsix_hour_rule=1\n"
	block := func(drop string, over map[string]string) string {
		kv := map[string]string{"block_start": "1796256000", "block_kwh": "1.5", "block_charge_s": "60", "block_cap_s": "0", "block_flags": "d"}
		for k, v := range over {
			kv[k] = v
		}
		var b strings.Builder
		for _, k := range []string{"block_start", "block_kwh", "block_charge_s", "block_cap_s", "block_flags"} {
			if k != drop {
				fmt.Fprintf(&b, "%s=%s\n", k, kv[k])
			}
		}
		return b.String()
	}
	for _, c := range []struct{ name, body, warn string }{
		{"negative kwh", "cost_peak_kwh=-1\n", "invalid cost_peak_kwh="},
		{"NaN", "cost_peak=NaN\n", "invalid cost_peak="},
		{"Inf", "cost_off_peak=Inf\n", "invalid cost_off_peak="},
		{"over range", "cost_untimed_kwh=1000000001\n", "invalid cost_untimed_kwh="},
		{"last block 0", "cost_last_block=0\n", "invalid cost_last_block="},
		{"cap_day alone", "cap_day=20261202\n", "invalid cap_day="},
		{"cap_seconds alone", "cap_seconds=60\n", "invalid cap_seconds="},
		{"cap_seconds over range", "cap_day=20261202\ncap_seconds=172801\n", "invalid cap_seconds="},
		{"block key missing", block("block_cap_s", nil), "incomplete open block (ignored)"},
		{"block start 1801", block("", map[string]string{"block_start": "1801"}), "incomplete open block (ignored)"},
		{"block flags x", block("", map[string]string{"block_flags": "x"}), "incomplete open block (ignored)"},
	} {
		f, warns := Parse([]byte("version=1\nmode=Smart\n" + c.body + rest))
		if len(warns) == 0 || !strings.Contains(warns[0], c.warn) {
			t.Errorf("%s: warnings %q", c.name, warns)
		}
		def := File{Settings: f.Settings}
		if f.Cost != (model.CostState{}) {
			t.Errorf("%s: cost %+v, want the default", c.name, f.Cost)
		}
		_ = def
		if f.Settings.Mode != model.ModeSmart || f.Settings.Timers[0].Start != 425 || f.Settings.VoltageCorrection != 90 || !f.Settings.Tariff.SixHourRule {
			t.Errorf("%s: another key was lost: %+v", c.name, f.Settings)
		}
	}
}

func TestF2_9_UnloggedInStateFile(t *testing.T) {
	in := File{Settings: model.DefaultSettings()}
	for _, l := range logExamples[:2] {
		e, err := ParseLogEntry(l)
		if err != nil {
			t.Fatal(err)
		}
		in.Unlogged = append(in.Unlogged, e)
	}
	out := Format(in)
	got, warns := Parse(out)
	if len(warns) != 0 || !slices.Equal(got.Unlogged, in.Unlogged) {
		t.Errorf("got %+v %q\nfile %q", got.Unlogged, warns, out)
	}
	if strings.Count(string(out), "unlogged=") != 2 {
		t.Errorf("file %q", out)
	}
	if strings.Contains(string(Format(File{Settings: model.DefaultSettings()})), "unlogged=") {
		t.Error("no entries, but an unlogged line")
	}
}

func TestF2_9_UnloggedInvalid(t *testing.T) {
	line := func(i int) string {
		return "unlogged=" + FormatLogEntry(model.LogEntry{Start: int64(1796254200 + 1800*i), KWh: 1}) + "\n"
	}
	var nine strings.Builder
	for i := 0; i < 9; i++ {
		nine.WriteString(line(i))
	}
	f, warns := Parse([]byte(nine.String()))
	if len(f.Unlogged) != 8 || len(warns) != 1 || warns[0] != "state file: too many unlogged entries (ignored)" {
		t.Errorf("nine lines: %d kept, %q", len(f.Unlogged), warns)
	}
	f, warns = Parse([]byte(line(0) + "unlogged=nonsense\n" + line(1)))
	if len(f.Unlogged) != 2 || len(warns) != 1 || !strings.HasPrefix(warns[0], "state file: invalid unlogged=") {
		t.Errorf("a bad line: %d kept, %q", len(f.Unlogged), warns)
	}
	f, warns = Parse([]byte(line(0) + line(0) + line(1)))
	if len(f.Unlogged) != 2 || len(warns) != 1 {
		t.Errorf("a repeated start: %d kept, %q", len(f.Unlogged), warns)
	}
}

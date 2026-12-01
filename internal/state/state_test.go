// SPDX-License-Identifier: MIT

package state

import (
	"bytes"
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
	f.Add([]byte("mode=On\r\nt1_start=1439\r\nvoltage_correction=1e308\n=\n==\nrandom_start_delay=1"))
	f.Fuzz(func(t *testing.T, data []byte) {
		file, _ := Parse(data)
		s := file.Settings
		if s.Mode == model.ModeOn || s.Mode > model.ModeTimer {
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

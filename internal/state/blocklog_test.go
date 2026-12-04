// SPDX-License-Identifier: MIT

package state

import (
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Picardas/ev-zero/internal/config"
	"github.com/Picardas/ev-zero/internal/model"
)

var logExamples = []string{
	"2026-12-02T23:30:00Z 3.712345 off-peak 0.0700 0.2599 s -",
	"2026-12-03T00:00:00Z 3.700000 off-peak 0.0700 0.2590 sd -",
	"2026-12-03T14:00:00Z 1.200000 peak 0.3000 0.3600 - -",
	"2026-12-03T14:30:00Z 0.500000 peak - - - -",
}

const logHeader = "# ev-zero half-hour log v1: start kwh band rate cost flags confirmed"

func TestF2_9_LogLineRoundTrip(t *testing.T) {
	for i := 0; i < 32; i++ {
		for _, priced := range []bool{false, true} {
			e := model.LogEntry{Start: 1796254200, KWh: 1.5, OffPeak: i&1 != 0, Standard: i&2 != 0, Dispatch: i&4 != 0,
				OverCap: i&8 != 0, Untimed: i&16 != 0}
			if priced {
				e.Priced, e.Rate, e.Cost = true, 0.07, 0.105
			}
			got, err := ParseLogEntry(FormatLogEntry(e))
			if err != nil || got != e {
				t.Errorf("%+v: got %+v, %v (line %q)", e, got, err, FormatLogEntry(e))
			}
		}
	}
	for _, l := range logExamples {
		e, err := ParseLogEntry(l)
		if err != nil || FormatLogEntry(e) != l {
			t.Errorf("%q: %+v %v -> %q", l, e, err, FormatLogEntry(e))
		}
	}
	if _, err := ParseLogEntry(logExamples[0] + " extra"); err != nil {
		t.Errorf("an eighth field: %v", err)
	}
	long := model.LogEntry{Start: 1796254200, KWh: 1e6, OffPeak: true, Priced: true, Rate: 10, Cost: 1e7,
		Standard: true, Dispatch: true, OverCap: true, Untimed: true}
	if n := len(FormatLogEntry(long)); n != 73 {
		t.Errorf("longest line is %d bytes", n)
	}
	if e, err := ParseLogEntry(FormatLogEntry(long)); err != nil || e != long {
		t.Errorf("longest line: %+v %v", e, err)
	}
}

func TestF2_9_LogLineInvalid(t *testing.T) {
	for _, l := range []string{
		"2026-12-02T23:30:00Z 1.000000 peak - -",
		"2026-12-02T23:30:00+00:00 1.000000 peak - - - -",
		"2026-12-02T23:15:00Z 1.000000 peak - - - -",
		"2026-12-02T23:30:00Z -1 peak - - - -",
		"2026-12-02T23:30:00Z NaN peak - - - -",
		"2026-12-02T23:30:00Z 1000001 peak - - - -",
		"2026-12-02T23:30:00Z 1.000000 cheap - - - -",
		"2026-12-02T23:30:00Z 1.000000 peak - 0.1000 - -",
		"2026-12-02T23:30:00Z 1.000000 peak 11 0.1000 - -",
		"2026-12-02T23:30:00Z 1.000000 peak 0.3000 10000001 - -",
		"2026-12-02T23:30:00Z 1.000000 peak - - ds -",
		"2026-12-02T23:30:00Z 1.000000 peak - - x -",
		"",
	} {
		if e, err := ParseLogEntry(l); err == nil {
			t.Errorf("%q accepted: %+v", l, e)
		}
	}
}

func writeLog(t *testing.T, lines ...string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), config.BlockLogFileName)
	if err := os.WriteFile(p, []byte(strings.Join(lines, "")), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestF2_9_LogScan(t *testing.T) {
	if info, err := ScanBlockLog(filepath.Join(t.TempDir(), "none")); err != nil || info != (BlockLogInfo{}) {
		t.Errorf("missing file: %+v %v", info, err)
	}
	if info, err := ScanBlockLog(writeLog(t, logHeader+"\n")); err != nil || info != (BlockLogInfo{}) {
		t.Errorf("header only: %+v %v", info, err)
	}
	ex := func(i int) string { return logExamples[i] + "\n" }
	info, err := ScanBlockLog(writeLog(t, logHeader+"\n", ex(0), ex(1), "\n", ex(2)))
	if err != nil || info.Entries != 3 || info.Skipped != 0 || info.LastStart != 1796306400 {
		t.Errorf("three entries: %+v %v", info, err)
	}
	info, _ = ScanBlockLog(writeLog(t, ex(1), ex(0), ex(2)))
	if info.Entries != 2 || info.Skipped != 1 {
		t.Errorf("out of order: %+v", info)
	}
	info, _ = ScanBlockLog(writeLog(t, ex(0), strings.Repeat("x", 299)+"\n", ex(1)))
	if info.Entries != 2 || info.Skipped != 1 {
		t.Errorf("300-byte line: %+v", info)
	}
	info, _ = ScanBlockLog(writeLog(t, ex(0), ex(1), logExamples[2]))
	if info.Entries != 2 || info.Skipped != 1 {
		t.Errorf("torn last line: %+v", info)
	}
}

func TestF2_9_LogAppend(t *testing.T) {
	e1 := model.LogEntry{Start: 1796254200, KWh: 1, Priced: true, Rate: 0.3, Cost: 0.3}
	e2 := model.LogEntry{Start: 1796256000, KWh: 2, OffPeak: true, Standard: true}
	dir := t.TempDir()
	p := filepath.Join(dir, config.BlockLogFileName)
	if err := AppendBlockLog(p, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(p); err == nil {
		t.Error("no entries created the file")
	}
	if err := AppendBlockLog(p, []model.LogEntry{e1}); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(p)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("stat %v %v", fi, err)
	}
	b, _ := os.ReadFile(p)
	if want := logHeader + "\n" + FormatLogEntry(e1) + "\n"; string(b) != want {
		t.Errorf("file %q, want %q", b, want)
	}
	// A torn last line is ended first.
	before := FormatLogEntry(model.LogEntry{Start: 1796252400, KWh: 1})
	torn := writeLog(t, logHeader+"\n", before+"\n", logExamples[1][:30])
	if err := AppendBlockLog(torn, []model.LogEntry{e1, e2}); err != nil {
		t.Fatal(err)
	}
	info, _ := ScanBlockLog(torn)
	if info.Entries != 3 || info.Skipped != 1 || info.LastStart != e2.Start {
		t.Errorf("after the torn line: %+v", info)
	}
	// At the size limit.
	full := filepath.Join(dir, "full")
	if err := os.WriteFile(full, make([]byte, config.BlockLogMaxBytes), 0o600); err != nil {
		t.Fatal(err)
	}
	err = AppendBlockLog(full, []model.LogEntry{e1})
	if err == nil || !strings.Contains(err.Error(), "half-hour log is full") {
		t.Errorf("full log: %v", err)
	}
	if fi, _ := os.Stat(full); fi.Size() != config.BlockLogMaxBytes {
		t.Errorf("the full log changed: %d bytes", fi.Size())
	}
}

func unix(s string) int64 {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t.Unix()
}

func TestF2_10_Retention(t *testing.T) {
	old := "2026-12-14T23:30:00Z 1.000000 peak - - - -\n"
	keep1 := "2026-12-15T00:00:00Z 1.000000 peak - - - - extra\n"
	keep2 := "2026-12-15T00:30:00Z 2.000000 off-peak 0.0700 0.1400 s -\n"
	p := writeLog(t, logHeader+"\n", old, keep1, keep2)
	res, err := SweepBlockLog(p, unix("2026-12-15T00:00:00Z"), math.MaxInt64)
	if err != nil || res.Expired != 1 || res.Entries != 2 || res.LastStart != unix("2026-12-15T00:30:00Z") ||
		res.Future != 0 || res.Unreadable != 0 {
		t.Fatalf("sweep: %+v %v", res, err)
	}
	b, _ := os.ReadFile(p)
	if string(b) != logHeader+"\n"+keep1+keep2 {
		t.Errorf("kept lines changed: %q", b)
	}
	// A second sweep writes nothing.
	old2 := time.Unix(1_700_000_000, 0)
	if err := os.Chtimes(p, old2, old2); err != nil {
		t.Fatal(err)
	}
	res2, err := SweepBlockLog(p, unix("2026-12-15T00:00:00Z"), math.MaxInt64)
	fi, _ := os.Stat(p)
	if err != nil || res2.Entries != 2 || !fi.ModTime().Equal(old2) {
		t.Errorf("second sweep: %+v %v mtime %v", res2, err, fi.ModTime())
	}
	if m, _ := filepath.Glob(p + ".tmp.*"); len(m) != 0 {
		t.Errorf("temp files left: %v", m)
	}
}

func TestF2_10_SweepFutureAndRepeats(t *testing.T) {
	a := "2026-12-02T10:00:00Z 1.000000 peak - - - -\n"
	b := "2026-12-02T10:30:00Z 1.000000 peak - - - -\n"
	fut := "2026-12-09T10:00:00Z 1.000000 peak - - - -\n"
	p := writeLog(t, logHeader+"\n", a, b, b, "garbage line\n", fut)
	res, err := SweepBlockLog(p, 0, unix("2026-12-03T00:00:00Z"))
	if err != nil || res.Future != 1 || res.Unreadable != 2 || res.Expired != 0 || res.Entries != 2 || res.LastStart != unix("2026-12-02T10:30:00Z") {
		t.Fatalf("sweep: %+v %v", res, err)
	}
	got, _ := os.ReadFile(p)
	if string(got) != logHeader+"\n"+a+b {
		t.Errorf("file %q", got)
	}
	if res, err := SweepBlockLog(filepath.Join(t.TempDir(), "none"), 1, 2); err != nil || res != (SweepResult{}) {
		t.Errorf("missing file: %+v %v", res, err)
	}
}

// A log that the last append pushed past the size limit is full; the sweep must still read all of
// it, remove what has expired and keep the newest entries, so that appends work again.
func TestF2_10_SweepShrinksFullLog(t *testing.T) {
	var sb strings.Builder
	sb.WriteString(logHeader + "\n")
	n, start := 0, int64(0)
	for sb.Len() < config.BlockLogMaxBytes-60 {
		n, start = n+1, start+1800
		sb.WriteString(FormatLogEntry(model.LogEntry{Start: start, KWh: 0.5}) + "\n")
	}
	path := writeLog(t, sb.String())
	e1 := model.LogEntry{Start: start + 1800, KWh: 1, OffPeak: true, Standard: true}
	e2 := model.LogEntry{Start: start + 3600, KWh: 2}
	if err := AppendBlockLog(path, []model.LogEntry{e1, e2}); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(path); fi.Size() <= config.BlockLogMaxBytes {
		t.Fatalf("the log is not over the limit: %d bytes", fi.Size())
	}
	e3 := model.LogEntry{Start: start + 5400, KWh: 3}
	if err := AppendBlockLog(path, []model.LogEntry{e3}); err == nil || !strings.Contains(err.Error(), "half-hour log is full") {
		t.Fatalf("append to the full log: %v", err)
	}
	res, err := SweepBlockLog(path, e1.Start, math.MaxInt64)
	if err != nil {
		t.Fatal(err)
	}
	if res.Expired != n || res.Entries != 2 || res.LastStart != e2.Start || res.Unreadable != 0 {
		t.Errorf("sweep of the full log: %+v, want %d expired and 2 kept", res, n)
	}
	if err := AppendBlockLog(path, []model.LogEntry{e3}); err != nil {
		t.Errorf("append after the sweep: %v", err)
	}
	if info, _ := ScanBlockLog(path); info.Entries != 3 || info.LastStart != e3.Start || info.Skipped != 0 {
		t.Errorf("after the sweep and append: %+v", info)
	}
	// A file that AppendBlockLog cannot have written is left alone.
	huge := filepath.Join(t.TempDir(), "huge")
	if err := os.WriteFile(huge, make([]byte, 2*config.BlockLogMaxBytes+1), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := SweepBlockLog(huge, 1, 2); err == nil || !strings.Contains(err.Error(), "not rewritten") {
		t.Errorf("sweep of a huge file: %v", err)
	}
	if fi, _ := os.Stat(huge); fi.Size() != 2*config.BlockLogMaxBytes+1 {
		t.Errorf("the huge file changed: %d bytes", fi.Size())
	}
}

func FuzzBlockLogLine(f *testing.F) {
	for _, l := range logExamples {
		f.Add(l)
	}
	f.Fuzz(func(t *testing.T, line string) {
		e, err := ParseLogEntry(line)
		if err != nil {
			return
		}
		s := FormatLogEntry(e)
		if len(s) > 73 {
			t.Fatalf("%d bytes: %q", len(s), s)
		}
		if e2, err := ParseLogEntry(s); err != nil || e2 != e {
			t.Fatalf("%q -> %+v -> %q -> %+v %v", line, e, s, e2, err)
		}
	})
}

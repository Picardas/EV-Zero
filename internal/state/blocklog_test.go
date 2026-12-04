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
		Standard: true, Dispatch: true, OverCap: true, Untimed: true, Confirmed: 1796256005}
	if n := len(FormatLogEntry(long)); n != 92 {
		t.Errorf("longest line is %d bytes", n)
	}
	if e, err := ParseLogEntry(FormatLogEntry(long)); err != nil || e != long {
		t.Errorf("longest line: %+v %v", e, err)
	}
	// Confirmed round trip with unpriced entry.
	conf := model.LogEntry{Start: 1796254200, KWh: 2.5, OffPeak: true, Standard: true, Confirmed: 1796256100}
	if e, err := ParseLogEntry(FormatLogEntry(conf)); err != nil || e != conf {
		t.Errorf("confirmed entry: %+v %v", e, err)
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
		"2026-12-02T23:30:00Z 1.000000 peak - - - badtime",
		"2026-12-02T23:30:00Z 1.000000 peak - - - 2026-12-02T23:31:00+00:00",
		"2026-12-02T23:30:00Z 1.000000 peak - - - 1970-01-01T00:00:00Z",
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
	res, err := SweepBlockLog(p, unix("2026-12-15T00:00:00Z"), 0, math.MaxInt64)
	if err != nil || res.Expired != 1 || res.ExpiredConfirmed != 0 || res.Entries != 2 || res.Unconfirmed != 2 ||
		res.LastStart != unix("2026-12-15T00:30:00Z") || res.Future != 0 || res.Unreadable != 0 {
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
	res2, err := SweepBlockLog(p, unix("2026-12-15T00:00:00Z"), 0, math.MaxInt64)
	fi, _ := os.Stat(p)
	if err != nil || res2.Entries != 2 || !fi.ModTime().Equal(old2) {
		t.Errorf("second sweep: %+v %v mtime %v", res2, err, fi.ModTime())
	}
	if m, _ := filepath.Glob(p + ".tmp.*"); len(m) != 0 {
		t.Errorf("temp files left: %v", m)
	}
}

func TestF2_10_ConfirmedRetention(t *testing.T) {
	// Mid-month dates avoid AddDate month-end normalization ambiguities.
	now := time.Date(2027, 6, 15, 12, 0, 0, 0, time.UTC)
	cutUnconf := now.AddDate(0, -config.BlockLogRetentionMonths, 0).Unix()        // 2026-12-15T12:00:00Z
	cutConf := now.AddDate(0, -config.BlockLogConfirmedRetentionMonths, 0).Unix() // 2027-03-15T12:00:00Z

	unconfOld := model.LogEntry{Start: unix("2026-12-15T11:30:00Z"), KWh: 1}                                         // < 6m -> dropped
	confOld := model.LogEntry{Start: unix("2026-12-15T12:00:00Z"), KWh: 1, Confirmed: unix("2027-03-15T11:59:59Z")}  // == 6m, confirmed < 3m before any kept unconfirmed -> dropped
	unconfKeep := model.LogEntry{Start: unix("2027-02-01T10:00:00Z"), KWh: 1}                                        // kept
	confKeep := model.LogEntry{Start: unix("2027-02-01T10:30:00Z"), KWh: 1, Confirmed: unix("2027-03-15T12:00:00Z")} // confirmed == 3m -> kept
	// Late-confirmed: confirmed recently, but block start is > 6m old -> still dropped by 6m cap.
	lateConfOld := model.LogEntry{Start: unix("2026-12-15T11:00:00Z"), KWh: 1, Confirmed: unix("2027-06-01T00:00:00Z")}

	p := writeLog(t, logHeader+"\n",
		FormatLogEntry(lateConfOld)+"\n",
		FormatLogEntry(unconfOld)+"\n",
		FormatLogEntry(confOld)+"\n",
		FormatLogEntry(unconfKeep)+"\n",
		FormatLogEntry(confKeep)+"\n",
	)
	res, err := SweepBlockLog(p, cutUnconf, cutConf, math.MaxInt64)
	if err != nil {
		t.Fatal(err)
	}
	if res.Expired != 2 || res.ExpiredConfirmed != 1 || res.Entries != 2 || res.Unconfirmed != 1 || res.LastStart != confKeep.Start {
		t.Fatalf("sweep: %+v", res)
	}
	entries, info, err := ReadBlockLog(p)
	if err != nil || len(entries) != 2 || info.Unconfirmed != 1 {
		t.Fatalf("after sweep: %+v %+v %v", entries, info, err)
	}
	if entries[0] != unconfKeep || entries[1] != confKeep {
		t.Errorf("kept %+v", entries)
	}

	// Out-of-order confirmation: an already-confirmed entry after an earlier kept unconfirmed
	// entry is retained past the 3m cutoff until the earlier entry is confirmed or hits 6m.
	outOfOrderConf := model.LogEntry{Start: unix("2027-02-01T10:30:00Z"), KWh: 2, Confirmed: unix("2027-03-01T00:00:00Z")}
	p2 := writeLog(t, logHeader+"\n",
		FormatLogEntry(unconfKeep)+"\n",
		FormatLogEntry(outOfOrderConf)+"\n",
	)
	res2, err := SweepBlockLog(p2, cutUnconf, cutConf, math.MaxInt64)
	if err != nil {
		t.Fatal(err)
	}
	if res2.ExpiredConfirmed != 0 || res2.Entries != 2 || res2.Unconfirmed != 1 {
		t.Fatalf("out-of-order sweep: %+v", res2)
	}
}

func TestF3_2_ConfirmBlockLog(t *testing.T) {
	s1 := unix("2026-12-02T23:30:00Z")
	s2 := unix("2026-12-03T00:00:00Z")
	s3 := unix("2026-12-03T00:30:00Z")
	already := unix("2026-12-03T01:00:00Z")
	origConf := unix("2026-12-03T02:00:00Z")
	longGarbage := strings.Repeat("x", 200) + "\n"
	dupLine := FormatLogEntry(model.LogEntry{Start: s1, KWh: 9}) + "\n"

	p := writeLog(t,
		logHeader+"\n",
		FormatLogEntry(model.LogEntry{Start: s1, KWh: 1.5, OffPeak: true, Standard: true})+"\n",
		dupLine,
		longGarbage,
		FormatLogEntry(model.LogEntry{Start: s2, KWh: 2.0, OffPeak: true, Standard: true})+"\n",
		"unparsable line\n",
		FormatLogEntry(model.LogEntry{Start: s3, KWh: 3.0})+"\n",
		FormatLogEntry(model.LogEntry{Start: already, KWh: 0.5, Confirmed: origConf})+" extra\n",
	)

	// Confirm s1 (with ts < s1 -> clamped to s1), s3, already (idempotent), and unknown s3+1800.
	res, err := ConfirmBlockLog(p, map[int64]int64{
		s1:        s1 - 100,
		s3:        unix("2026-12-03T05:00:00Z"),
		already:   unix("2026-12-04T00:00:00Z"),
		s3 + 3600: unix("2026-12-03T05:00:00Z"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Updated != 2 || res.Kept != 4 {
		t.Fatalf("confirm result = %+v, want Updated=2 Kept=4", res)
	}
	fi, err := os.Stat(p)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("perm %v %v", fi, err)
	}
	raw, _ := os.ReadFile(p)
	// Long line, duplicate line and unparsable line must be preserved verbatim.
	if !strings.Contains(string(raw), longGarbage) || !strings.Contains(string(raw), dupLine) || !strings.Contains(string(raw), "unparsable line\n") {
		t.Errorf("non-entry lines altered:\n%s", raw)
	}
	entries, info, err := ReadBlockLog(p)
	if err != nil || len(entries) != 4 || info.Unconfirmed != 1 || info.Skipped != 3 {
		t.Fatalf("read back: len=%d %+v %v", len(entries), info, err)
	}
	if entries[0].Confirmed != s1 || entries[1].Confirmed != 0 ||
		entries[2].Confirmed != unix("2026-12-03T05:00:00Z") || entries[3].Confirmed != origConf {
		t.Errorf("confirmed timestamps = %d, %d, %d, %d",
			entries[0].Confirmed, entries[1].Confirmed, entries[2].Confirmed, entries[3].Confirmed)
	}

	// Re-confirming already confirmed entry is a no-op and does not touch disk.
	oldMtime := time.Unix(1_700_000_000, 0)
	if err := os.Chtimes(p, oldMtime, oldMtime); err != nil {
		t.Fatal(err)
	}
	res2, err := ConfirmBlockLog(p, map[int64]int64{s1: unix("2026-12-10T00:00:00Z")})
	fi2, _ := os.Stat(p)
	if err != nil || res2.Updated != 0 || !fi2.ModTime().Equal(oldMtime) {
		t.Errorf("no-op confirm rewrote file: %+v %v mtime %v", res2, err, fi2.ModTime())
	}
	if m, _ := filepath.Glob(p + ".tmp.*"); len(m) != 0 {
		t.Errorf("temp files left: %v", m)
	}
	// Missing file returns zero with no error; invalid inputs fail.
	if r, err := ConfirmBlockLog(filepath.Join(t.TempDir(), "none"), map[int64]int64{s1: s1}); err != nil || r != (ConfirmResult{}) {
		t.Errorf("missing file: %+v %v", r, err)
	}
	if _, err := ConfirmBlockLog(p, map[int64]int64{100: s1}); err == nil {
		t.Error("non-half-hour start accepted")
	}
	if _, err := ConfirmBlockLog(p, map[int64]int64{s1: 0}); err == nil {
		t.Error("zero confirm time accepted")
	}

	// Torn valid 7-field entry at EOF (no trailing newline) is preserved verbatim and never confirmed.
	tornLine := FormatLogEntry(model.LogEntry{Start: s3 + 3600, KWh: 0.25})
	pTorn := writeLog(t, logHeader+"\n", FormatLogEntry(model.LogEntry{Start: s1, KWh: 1.0})+"\n", tornLine)
	resTorn, err := ConfirmBlockLog(pTorn, map[int64]int64{s1: s1 + 60, s3 + 3600: s3 + 3660})
	if err != nil || resTorn.Updated != 1 || resTorn.Kept != 1 {
		t.Fatalf("torn confirm = %+v %v", resTorn, err)
	}
	rawTorn, _ := os.ReadFile(pTorn)
	if !strings.HasSuffix(string(rawTorn), "\n"+tornLine) {
		t.Errorf("torn EOF line altered: %q", rawTorn)
	}
}

func TestF2_10_SweepFutureAndRepeats(t *testing.T) {
	a := "2026-12-02T10:00:00Z 1.000000 peak - - - -\n"
	b := "2026-12-02T10:30:00Z 1.000000 peak - - - -\n"
	fut := "2026-12-09T10:00:00Z 1.000000 peak - - - -\n"
	p := writeLog(t, logHeader+"\n", a, b, b, "garbage line\n", fut)
	res, err := SweepBlockLog(p, 0, 0, unix("2026-12-03T00:00:00Z"))
	if err != nil || res.Future != 1 || res.Unreadable != 2 || res.Expired != 0 || res.Entries != 2 || res.LastStart != unix("2026-12-02T10:30:00Z") {
		t.Fatalf("sweep: %+v %v", res, err)
	}
	got, _ := os.ReadFile(p)
	if string(got) != logHeader+"\n"+a+b {
		t.Errorf("file %q", got)
	}
	if res, err := SweepBlockLog(filepath.Join(t.TempDir(), "none"), 1, 0, 2); err != nil || res != (SweepResult{}) {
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
	// ConfirmBlockLog also handles logs between 4 MiB and 8 MiB (sweepMaxBytes).
	if res, err := ConfirmBlockLog(path, map[int64]int64{e1.Start: e1.Start + 60}); err != nil || res.Updated != 1 || res.Kept != n+2 {
		t.Fatalf("confirm on >4 MiB log: %+v %v", res, err)
	}
	e3 := model.LogEntry{Start: start + 5400, KWh: 3}
	if err := AppendBlockLog(path, []model.LogEntry{e3}); err == nil || !strings.Contains(err.Error(), "half-hour log is full") {
		t.Fatalf("append to the full log: %v", err)
	}
	res, err := SweepBlockLog(path, e1.Start, 0, math.MaxInt64)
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
	// ReadBlockLog also reads logs between 4 MiB and 8 MiB without truncating.
	entries, info, err := ReadBlockLog(path)
	if err != nil || len(entries) != 3 || info.Unconfirmed != 2 || info.Truncated || entries[0].Confirmed != e1.Start+60 {
		t.Errorf("ReadBlockLog: len=%d %+v entries[0]=%+v err=%v", len(entries), info, entries[0], err)
	}
	// A file that AppendBlockLog cannot have written is left alone.
	huge := filepath.Join(t.TempDir(), "huge")
	if err := os.WriteFile(huge, make([]byte, 2*config.BlockLogMaxBytes+1), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := SweepBlockLog(huge, 1, 0, 2); err == nil || !strings.Contains(err.Error(), "not rewritten") {
		t.Errorf("sweep of a huge file: %v", err)
	}
	if _, err := ConfirmBlockLog(huge, map[int64]int64{1800: 3600}); err == nil || !strings.Contains(err.Error(), "not rewritten") {
		t.Errorf("confirm of a huge file: %v", err)
	}
	if fi, _ := os.Stat(huge); fi.Size() != 2*config.BlockLogMaxBytes+1 {
		t.Errorf("the huge file changed: %d bytes", fi.Size())
	}
}

func FuzzBlockLogLine(f *testing.F) {
	for _, l := range logExamples {
		f.Add(l)
	}
	f.Add("2026-12-02T23:30:00Z 3.712345 off-peak 0.0700 0.2599 sdcu 2026-12-03T00:05:12Z")
	f.Fuzz(func(t *testing.T, line string) {
		e, err := ParseLogEntry(line)
		if err != nil {
			return
		}
		s := FormatLogEntry(e)
		if len(s) > 92 {
			t.Fatalf("%d bytes: %q", len(s), s)
		}
		if e2, err := ParseLogEntry(s); err != nil || e2 != e {
			t.Fatalf("%q -> %+v -> %q -> %+v %v", line, e, s, e2, err)
		}
	})
}

// SPDX-License-Identifier: MIT

package state

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/Picardas/ev-zero/internal/config"
	"github.com/Picardas/ev-zero/internal/model"
)

// The half-hour log (SPEC §8.10.4): one text line per closed block, in a file beside the state file.

const (
	blockLogHeader = "# ev-zero half-hour log v1: start kwh band rate cost flags confirmed"
	logTimeLayout  = "2006-01-02T15:04:05Z"
	blockSecs      = 1800
	logFlagOrder   = "sdcu"
	maxLogKWh      = 1e6
	maxLogCost     = 1e7
	// sweepMaxBytes is the most SweepBlockLog reads: a log is at most one append over
	// config.BlockLogMaxBytes, so this covers every file AppendBlockLog can have written.
	sweepMaxBytes = 2 * config.BlockLogMaxBytes
)

// FormatLogEntry renders e as one line of the half-hour log, without the newline (SPEC §8.10.4).
func FormatLogEntry(e model.LogEntry) string {
	band := "peak"
	if e.OffPeak {
		band = "off-peak"
	}
	rate, cost := "-", "-"
	if e.Priced {
		rate, cost = fmt.Sprintf("%.4f", e.Rate), fmt.Sprintf("%.4f", e.Cost)
	}
	flags := ""
	for _, f := range []struct {
		on bool
		c  byte
	}{{e.Standard, 's'}, {e.Dispatch, 'd'}, {e.OverCap, 'c'}, {e.Untimed, 'u'}} {
		if f.on {
			flags += string(f.c)
		}
	}
	if flags == "" {
		flags = "-"
	}
	confirmed := "-"
	if e.Confirmed > 0 {
		confirmed = model.FormatTime(e.Confirmed)
	}
	return fmt.Sprintf("%s %.6f %s %s %s %s %s", model.FormatTime(e.Start), e.KWh, band, rate, cost, flags, confirmed)
}

// ParseLogEntry parses one line. Fields after the seventh are ignored.
func ParseLogEntry(line string) (model.LogEntry, error) {
	var e model.LogEntry
	f := strings.Fields(line)
	if len(f) < 7 {
		return e, fmt.Errorf("%d fields, want at least 7", len(f))
	}
	ts, err := time.Parse(logTimeLayout, f[0])
	if err != nil {
		return e, fmt.Errorf("start %q: %w", f[0], err)
	}
	if u := ts.Unix(); u < 1 || u%blockSecs != 0 {
		return e, fmt.Errorf("start %q is not a half-hour", f[0])
	}
	e.Start = ts.Unix()
	kwh, err := strconv.ParseFloat(f[1], 64)
	if err != nil || math.IsNaN(kwh) || math.IsInf(kwh, 0) || kwh < 0 || kwh > maxLogKWh {
		return e, fmt.Errorf("kwh %q", f[1])
	}
	e.KWh = roundTo(kwh, 1e6)
	switch f[2] {
	case "off-peak":
		e.OffPeak = true
	case "peak":
	default:
		return e, fmt.Errorf("band %q", f[2])
	}
	switch {
	case f[3] == "-" && f[4] == "-":
	case f[3] == "-" || f[4] == "-":
		return e, errors.New("rate and cost must both be set or both be -")
	default:
		rate, err := strconv.ParseFloat(f[3], 64)
		if err != nil || math.IsNaN(rate) || math.IsInf(rate, 0) || rate < 0 || rate > config.RateMax {
			return e, fmt.Errorf("rate %q", f[3])
		}
		cost, err := strconv.ParseFloat(f[4], 64)
		if err != nil || math.IsNaN(cost) || math.IsInf(cost, 0) || cost < 0 || cost > maxLogCost {
			return e, fmt.Errorf("cost %q", f[4])
		}
		e.Priced, e.Rate, e.Cost = true, roundTo(rate, 1e4), roundTo(cost, 1e4)
	}
	if f[5] != "-" {
		prev := -1
		for i := 0; i < len(f[5]); i++ {
			j := strings.IndexByte(logFlagOrder, f[5][i])
			if j <= prev {
				return e, fmt.Errorf("flags %q", f[5])
			}
			prev = j
			switch f[5][i] {
			case 's':
				e.Standard = true
			case 'd':
				e.Dispatch = true
			case 'c':
				e.OverCap = true
			case 'u':
				e.Untimed = true
			}
		}
	}
	if f[6] != "-" {
		ct, err := time.Parse(logTimeLayout, f[6])
		if err != nil {
			return e, fmt.Errorf("confirmed %q: %w", f[6], err)
		}
		cu := ct.Unix()
		if cu < 1 || cu > model.MaxTime {
			return e, fmt.Errorf("confirmed %q out of range", f[6])
		}
		e.Confirmed = cu
	}
	return e, nil
}

// BlockLogInfo is what ScanBlockLog and ReadBlockLog found.
type BlockLogInfo struct {
	Entries     int   // valid entries
	Unconfirmed int   // valid entries with Confirmed == 0
	LastStart   int64 // start of the last valid entry; 0 if none
	Skipped     int   // unreadable or out-of-order lines
	Truncated   bool  // larger than sweepMaxBytes; the rest was not read
}

// logLine is one line read from the log. b includes the newline, if there is one.
type logLine struct {
	b          []byte
	long, torn bool
}

// eachLine streams f in lines of at most config.BlockLogMaxLine bytes and calls fn for each. A line
// that is too long is reported once, without its bytes. A last line with no newline is torn. Reading
// stops at limit bytes; a torn line that is only the cut of that limit is not reported.
func eachLine(f *os.File, limit int64, fn func(logLine) error) error {
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	cut := fi.Size() > limit
	r := bufio.NewReaderSize(io.LimitReader(f, limit), config.BlockLogMaxLine+2)
	for {
		b, err := r.ReadSlice('\n')
		switch {
		case err == nil:
			l := logLine{b: b}
			if len(b)-1 > config.BlockLogMaxLine {
				l = logLine{long: true}
			}
			if err := fn(l); err != nil {
				return err
			}
		case errors.Is(err, bufio.ErrBufferFull):
			for errors.Is(err, bufio.ErrBufferFull) {
				_, err = r.ReadSlice('\n')
			}
			if err := fn(logLine{long: true}); err != nil {
				return err
			}
			if err != nil {
				if errors.Is(err, io.EOF) {
					return nil
				}
				return err
			}
		case errors.Is(err, io.EOF):
			if len(b) > 0 && !cut {
				return fn(logLine{b: b, torn: true})
			}
			return nil
		default:
			return err
		}
	}
}

// isComment reports a blank line or one starting with #, which are neither entries nor skipped.
func isComment(b []byte) bool {
	t := bytes.TrimSpace(b)
	return len(t) == 0 || t[0] == '#'
}

// ScanBlockLog reads the log as a stream without retaining entries. A missing file gives a zero
// result and no error. It reads up to sweepMaxBytes so logs expanded past BlockLogMaxBytes by a
// final append or confirmation timestamps are still read in full.
func ScanBlockLog(path string) (BlockLogInfo, error) {
	_, info, err := scanBlockLog(path, false)
	return info, err
}

// ReadBlockLog reads all valid entries from the log as a stream. A missing file gives nil entries,
// a zero info and no error.
func ReadBlockLog(path string) ([]model.LogEntry, BlockLogInfo, error) {
	return scanBlockLog(path, true)
}

func scanBlockLog(path string, keep bool) ([]model.LogEntry, BlockLogInfo, error) {
	var info BlockLogInfo
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, info, nil
	}
	if err != nil {
		return nil, info, err
	}
	defer f.Close()
	if fi, err := f.Stat(); err == nil {
		info.Truncated = fi.Size() > sweepMaxBytes
	}
	var entries []model.LogEntry
	err = eachLine(f, sweepMaxBytes, func(l logLine) error {
		switch {
		case l.long || l.torn:
			info.Skipped++
		case isComment(l.b):
		default:
			e, err := ParseLogEntry(string(l.b))
			if err != nil || e.Start <= info.LastStart {
				info.Skipped++
				return nil
			}
			info.Entries++
			if e.Confirmed == 0 {
				info.Unconfirmed++
			}
			info.LastStart = e.Start
			if keep {
				entries = append(entries, e)
			}
		}
		return nil
	})
	return entries, info, err
}

// AppendBlockLog appends the entries in one write and fsyncs. It creates the file (0600, with the
// header line) if needed, and first ends a torn last line with a newline.
func AppendBlockLog(path string, entries []model.LogEntry) error {
	if len(entries) == 0 {
		return nil
	}
	_, statErr := os.Stat(path)
	created := errors.Is(statErr, os.ErrNotExist)
	f, err := os.OpenFile(path, os.O_RDWR|os.O_APPEND|os.O_CREATE, fileMode)
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	var buf []byte
	switch size := fi.Size(); {
	case size == 0:
		buf = append(buf, blockLogHeader+"\n"...)
		if err := f.Chmod(fileMode); err != nil {
			return err
		}
	case size >= config.BlockLogMaxBytes:
		return fmt.Errorf("half-hour log is full (%d bytes)", size)
	default:
		var last [1]byte
		if _, err := f.ReadAt(last[:], size-1); err != nil {
			return err
		}
		if last[0] != '\n' {
			buf = append(buf, '\n')
		}
	}
	for _, e := range entries {
		buf = append(buf, FormatLogEntry(e)...)
		buf = append(buf, '\n')
	}
	if _, err := f.Write(buf); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if created {
		return syncDir(path)
	}
	return nil
}

// ConfirmResult is what ConfirmBlockLog changed and kept.
type ConfirmResult struct {
	Updated int // entries newly changed from unconfirmed (-) to confirmed
	Kept    int // total valid entries in the file
}

// ConfirmBlockLog marks unconfirmed entries whose Start appears in confirmed with the given UTC
// confirmation timestamp (clamped to max(ts, e.Start)) by an atomic rewrite. Already-confirmed
// entries keep their original timestamp (idempotent). Comments, unreadable, out-of-order, torn and
// oversized lines are copied unchanged. If nothing changes, no rewrite takes place.
func ConfirmBlockLog(path string, confirmed map[int64]int64) (ConfirmResult, error) {
	var res ConfirmResult
	if len(confirmed) == 0 {
		return res, nil
	}
	for st, ts := range confirmed {
		if st < 1 || st%blockSecs != 0 || st > model.MaxTime {
			return res, fmt.Errorf("invalid block start %d", st)
		}
		if ts < 1 || ts > model.MaxTime {
			return res, fmt.Errorf("invalid confirm time %d", ts)
		}
	}
	f, err := openCheckedLog(path)
	if errors.Is(err, os.ErrNotExist) || f == nil {
		return res, err
	}
	defer f.Close()

	tmp, out, w, err := openRewriteTemp(path)
	if err != nil {
		return res, err
	}
	fail := func(err error) (ConfirmResult, error) {
		out.Close()
		os.Remove(tmp)
		return ConfirmResult{}, err
	}

	r := bufio.NewReaderSize(io.LimitReader(f, sweepMaxBytes), config.BlockLogMaxLine+2)
	var lastStart int64
	for {
		b, rerr := r.ReadSlice('\n')
		if errors.Is(rerr, bufio.ErrBufferFull) {
			// Copy oversized line chunk-by-chunk in bounded RAM without discarding bytes.
			if _, werr := w.Write(b); werr != nil {
				return fail(werr)
			}
			for errors.Is(rerr, bufio.ErrBufferFull) {
				b, rerr = r.ReadSlice('\n')
				if len(b) > 0 {
					if _, werr := w.Write(b); werr != nil {
						return fail(werr)
					}
				}
			}
			if rerr != nil && !errors.Is(rerr, io.EOF) {
				return fail(rerr)
			}
			if errors.Is(rerr, io.EOF) {
				break
			}
			continue
		}
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			return fail(rerr)
		}
		eof := errors.Is(rerr, io.EOF)
		if len(b) == 0 && eof {
			break
		}
		hasNL := b[len(b)-1] == '\n'
		lineLen := len(b)
		if hasNL {
			lineLen--
		}
		if (eof && !hasNL) || lineLen > config.BlockLogMaxLine || isComment(b) {
			if _, werr := w.Write(b); werr != nil {
				return fail(werr)
			}
			if eof {
				break
			}
			continue
		}
		e, perr := ParseLogEntry(string(b))
		if perr != nil || e.Start <= lastStart {
			if _, werr := w.Write(b); werr != nil {
				return fail(werr)
			}
			if eof {
				break
			}
			continue
		}
		lastStart = e.Start
		res.Kept++
		if ts, ok := confirmed[e.Start]; ok && e.Confirmed == 0 {
			e.Confirmed = max(ts, e.Start)
			res.Updated++
			if _, werr := io.WriteString(w, FormatLogEntry(e)+"\n"); werr != nil {
				return fail(werr)
			}
		} else if _, werr := w.Write(b); werr != nil {
			return fail(werr)
		}
		if eof {
			break
		}
	}
	if err := finishRewrite(out, w, tmp, path, res.Updated > 0); err != nil {
		return ConfirmResult{}, err
	}
	return res, nil
}

// SweepResult is what SweepBlockLog removed and kept.
type SweepResult struct {
	Expired          int   // entries with a start before cutoffUnconfirmed (6 months)
	ExpiredConfirmed int   // confirmed entries with Confirmed before cutoffConfirmed (3 months)
	Future           int   // entries with a start after the future limit
	Unreadable       int   // lines that do not parse, are too long, or repeat or precede an earlier start
	Entries          int   // entries kept
	Unconfirmed      int   // unconfirmed entries kept
	LastStart        int64 // start of the last entry kept; 0 if none
}

// SweepBlockLog removes entries whose start is before cutoffUnconfirmed, confirmed entries whose
// confirmation time is before cutoffConfirmed (until the first kept unconfirmed entry, so later
// out-of-order confirmed entries stay to preserve startup cumulative totals), entries after future,
// and unreadable lines, by an atomic rewrite. Kept lines are copied unchanged. If there is nothing
// to remove it writes nothing. It reads the whole file up to sweepMaxBytes (2 * BlockLogMaxBytes),
// so a full log shrinks again and no entry is lost. A file larger than sweepMaxBytes was not
// written by the daemon and is left alone.
func SweepBlockLog(path string, cutoffUnconfirmed, cutoffConfirmed, future int64) (SweepResult, error) {
	var res SweepResult
	f, err := openCheckedLog(path)
	if errors.Is(err, os.ErrNotExist) || f == nil {
		return res, err
	}
	defer f.Close()

	tmp, out, w, err := openRewriteTemp(path)
	if err != nil {
		return res, err
	}
	fail := func(err error) (SweepResult, error) {
		out.Close()
		os.Remove(tmp)
		return SweepResult{}, err
	}
	seenUnconfirmed := false
	err = eachLine(f, sweepMaxBytes, func(l logLine) error {
		if l.long || l.torn {
			res.Unreadable++
			return nil
		}
		if isComment(l.b) {
			_, err := w.Write(l.b)
			return err
		}
		e, err := ParseLogEntry(string(l.b))
		switch {
		case err != nil || e.Start <= res.LastStart:
			res.Unreadable++
		case e.Start < cutoffUnconfirmed:
			res.Expired++
		case !seenUnconfirmed && e.Confirmed > 0 && e.Confirmed < cutoffConfirmed:
			res.ExpiredConfirmed++
		case e.Start > future:
			res.Future++
		default:
			res.Entries++
			if e.Confirmed == 0 {
				res.Unconfirmed++
				seenUnconfirmed = true
			}
			res.LastStart = e.Start
			_, err := w.Write(l.b)
			return err
		}
		return nil
	})
	if err != nil {
		return fail(err)
	}
	changed := res.Expired+res.ExpiredConfirmed+res.Future+res.Unreadable > 0
	if err := finishRewrite(out, w, tmp, path, changed); err != nil {
		return SweepResult{}, err
	}
	return res, nil
}

func openCheckedLog(path string) (*os.File, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if fi.Size() > sweepMaxBytes {
		f.Close()
		return nil, fmt.Errorf("half-hour log is larger than %d bytes; not rewritten", int64(sweepMaxBytes))
	}
	return f, nil
}

func openRewriteTemp(path string) (string, *os.File, *bufio.Writer, error) {
	tmp := fmt.Sprintf("%s.tmp.%d", path, os.Getpid())
	out, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, fileMode)
	if err != nil {
		return "", nil, nil, err
	}
	if err := out.Chmod(fileMode); err != nil {
		out.Close()
		os.Remove(tmp)
		return "", nil, nil, err
	}
	return tmp, out, bufio.NewWriter(out), nil
}

func finishRewrite(out *os.File, w *bufio.Writer, tmp, path string, changed bool) error {
	if err := w.Flush(); err != nil {
		out.Close()
		os.Remove(tmp)
		return err
	}
	if !changed {
		out.Close()
		os.Remove(tmp)
		return nil
	}
	if err := out.Sync(); err != nil {
		out.Close()
		os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return syncDir(path)
}

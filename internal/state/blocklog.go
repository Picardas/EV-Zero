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
	return fmt.Sprintf("%s %.6f %s %s %s %s -", model.FormatTime(e.Start), e.KWh, band, rate, cost, flags)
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
	return e, nil // f[6], the confirmed field, is reserved and not checked
}

// BlockLogInfo is what ScanBlockLog found.
type BlockLogInfo struct {
	Entries   int   // valid entries
	LastStart int64 // start of the last valid entry; 0 if none
	Skipped   int   // unreadable or out-of-order lines
	Truncated bool  // larger than config.BlockLogMaxBytes; the rest was not read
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

// ScanBlockLog reads the log as a stream. A missing file gives a zero result and no error.
func ScanBlockLog(path string) (BlockLogInfo, error) {
	var info BlockLogInfo
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return info, nil
	}
	if err != nil {
		return info, err
	}
	defer f.Close()
	if fi, err := f.Stat(); err == nil {
		info.Truncated = fi.Size() > config.BlockLogMaxBytes
	}
	err = eachLine(f, config.BlockLogMaxBytes, func(l logLine) error {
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
			info.LastStart = e.Start
		}
		return nil
	})
	return info, err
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

// SweepResult is what SweepBlockLog removed and kept.
type SweepResult struct {
	Expired    int   // entries with a start before the cut-off
	Future     int   // entries with a start after the future limit
	Unreadable int   // lines that do not parse, are too long, or repeat or precede an earlier start
	Entries    int   // entries kept
	LastStart  int64 // start of the last entry kept; 0 if none
}

// SweepBlockLog removes entries whose start is before cutoff or after future, and unreadable lines,
// by an atomic rewrite. Kept lines are copied unchanged. If there is nothing to remove it writes
// nothing. It reads the whole file, also the part past config.BlockLogMaxBytes that the last append
// before the "full" error may have written, so a full log shrinks again and no entry is lost. A file
// more than twice that size was not written by AppendBlockLog and is left alone.
func SweepBlockLog(path string, cutoff, future int64) (SweepResult, error) {
	var res SweepResult
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return res, nil
	}
	if err != nil {
		return res, err
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil {
		return res, err
	} else if fi.Size() > sweepMaxBytes {
		return res, fmt.Errorf("half-hour log is larger than %d bytes; not rewritten", int64(sweepMaxBytes))
	}
	tmp := fmt.Sprintf("%s.tmp.%d", path, os.Getpid())
	out, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, fileMode)
	if err != nil {
		return res, err
	}
	fail := func(err error) (SweepResult, error) {
		out.Close()
		os.Remove(tmp)
		return SweepResult{}, err
	}
	if err := out.Chmod(fileMode); err != nil {
		return fail(err)
	}
	w := bufio.NewWriter(out)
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
		case e.Start < cutoff:
			res.Expired++
		case e.Start > future:
			res.Future++
		default:
			res.Entries++
			res.LastStart = e.Start
			_, err := w.Write(l.b)
			return err
		}
		return nil
	})
	if err == nil {
		err = w.Flush()
	}
	if err != nil {
		return fail(err)
	}
	if res.Expired+res.Future+res.Unreadable == 0 {
		out.Close()
		os.Remove(tmp)
		return res, nil
	}
	if err := out.Sync(); err != nil {
		return fail(err)
	}
	if err := out.Close(); err != nil {
		os.Remove(tmp)
		return SweepResult{}, err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return SweepResult{}, err
	}
	return res, syncDir(path)
}

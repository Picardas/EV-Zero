// SPDX-License-Identifier: MIT

// Package state loads and atomically saves the settings file (SPEC §8.6), a plain key=value
// text file.
package state

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Picardas/ev-zero/internal/config"
	"github.com/Picardas/ev-zero/internal/model"
)

// PowerLossWarning is the warning Load returns when it downgrades a persisted On (SPEC §8.6).
const PowerLossWarning = "power-loss safety: downgraded persisted mode On -> Off on startup"

// maxFileBytes bounds the read; a valid file is under 3 KiB (SPEC §3.3 bounded inputs).
const maxFileBytes = 16 << 10

// Field limits (SPEC §8.6).
const (
	maxEnergyKWh  = 1e9
	maxBoottimeS  = 100 * 366 * 24 * 3600 // a century of uptime
	fileMode      = 0o600
	keyBootID     = "clock_sync_boot_id"
	keyBoottimeS  = "clock_sync_boottime_s"
	incompleteRec = "state file: incomplete clock sync record (ignored)"
)

// File is the state file's contents: the settings and the clock sync record (SPEC §8.1.1).
type File struct {
	Settings model.Settings
	Clock    model.ClockSync // zero if the file has none
	Cost     model.CostState // zero if the file has none (SPEC §8.10)
	// Unlogged are the closed blocks not yet in the half-hour log, oldest first (SPEC §8.10.4).
	Unlogged []model.LogEntry
}

const (
	maxCostValue   = 1e9
	maxCapSeconds  = 172800
	maxBlockKWh    = 1e6
	incompleteOpen = "state file: incomplete open block (ignored)"
)

// roundTo rounds v to a multiple of 1/scale, the precision the key is written with, so that
// Format(Parse(x)) is a fixed point (SPEC §8.6). -0 becomes 0.
func roundTo(v, scale float64) float64 {
	r := math.Round(v*scale) / scale
	if r == 0 {
		return 0
	}
	return r
}

// inRange reports a finite v with 0 <= v <= max.
func inRange(v, max float64) bool { return v >= 0 && v <= max }

func defaultFile() File { return File{Settings: model.DefaultSettings()} }

// Load reads path. A missing file returns defaults and no error. Invalid fields keep their
// defaults and are reported in warnings. A persisted On is downgraded to Off (power-loss safety)
// and PowerLossWarning is among the warnings. Any other read error returns defaults and the error.
func Load(path string) (file File, warnings []string, err error) {
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return defaultFile(), nil, nil
	}
	if err != nil {
		return defaultFile(), nil, fmt.Errorf("read state file: %w", err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxFileBytes+1))
	if err != nil {
		return defaultFile(), nil, fmt.Errorf("read state file %s: %w", path, err)
	}
	if len(data) > maxFileBytes {
		return defaultFile(), nil, fmt.Errorf("read state file %s: larger than %d bytes", path, maxFileBytes)
	}
	file, warnings = Parse(data)
	return file, warnings, nil
}

// Parse decodes the file contents. Lines are key=value; CRLF, blank lines, lines without '=' and
// unknown keys are ignored. Each invalid value keeps its default and adds a warning. The clock
// record is kept only if both of its keys are present and valid.
func Parse(data []byte) (File, []string) {
	s := model.DefaultSettings()
	var warns []string
	bad := func(key, val string) {
		warns = append(warns, fmt.Sprintf("state file: invalid %s=%q (keeping default)", key, val))
	}
	var (
		bootID                 string
		bt                     time.Duration
		haveID, haveBT         bool
		badClock, seenClock    bool
		dispatch               []model.Window // at most 17: 17 only detects "too many" (SPEC §8.6)
		dispatchErr            error          // the first failure
		cost                   model.CostState
		capDay, capSec         string // raw values of the cap_* pair
		capDaySeen, capSecSeen bool
		capDayV                int32
		capSecF                float64
		capDayOK, capSecOK     bool
		block                  = map[string]string{} // the raw block_* values
		unlogged               []model.LogEntry
		tooMany                bool
	)
	for line := range bytes.Lines(data) {
		key, val, ok := strings.Cut(strings.TrimSpace(string(line)), "=")
		if !ok {
			continue
		}
		key, val = strings.TrimSpace(key), strings.TrimSpace(val)
		switch key {
		case "version":
			if val != "1" {
				warns = append(warns, fmt.Sprintf("state file: unexpected version %q (reading anyway)", val))
			}
		case "mode":
			if m, err := model.ParseMode(val, true); err == nil {
				s.Mode = m
			} else {
				bad(key, val)
			}
		case "t1_enabled", "t2_enabled", "random_start_delay":
			b, ok := parseBool(val)
			if !ok {
				bad(key, val)
				continue
			}
			switch key {
			case "t1_enabled":
				s.Timers[0].Enabled = b
			case "t2_enabled":
				s.Timers[1].Enabled = b
			default:
				s.RandomStartDelay = b
			}
		case "t1_start", "t1_end", "t2_start", "t2_end":
			n, err := strconv.ParseUint(val, 10, 16)
			if err != nil || n >= config.MinutesPerDay {
				bad(key, val)
				continue
			}
			t := &s.Timers[key[1]-'1']
			if strings.HasSuffix(key, "_start") {
				t.Start = uint16(n)
			} else {
				t.End = uint16(n)
			}
		case "voltage_correction":
			v, err := strconv.ParseFloat(val, 64)
			if err != nil || !(v >= config.VoltageCorrMin && v <= config.VoltageCorrMax) {
				bad(key, val)
				continue
			}
			s.VoltageCorrection = v
		case "energy_total_kwh":
			v, err := strconv.ParseFloat(val, 64)
			if err != nil || !(v >= 0 && v <= maxEnergyKWh) {
				bad(key, val)
				continue
			}
			s.EnergyTotalKWh = v
		case "dispatch":
			if len(dispatch) >= config.MaxDispatchWindows+1 {
				continue
			}
			w, err := model.ParseWindow(val)
			if err != nil {
				if dispatchErr == nil {
					dispatchErr = fmt.Errorf("window %d: %w", len(dispatch)+1, err)
				}
				continue
			}
			dispatch = append(dispatch, w)
		case "peak_rate", "off_peak_rate":
			v, err := strconv.ParseFloat(val, 64)
			if err != nil || !(v >= 0 && v <= config.RateMax) {
				bad(key, val)
				continue
			}
			if key == "peak_rate" {
				s.Tariff.PeakRate, s.Tariff.PeakSet = model.RoundRate(v), true
			} else {
				s.Tariff.OffPeakRate, s.Tariff.OffPeakSet = model.RoundRate(v), true
			}
		case "rates_set_unix":
			n, err := strconv.ParseInt(val, 10, 64)
			if err != nil || n < 1 || n > model.MaxTime {
				bad(key, val)
				continue
			}
			s.Tariff.RatesSetAt = n
		case "off_peak_start", "off_peak_end":
			n, err := strconv.ParseUint(val, 10, 16)
			if err != nil || n >= config.MinutesPerDay {
				bad(key, val)
				continue
			}
			if key == "off_peak_start" {
				s.Tariff.OffPeakStart = uint16(n)
			} else {
				s.Tariff.OffPeakEnd = uint16(n)
			}
		case "currency":
			if !slices.Contains(config.Currencies, val) {
				bad(key, val)
				continue
			}
			s.Tariff.Currency = val
		case "six_hour_rule":
			b, ok := parseBool(val)
			if !ok {
				bad(key, val)
				continue
			}
			s.Tariff.SixHourRule = b
		case "cost_off_peak_kwh", "cost_peak_kwh", "cost_off_peak", "cost_peak", "cost_untimed_kwh":
			v, err := strconv.ParseFloat(val, 64)
			if err != nil || !inRange(v, maxCostValue) {
				bad(key, val)
				continue
			}
			switch key {
			case "cost_off_peak_kwh":
				cost.OffPeakKWh = roundTo(v, 1e6)
			case "cost_peak_kwh":
				cost.PeakKWh = roundTo(v, 1e6)
			case "cost_off_peak":
				cost.OffPeakCost = roundTo(v, 1e4)
			case "cost_peak":
				cost.PeakCost = roundTo(v, 1e4)
			default:
				cost.UntimedKWh = roundTo(v, 1e6)
			}
		case "cost_last_block":
			n, err := strconv.ParseInt(val, 10, 64)
			if err != nil || n < 1 || n > model.MaxTime {
				bad(key, val)
				continue
			}
			cost.LastStart = n
		case "cap_day":
			capDay, capDaySeen = val, true
			n, err := strconv.ParseInt(val, 10, 32)
			if err != nil || n < 19700101 || n > 99991231 {
				bad(key, val)
				continue
			}
			capDayV, capDayOK = int32(n), true
		case "cap_seconds":
			capSec, capSecSeen = val, true
			v, err := strconv.ParseFloat(val, 64)
			if err != nil || !inRange(v, maxCapSeconds) {
				bad(key, val)
				continue
			}
			capSecF, capSecOK = roundTo(v, 1), true
		case "unlogged":
			if len(unlogged) >= config.CostUnloggedMax {
				tooMany = true
				continue
			}
			e, err := ParseLogEntry(val)
			if err != nil {
				bad(key, val)
				continue
			}
			unlogged = append(unlogged, e)
		case "block_start", "block_kwh", "block_charge_s", "block_cap_s", "block_flags":
			block[key] = val
		case keyBootID:
			seenClock = true
			if !model.ValidBootID(val) {
				bad(key, val)
				badClock = true
				continue
			}
			bootID, haveID = val, true
		case keyBoottimeS:
			seenClock = true
			n, err := strconv.ParseUint(val, 10, 64)
			if err != nil || n > maxBoottimeS {
				bad(key, val)
				badClock = true
				continue
			}
			bt, haveBT = time.Duration(n)*time.Second, true
		}
	}
	if dispatchErr != nil || len(dispatch) > 0 {
		if dispatchErr == nil && len(dispatch) > config.MaxDispatchWindows {
			dispatchErr = fmt.Errorf("%d or more windows, at most %d", len(dispatch), config.MaxDispatchWindows)
		}
		var list model.DispatchList
		if dispatchErr == nil {
			list, dispatchErr = model.NewDispatchList(dispatch)
		}
		if dispatchErr != nil {
			warns = append(warns, fmt.Sprintf("state file: invalid dispatch list (ignored): %v", dispatchErr))
		} else {
			s.Dispatches = list
		}
	}
	// cap_day and cap_seconds are used only together. A key that is alone is reported; an invalid
	// one was reported when it was read.
	if capDayOK && capSecOK {
		cost.CapDay, cost.CapSeconds = capDayV, capSecF
	} else {
		if capDayOK && !capSecSeen {
			bad("cap_day", capDay)
		}
		if capSecOK && !capDaySeen {
			bad("cap_seconds", capSec)
		}
	}
	if len(block) > 0 {
		if b, ok := parseBlock(block); ok {
			cost.Open = b
		} else {
			warns = append(warns, incompleteOpen)
		}
	}
	if tooMany {
		warns = append(warns, "state file: too many unlogged entries (ignored)")
	}
	var kept []model.LogEntry
	for _, e := range unlogged {
		if len(kept) > 0 && e.Start <= kept[len(kept)-1].Start {
			bad("unlogged", FormatLogEntry(e))
			continue
		}
		kept = append(kept, e)
	}
	if s.Mode == model.ModeOn {
		s.Mode = model.ModeOff
		warns = append(warns, PowerLossWarning)
	}
	f := File{Settings: s, Cost: cost, Unlogged: kept}
	switch {
	case haveID && haveBT:
		f.Clock = model.ClockSync{BootID: bootID, Boottime: bt}
	case seenClock && !badClock:
		warns = append(warns, incompleteRec)
	}
	return f, warns
}

// parseBlock reads the open block from its five block_* values; ok is false unless all five are
// present and valid (SPEC §8.6).
func parseBlock(m map[string]string) (model.Block, bool) {
	var b model.Block
	if len(m) != 5 {
		return b, false
	}
	start, err := strconv.ParseInt(m["block_start"], 10, 64)
	if err != nil || start < 1 || start > model.MaxTime || start%1800 != 0 {
		return b, false
	}
	kwh, err := strconv.ParseFloat(m["block_kwh"], 64)
	if err != nil || !inRange(kwh, maxBlockKWh) {
		return b, false
	}
	chargeS, err := strconv.ParseFloat(m["block_charge_s"], 64)
	if err != nil || !inRange(chargeS, maxCapSeconds) {
		return b, false
	}
	capS, err := strconv.ParseFloat(m["block_cap_s"], 64)
	if err != nil || !inRange(capS, maxCapSeconds) {
		return b, false
	}
	switch m["block_flags"] {
	case "-":
	case "d":
		b.Dispatch = true
	case "u":
		b.Untimed = true
	case "du":
		b.Dispatch, b.Untimed = true, true
	default:
		return b, false
	}
	b.Start, b.KWh, b.ChargeS, b.CapS = start, roundTo(kwh, 1e6), roundTo(chargeS, 1), roundTo(capS, 1)
	return b, true
}

func parseBool(v string) (bool, bool) {
	switch v {
	case "0":
		return false, true
	case "1":
		return true, true
	}
	return false, false
}

// Format renders f in the file format. The clock record is written only if it is valid; its
// boottime is floored to whole seconds, which can only make it look older.
func Format(f File) []byte {
	s := f.Settings
	b2i := func(b bool) int {
		if b {
			return 1
		}
		return 0
	}
	corr, energy := s.VoltageCorrection, s.EnergyTotalKWh
	if math.IsNaN(corr) || math.IsInf(corr, 0) {
		corr = config.VoltageCorrDefault
	}
	if math.IsNaN(energy) || math.IsInf(energy, 0) {
		energy = 0
	}
	t1, t2 := s.Timers[0], s.Timers[1]
	b := fmt.Appendf(nil, "version=1\nmode=%s\n"+
		"t1_enabled=%d\nt1_start=%d\nt1_end=%d\n"+
		"t2_enabled=%d\nt2_start=%d\nt2_end=%d\n"+
		"voltage_correction=%.2f\nenergy_total_kwh=%.6f\nrandom_start_delay=%d\n",
		s.Mode, b2i(t1.Enabled), t1.Start, t1.End, b2i(t2.Enabled), t2.Start, t2.End,
		corr, energy, b2i(s.RandomStartDelay))
	for _, w := range s.Dispatches.Windows() {
		b = fmt.Appendf(b, "dispatch=%s\n", w)
	}
	t := s.Tariff
	rateOK := func(v float64) bool { return v >= 0 && v <= config.RateMax }
	if t.PeakSet && rateOK(t.PeakRate) {
		b = fmt.Appendf(b, "peak_rate=%.4f\n", t.PeakRate)
	}
	if t.OffPeakSet && rateOK(t.OffPeakRate) {
		b = fmt.Appendf(b, "off_peak_rate=%.4f\n", t.OffPeakRate)
	}
	if t.RatesSetAt > 0 {
		b = fmt.Appendf(b, "rates_set_unix=%d\n", t.RatesSetAt)
	}
	if t.OffPeakStart != config.OffPeakStartDefault {
		b = fmt.Appendf(b, "off_peak_start=%d\n", t.OffPeakStart)
	}
	if t.OffPeakEnd != config.OffPeakEndDefault {
		b = fmt.Appendf(b, "off_peak_end=%d\n", t.OffPeakEnd)
	}
	if t.Currency != config.CurrencyDefault && slices.Contains(config.Currencies, t.Currency) {
		b = fmt.Appendf(b, "currency=%s\n", t.Currency)
	}
	if t.SixHourRule {
		b = append(b, "six_hour_rule=1\n"...)
	}
	b = appendCost(b, f.Cost)
	for _, e := range f.Unlogged {
		b = append(b, "unlogged="+FormatLogEntry(e)+"\n"...)
	}
	if c := f.Clock; model.ValidBootID(c.BootID) && c.Boottime >= 0 && c.Boottime/time.Second <= maxBoottimeS {
		b = fmt.Appendf(b, "%s=%s\n%s=%d\n", keyBootID, c.BootID, keyBoottimeS, int64(c.Boottime/time.Second))
	}
	return b
}

// Save writes f atomically: temp file 0600, fsync, rename, fsync directory.
func Save(path string, f File) error {
	if err := saveAtomic(path, Format(f)); err != nil {
		return fmt.Errorf("save state: %w", err)
	}
	return nil
}

// saveAtomic replaces path with data: it writes a 0600 temp file next to it, fsyncs it, renames
// it over path and fsyncs the directory. A crash leaves either the old file or the new one.
func saveAtomic(path string, data []byte) error {
	tmp := fmt.Sprintf("%s.tmp.%d", path, os.Getpid())
	if err := writeSync(tmp, data); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	// The rename is durable only once the directory entry is flushed.
	return syncDir(path)
}

// syncDir flushes the directory that holds path, so that a new or renamed entry is durable.
func syncDir(path string) error {
	d, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer d.Close()
	if err := d.Sync(); err != nil {
		return fmt.Errorf("fsync dir: %w", err)
	}
	return nil
}

func writeSync(name string, data []byte) error {
	f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, fileMode)
	if err != nil {
		return err
	}
	// A stale temp file may have been created with another mode.
	err = f.Chmod(fileMode)
	if err == nil {
		_, err = f.Write(data)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// appendCost writes the cost keys of I-9, each only under its condition: a zero cost state adds no
// line. Inside the cap_* and block_* groups a number that is not finite or is outside the range
// Parse accepts is written as 0.
func appendCost(b []byte, c model.CostState) []byte {
	for _, k := range []struct {
		key    string
		v      float64
		scale  float64
		digits int
	}{
		{"cost_off_peak_kwh", c.OffPeakKWh, 1e6, 6}, {"cost_peak_kwh", c.PeakKWh, 1e6, 6},
		{"cost_off_peak", c.OffPeakCost, 1e4, 4}, {"cost_peak", c.PeakCost, 1e4, 4},
		{"cost_untimed_kwh", c.UntimedKWh, 1e6, 6},
	} {
		if r := roundTo(k.v, k.scale); r > 0 && r <= maxCostValue {
			b = fmt.Appendf(b, "%s=%.*f\n", k.key, k.digits, r)
		}
	}
	if c.LastStart != 0 {
		b = fmt.Appendf(b, "cost_last_block=%d\n", c.LastStart)
	}
	secs := func(v float64) float64 {
		if !inRange(v, maxCapSeconds) {
			return 0
		}
		return roundTo(v, 1)
	}
	if c.CapDay != 0 {
		b = fmt.Appendf(b, "cap_day=%d\ncap_seconds=%.0f\n", c.CapDay, secs(c.CapSeconds))
	}
	if o := c.Open; o.Start != 0 {
		flags := "-"
		switch {
		case o.Dispatch && o.Untimed:
			flags = "du"
		case o.Dispatch:
			flags = "d"
		case o.Untimed:
			flags = "u"
		}
		kwh := 0.0
		if inRange(o.KWh, maxBlockKWh) {
			kwh = roundTo(o.KWh, 1e6)
		}
		b = fmt.Appendf(b, "block_start=%d\nblock_kwh=%.6f\nblock_charge_s=%.0f\nblock_cap_s=%.0f\nblock_flags=%s\n",
			o.Start, kwh, secs(o.ChargeS), secs(o.CapS), flags)
	}
	return b
}

// SPDX-License-Identifier: MIT

package controller

import (
	"math"
	"time"

	"github.com/Picardas/ev-zero/internal/config"
	"github.com/Picardas/ev-zero/internal/logx"
	"github.com/Picardas/ev-zero/internal/model"
)

// This file is pure, like core.go: half-hour blocks, bands and cost (SPEC §8.10). It does no I/O;
// the wall clock comes in through Inputs.Wall.

const blockSeconds = int64(config.BlockLength / time.Second)

func blockStart(unix int64) int64 { return unix - unix%blockSeconds }

// inStandardWindow reports whether any of the 30 minutes of the block starting at start is inside the
// daily window [from, to) of local time (SPEC §8.10.3 rule 1). The window follows the timer rules.
func inStandardWindow(start int64, from, to uint16, loc *time.Location) bool {
	w := model.Timer{Enabled: true, Start: from, End: to}
	for i := int64(0); i < 30; i++ {
		lt := time.Unix(start+60*i, 0).In(loc)
		if TimerActive(w, lt.Hour()*60+lt.Minute()) {
			return true
		}
	}
	return false
}

// countingDay is the noon-to-noon day of the block starting at start, as yyyymmdd of the local date
// on which that day's noon falls (SPEC §8.10.3).
func countingDay(start int64, loc *time.Location) int32 {
	lt := time.Unix(start, 0).In(loc)
	if lt.Hour() < 12 {
		lt = lt.AddDate(0, 0, -1)
	}
	return int32(lt.Year()*10000 + int(lt.Month())*100 + lt.Day())
}

// overCap reports a six-hour counter that has reached the cap (SPEC §8.10.3 rule 3).
func overCap(capS float64) bool {
	return capS >= (config.SixHourCap - config.SixHourMargin).Seconds()
}

// costPlan runs on every tick with a trusted wall clock, before the dispatch list is pruned.
func (c *Core) costPlan(wall time.Time) {
	now := wall.Unix()
	c.loc = wall.Location()
	if b := blockStart(now); b != c.cur {
		c.cur, c.curDispatch = b, false
	}
	c.latchDispatch(c.s.Dispatches, now)
	c.dropFutureBlocks(now)
	if o := c.cost.Open; o.Start != 0 && now >= o.Start+blockSeconds {
		c.closeBlock()
	}
	if c.cost.UntimedKWh > 0 && c.openBlock() {
		o := &c.cost.Open
		c.logf(logx.Warn, "untimed energy %.3f kWh (recorded without a trusted clock) added to block %s and priced at peak",
			c.cost.UntimedKWh, model.FormatTime(o.Start))
		o.KWh += c.cost.UntimedKWh
		o.Untimed = true
		c.cost.UntimedKWh = 0
		c.dirty = true
	}
}

// dropFutureBlocks handles block starts that were recorded with a wrong clock: more than
// config.BlockFutureSlack ahead of now (SPEC §8.10.2). Recording restarts from the current half-hour:
// the open block's energy becomes untimed, and nothing later than the half-hour before the current
// one is kept, neither as the last closed block nor in the queue for the log. The Runner sweeps the
// log with the same limit (TakeSweep), so the core and the log restart from the same point.
func (c *Core) dropFutureBlocks(now int64) {
	last := max(c.cost.LastStart, c.cost.Open.Start)
	for _, e := range c.unlogged {
		last = max(last, e.Start)
	}
	if last <= now+int64(config.BlockFutureSlack/time.Second) {
		return
	}
	limit := c.cur - blockSeconds
	kept := c.unlogged[:0]
	for _, e := range c.unlogged {
		if e.Start <= limit {
			kept = append(kept, e)
		}
	}
	dropped := len(c.unlogged) - len(kept)
	c.unlogged = kept
	c.logf(logx.Warn, "half-hour blocks: a block start (%s) is more than a day ahead of the clock; recording restarts now (%d entries waiting for the log dropped)",
		model.FormatTime(last), dropped)
	c.cost.UntimedKWh += c.cost.Open.KWh
	c.cost.Open = model.Block{}
	c.cost.LastStart = min(c.cost.LastStart, limit)
	c.dirty, c.sweepNow = true, true
}

// TakeSweep reports, once, that the half-hour log must be swept now, with the start of the half-hour
// before the current one as its future limit: it may hold entries dated later (SPEC §8.10.4).
func (c *Core) TakeSweep() bool {
	v := c.sweepNow
	c.sweepNow = false
	return v
}

// latchDispatch marks the current half-hour if a window of l has started and ends after the
// half-hour's start (SPEC §8.10.3 rule 2).
func (c *Core) latchDispatch(l model.DispatchList, now int64) {
	if c.cur == 0 {
		return
	}
	for _, w := range l.Windows() {
		if w.Start <= now && w.End > c.cur {
			c.curDispatch = true
		}
	}
	if c.curDispatch && c.cost.Open.Start == c.cur {
		c.cost.Open.Dispatch = true
	}
}

// openBlock makes sure a block is open and reports whether one is. A new block needs a trusted clock
// and a start later than the last closed block's (SPEC §8.10.2).
func (c *Core) openBlock() bool {
	if c.cost.Open.Start != 0 {
		return true
	}
	if c.cur == 0 || c.cur <= c.cost.LastStart {
		return false
	}
	if day := countingDay(c.cur, c.loc); day != c.cost.CapDay {
		c.cost.CapDay, c.cost.CapSeconds = day, 0
	}
	c.cost.Open = model.Block{Start: c.cur, CapS: c.cost.CapSeconds, Dispatch: c.curDispatch}
	return true
}

// costAdd books kwh, accrued over dt, to the open block, or as untimed energy.
func (c *Core) costAdd(kwh float64, dt time.Duration) {
	c.sessionBlockKWh += kwh
	if c.cur != 0 && c.openBlock() {
		c.cost.Open.KWh += kwh
		c.cost.Open.ChargeS += dt.Seconds()
		return
	}
	c.cost.UntimedKWh += kwh
}

// closeBlock bands and prices the open block with the settings held now (SPEC §8.10.3), adds it to
// the totals, queues its log entry and asks for a save.
func (c *Core) closeBlock() {
	b, t := c.cost.Open, c.s.Tariff
	std := inStandardWindow(b.Start, t.OffPeakStart, t.OffPeakEnd, c.loc)
	base := std || b.Dispatch
	e := model.LogEntry{Start: b.Start, KWh: b.KWh, Standard: std, Dispatch: b.Dispatch, Untimed: b.Untimed}
	e.OverCap = t.SixHourRule && base && overCap(b.CapS)
	e.OffPeak = base && !e.OverCap && !b.Untimed
	rate := t.PeakRate
	if e.OffPeak {
		rate = t.OffPeakRate
	}
	if t.Priced() {
		e.Priced, e.Rate, e.Cost = true, rate, math.Round(b.KWh*rate*1e4)/1e4
	}
	if e.OffPeak {
		c.cost.OffPeakKWh += b.KWh
		c.cost.OffPeakCost += e.Cost
	} else {
		c.cost.PeakKWh += b.KWh
		c.cost.PeakCost += e.Cost
	}
	if base {
		// Charging time in off-peak half-hours, at most the block's length (SPEC §8.10.3).
		c.cost.CapSeconds += math.Min(b.ChargeS, config.BlockLength.Seconds())
	}
	switch {
	case e.Priced:
		c.sessionCost += c.sessionBlockKWh * rate
	case c.sessionBlockKWh > 0:
		c.sessionUnpriced = true
	}
	c.sessionBlockKWh = 0
	c.cost.LastStart, c.cost.Open = b.Start, model.Block{}
	if len(c.unlogged) >= config.CostUnloggedMax {
		c.logf(logx.Error, "half-hour log: entry %s dropped (%d entries waiting to be written)",
			model.FormatTime(c.unlogged[0].Start), len(c.unlogged))
		c.unlogged = c.unlogged[1:]
	}
	c.unlogged = append(c.unlogged, e)
	c.dirty, c.saveNow = true, true
	if e.Priced {
		c.logf(logx.Info, "half-hour block %s closed: %.3f kWh %s, cost %.2f %s",
			model.FormatTime(e.Start), e.KWh, bandOf(e.OffPeak), e.Cost, t.Currency)
	} else {
		c.logf(logx.Info, "half-hour block %s closed: %.3f kWh %s, no cost (rates not set)",
			model.FormatTime(e.Start), e.KWh, bandOf(e.OffPeak))
	}
}

func bandOf(offPeak bool) model.Band {
	if offPeak {
		return model.BandOffPeak
	}
	return model.BandPeak
}

// bandNow is the band a block of the current half-hour would get now (SPEC §8.10.3).
func (c *Core) bandNow() model.Band {
	if c.cur == 0 {
		return model.BandUnknown
	}
	t := c.s.Tariff
	base := c.curDispatch || inStandardWindow(c.cur, t.OffPeakStart, t.OffPeakEnd, c.loc)
	capS := 0.0
	if countingDay(c.cur, c.loc) == c.cost.CapDay {
		capS = c.cost.CapSeconds
	}
	if o := c.cost.Open; o.Start == c.cur {
		if o.Untimed {
			return model.BandPeak
		}
		base, capS = base || o.Dispatch, o.CapS
	}
	if base && !(t.SixHourRule && overCap(capS)) {
		return model.BandOffPeak
	}
	return model.BandPeak
}

// sessionCostNow is Session Cost (SPEC §8.10.5).
func (c *Core) sessionCostNow() (cost float64, known bool) {
	t := c.s.Tariff
	if !t.Priced() || c.sessionUnpriced {
		return 0, false
	}
	rate := t.PeakRate
	if c.bandNow() == model.BandOffPeak {
		rate = t.OffPeakRate
	}
	return c.sessionCost + c.sessionBlockKWh*rate, true
}

// RestoreCost installs the cost state loaded at start. An open block that is not later than the last
// closed block cannot be continued: its energy becomes untimed.
func (c *Core) RestoreCost(cs model.CostState, unlogged []model.LogEntry) {
	if cs.Open.Start != 0 && cs.Open.Start <= cs.LastStart {
		cs.UntimedKWh += cs.Open.KWh
		cs.Open = model.Block{}
	}
	c.cost = cs
	c.unlogged = append([]model.LogEntry(nil), unlogged...)
	if n := len(c.unlogged) - config.CostUnloggedMax; n > 0 {
		c.unlogged = c.unlogged[n:]
	}
}

// Cost returns the cost state and a copy of the entries not yet in the half-hour log, for saving.
func (c *Core) Cost() (model.CostState, []model.LogEntry) {
	return c.cost, append([]model.LogEntry(nil), c.unlogged...)
}

// MarkLogged drops the queued entries whose start is at or before upTo: they are in the log.
func (c *Core) MarkLogged(upTo int64) {
	i := 0
	for i < len(c.unlogged) && c.unlogged[i].Start <= upTo {
		i++
	}
	c.unlogged = c.unlogged[i:]
}

// SPDX-License-Identifier: MIT

package controller

import (
	"errors"
	"math"
	"slices"

	"github.com/Picardas/ev-zero/internal/model"
)

// ErrClockUntrusted is returned when an operation requires a trusted wall clock
// (such as recording Home Assistant confirmation timestamps).
var ErrClockUntrusted = errors.New("clock is not trusted")

type totals struct {
	offPeakKWh, peakKWh   float64
	offPeakCost, peakCost float64
}

func roundTo(v, scale float64) float64 {
	r := math.Round(v*scale) / scale
	if r <= 0 {
		return 0
	}
	return r
}

func roundTotals(t totals) totals {
	return totals{
		offPeakKWh:  roundTo(t.offPeakKWh, 1e6),
		peakKWh:     roundTo(t.peakKWh, 1e6),
		offPeakCost: roundTo(t.offPeakCost, 1e4),
		peakCost:    roundTo(t.peakCost, 1e4),
	}
}

func subEntry(t totals, e model.LogEntry) totals {
	if e.OffPeak {
		t.offPeakKWh -= e.KWh
		if e.Priced {
			t.offPeakCost -= e.Cost
		}
	} else {
		t.peakKWh -= e.KWh
		if e.Priced {
			t.peakCost -= e.Cost
		}
	}
	return t
}

// buildBackfillBlocks walks entries backwards from endTotals (the cumulative lifetime totals right
// after entries[len(entries)-1] closed) and emits unconfirmed BackfillBlocks ordered oldest-first.
// unconfirmed hints the queue capacity (and returns nil without scanning when 0).
func buildBackfillBlocks(entries []model.LogEntry, endTotals totals, unconfirmed int) []model.BackfillBlock {
	if len(entries) == 0 || unconfirmed <= 0 {
		return nil
	}
	q := make([]model.BackfillBlock, 0, unconfirmed)
	cur := endTotals
	for i := len(entries) - 1; i >= 0; i-- {
		e := entries[i]
		if e.Confirmed == 0 {
			snap := roundTotals(cur)
			q = append(q, model.BackfillBlock{
				Entry:       e,
				OffPeakKWh:  snap.offPeakKWh,
				PeakKWh:     snap.peakKWh,
				OffPeakCost: snap.offPeakCost,
				PeakCost:    snap.peakCost,
			})
		}
		cur = subEntry(cur, e)
	}
	slices.Reverse(q)
	return q
}

// computeBackfillQueue builds the startup unconfirmed backfill queue in oldest-first order from
// halfhour.log entries, permanent lifetime totals in cost, unlogged closed blocks, and the known
// unconfirmed entry count.
func computeBackfillQueue(entries []model.LogEntry, cost model.CostState, unlogged []model.LogEntry, unconfirmed int) []model.BackfillBlock {
	cur := totals{
		offPeakKWh:  cost.OffPeakKWh,
		peakKWh:     cost.PeakKWh,
		offPeakCost: cost.OffPeakCost,
		peakCost:    cost.PeakCost,
	}
	var lastEntryStart int64
	if len(entries) > 0 {
		lastEntryStart = entries[len(entries)-1].Start
	}
	for _, u := range unlogged {
		if u.Start > lastEntryStart {
			cur = subEntry(cur, u)
		}
	}
	return buildBackfillBlocks(entries, cur, unconfirmed)
}

// appendBackfillBlocks turns newly logged entries into oldest-first BackfillBlocks using cost
// (which includes todo[len(todo)-1] and nothing newer).
func appendBackfillBlocks(todo []model.LogEntry, cost model.CostState) []model.BackfillBlock {
	return buildBackfillBlocks(todo, totals{
		offPeakKWh:  cost.OffPeakKWh,
		peakKWh:     cost.PeakKWh,
		offPeakCost: cost.OffPeakCost,
		peakCost:    cost.PeakCost,
	}, len(todo))
}

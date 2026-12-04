// SPDX-License-Identifier: MIT

package controller

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Picardas/ev-zero/internal/config"
	"github.com/Picardas/ev-zero/internal/model"
	"github.com/Picardas/ev-zero/internal/state"
)

func (s *saver) waitConfirmRetryPending() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for s.confirmAttempted == 0 || s.flushNow || !s.confirmLastAt.IsZero() || len(s.pendingConfirms) == 0 {
		s.cond.Wait()
	}
}

func (s *saver) waitConfirmFlushed(min uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for s.confirmFlushed < min {
		s.cond.Wait()
	}
}

func newBackfillRig(t *testing.T, stateText string, entries []model.LogEntry, opts ...rigOpt) *rig {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "state")
	if err := os.WriteFile(path, []byte(stateText), 0o600); err != nil {
		t.Fatal(err)
	}
	if len(entries) > 0 {
		if err := state.AppendBlockLog(filepath.Join(dir, config.BlockLogFileName), entries); err != nil {
			t.Fatal(err)
		}
	}
	allOpts := append([]rigOpt{func(o *Options) { o.StatePath = path }}, opts...)
	g := newRig(t, "", allOpts...)
	g.path = path
	return g
}

func TestF3_1_BackfillQueueCumulativeTotals(t *testing.T) {
	// Scenario: swept lifetime base (10 off-peak kWh / £0.70, 5 peak kWh / £1.50) plus:
	// - block 1: confirmed off-peak priced
	// - block 2: unconfirmed peak priced
	// - block 3: unconfirmed off-peak UNPRICED
	// - block 4 (unlogged in state file): unconfirmed off-peak priced
	b1 := model.LogEntry{Start: t0.Unix(), KWh: 2.0, OffPeak: true, Priced: true, Rate: 0.07, Cost: 0.14, Confirmed: t0.Add(time.Hour).Unix()}
	b2 := model.LogEntry{Start: t0.Add(30 * time.Minute).Unix(), KWh: 1.5, OffPeak: false, Priced: true, Rate: 0.30, Cost: 0.45}
	b3 := model.LogEntry{Start: t0.Add(60 * time.Minute).Unix(), KWh: 3.0, OffPeak: true, Priced: false}
	b4 := model.LogEntry{Start: t0.Add(90 * time.Minute).Unix(), KWh: 0.5, OffPeak: true, Priced: true, Rate: 0.07, Cost: 0.035}

	cost := model.CostState{
		OffPeakKWh:  10.0 + 2.0 + 3.0 + 0.5,
		PeakKWh:     5.0 + 1.5,
		OffPeakCost: 0.70 + 0.14 + 0.035,
		PeakCost:    1.50 + 0.45,
		LastStart:   b4.Start,
	}
	q := computeBackfillQueue([]model.LogEntry{b1, b2, b3}, cost, []model.LogEntry{b4}, 2)
	if len(q) != 2 {
		t.Fatalf("queue len = %d, want 2: %+v", len(q), q)
	}
	// b2 (oldest unconfirmed): lifetime totals after b2 closed (12.0 OP kWh, 6.5 PK kWh, 0.84 OP cost, 1.95 PK cost).
	if q[0].Entry.Start != b2.Start ||
		math.Abs(q[0].OffPeakKWh-12.0) > 1e-6 || math.Abs(q[0].PeakKWh-6.5) > 1e-6 ||
		math.Abs(q[0].OffPeakCost-0.84) > 1e-4 || math.Abs(q[0].PeakCost-1.95) > 1e-4 {
		t.Fatalf("q[0] = %+v", q[0])
	}
	// b3 (second unconfirmed): unpriced adds energy to OP (15.0 kWh) while OP cost stays 0.84.
	if q[1].Entry.Start != b3.Start ||
		math.Abs(q[1].OffPeakKWh-15.0) > 1e-6 || math.Abs(q[1].PeakKWh-6.5) > 1e-6 ||
		math.Abs(q[1].OffPeakCost-0.84) > 1e-4 || math.Abs(q[1].PeakCost-1.95) > 1e-4 {
		t.Fatalf("q[1] = %+v", q[1])
	}

	// Live Runner execution: incremental writeAll queue matches fresh startup reconstruction.
	g := newRig(t, "")
	g.charging()
	g.do(model.SetRate{Peak: true, Value: 0.30})
	g.do(model.SetRate{Value: 0.07})
	g.do(model.SetOffPeakStart{Minute: 0})
	g.do(model.SetOffPeakEnd{Minute: 60})
	g.chargeFor(95 * time.Minute) // closes 00:00 (off-peak), 00:30 (off-peak), 01:00 (peak)
	g.r.saver.waitWritten()
	g.nudge()

	liveSnap := g.r.Latest()
	if liveSnap.UnconfirmedBlocks != 3 || !liveSnap.HasNextBackfill {
		t.Fatalf("live snapshot unconfirmed=%d hasNext=%v", liveSnap.UnconfirmedBlocks, liveSnap.HasNextBackfill)
	}
	if err := g.stop(); err != nil {
		t.Fatal(err)
	}

	g2 := newRig(t, "", func(o *Options) { o.StatePath = g.path })
	reloaded := g2.r.Latest()
	if reloaded.UnconfirmedBlocks != 3 || !reloaded.HasNextBackfill {
		t.Fatalf("reloaded snapshot unconfirmed=%d hasNext=%v", reloaded.UnconfirmedBlocks, reloaded.HasNextBackfill)
	}
	if reloaded.NextBackfill.Entry.Start != liveSnap.NextBackfill.Entry.Start ||
		math.Abs(reloaded.NextBackfill.OffPeakKWh-liveSnap.NextBackfill.OffPeakKWh) > 1e-5 ||
		math.Abs(reloaded.NextBackfill.PeakKWh-liveSnap.NextBackfill.PeakKWh) > 1e-5 ||
		math.Abs(reloaded.NextBackfill.OffPeakCost-liveSnap.NextBackfill.OffPeakCost) > 1e-4 ||
		math.Abs(reloaded.NextBackfill.PeakCost-liveSnap.NextBackfill.PeakCost) > 1e-4 {
		t.Fatalf("live NextBackfill=%+v != reloaded %+v", liveSnap.NextBackfill, reloaded.NextBackfill)
	}
}

func TestF3_2_ConfirmAdvancesQueueAndPersists(t *testing.T) {
	b1 := model.LogEntry{Start: t0.Unix(), KWh: 1.2, OffPeak: true, Priced: true, Rate: 0.07, Cost: 0.084}
	b2 := model.LogEntry{Start: t0.Add(30 * time.Minute).Unix(), KWh: 0.8, OffPeak: false, Priced: true, Rate: 0.30, Cost: 0.24}
	stateText := fmt.Sprintf("version=1\nmode=Off\ncost_off_peak_kwh=1.2\ncost_peak_kwh=0.8\ncost_off_peak=0.084\ncost_peak=0.24\ncost_last_block=%d\n", b2.Start)
	g := seededRig(t, stateText, []model.LogEntry{b1, b2})
	g.clock.Advance(2 * time.Hour)
	g.start()
	g.nudge()
	g.r.saver.waitSwept()
	g.nudge()

	s := g.r.Latest()
	if s.UnconfirmedBlocks != 2 || !s.HasNextBackfill || s.NextBackfill.Entry.Start != b1.Start ||
		math.Abs(s.NextBackfill.OffPeakCost-0.084) > 1e-4 || math.Abs(s.NextBackfill.PeakCost-0) > 1e-4 {
		t.Fatalf("initial backfill snapshot: %+v", s)
	}

	g.do(model.ConfirmBlocks{Starts: []int64{b1.Start}})
	s = g.r.Latest()
	if s.UnconfirmedBlocks != 1 || !s.HasNextBackfill || s.NextBackfill.Entry.Start != b2.Start {
		t.Fatalf("after first confirm: %+v", s)
	}
	if !strings.Contains(g.logs.String(), "backfill: confirmed 1 blocks (1 remaining)") {
		t.Errorf("missing INF log:\n%s", g.logs)
	}

	// Still debounced on disk before 5s elapses, unless flushed explicitly.
	entries, _, err := state.ReadBlockLog(g.logPath())
	if err != nil {
		t.Fatal(err)
	}
	if entries[0].Confirmed != 0 {
		t.Fatalf("flushed too early before 5 s delay: %+v", entries[0])
	}

	// Advance past ConfirmFlushDelay and confirm second block too.
	g.clock.Advance(config.ConfirmFlushDelay + time.Second)
	g.nudge()
	g.do(model.ConfirmBlocks{Starts: []int64{b2.Start}})
	s = g.r.Latest()
	if s.UnconfirmedBlocks != 0 || s.HasNextBackfill {
		t.Fatalf("after second confirm: %+v", s)
	}
	g.clock.Advance(config.ConfirmFlushDelay + time.Second)
	g.nudge()
	g.r.saver.waitWritten()

	if err := g.stop(); err != nil {
		t.Fatal(err)
	}

	entries, info, err := state.ReadBlockLog(g.logPath())
	if err != nil {
		t.Fatal(err)
	}
	if info.Unconfirmed != 0 || entries[0].Confirmed == 0 || entries[1].Confirmed == 0 {
		t.Fatalf("after flush: info=%+v entries=%+v", info, entries)
	}

	// Restarting from persisted state sees zero unconfirmed blocks.
	g2 := newRig(t, "", func(o *Options) { o.StatePath = g.path })
	if s2 := g2.r.Latest(); s2.UnconfirmedBlocks != 0 || s2.HasNextBackfill {
		t.Fatalf("reloaded snapshot still has backfill: %+v", s2)
	}
}

func TestF3_2_ConfirmIdempotentAndOutOfOrder(t *testing.T) {
	b1 := model.LogEntry{Start: t0.Unix(), KWh: 1.0, OffPeak: true}
	b2 := model.LogEntry{Start: t0.Add(30 * time.Minute).Unix(), KWh: 1.0, OffPeak: true}
	b3 := model.LogEntry{Start: t0.Add(60 * time.Minute).Unix(), KWh: 1.0, OffPeak: true}
	stateText := fmt.Sprintf("version=1\nmode=Off\ncost_off_peak_kwh=3.0\ncost_last_block=%d\n", b3.Start)
	g := newBackfillRig(t, stateText, []model.LogEntry{b1, b2, b3}, func(o *Options) {
		o.ConfirmFlushDelay = -1
	})
	g.clock.Advance(2 * time.Hour)
	g.start()
	g.nudge()
	g.r.saver.waitSwept()

	// Out-of-order confirm (b3) leaves b1 oldest.
	g.do(model.ConfirmBlocks{Starts: []int64{b3.Start}})
	firstConfirmAt := g.clock.Now().Unix()
	s := g.r.Latest()
	if s.UnconfirmedBlocks != 2 || s.NextBackfill.Entry.Start != b1.Start {
		t.Fatalf("after out-of-order confirm: %+v", s)
	}

	// Duplicate / unknown confirm is a no-op and preserves original timestamp.
	g.clock.Advance(2 * time.Hour)
	g.do(model.ConfirmBlocks{Starts: []int64{b3.Start, t0.Add(24 * time.Hour).Unix()}})
	g.r.saver.waitWritten()
	entries, _, err := state.ReadBlockLog(g.logPath())
	if err != nil {
		t.Fatal(err)
	}
	if entries[2].Confirmed != firstConfirmAt {
		t.Fatalf("reconfirm overwrote timestamp: got %d, want %d", entries[2].Confirmed, firstConfirmAt)
	}

	// Confirm b1 and b2 out of order together.
	g.do(model.ConfirmBlocks{Starts: []int64{b2.Start, b1.Start}})
	g.r.saver.waitWritten()
	if s := g.r.Latest(); s.UnconfirmedBlocks != 0 || s.HasNextBackfill {
		t.Fatalf("queue not empty: %+v", s)
	}
}

func TestF3_2_ConfirmRefusedWhenClockUntrusted(t *testing.T) {
	b1 := model.LogEntry{Start: t0.Unix(), KWh: 1.0, OffPeak: true}
	stateText := fmt.Sprintf("version=1\nmode=Off\ncost_off_peak_kwh=1.0\ncost_last_block=%d\n", b1.Start)
	g := seededRig(t, stateText, []model.LogEntry{b1})
	g.host.unsynced.Store(true)
	g.start()
	g.nudge()

	err := g.r.Do(context.Background(), model.ConfirmBlocks{Starts: []int64{b1.Start}})
	if !errors.Is(err, ErrClockUntrusted) {
		t.Fatalf("confirm with untrusted clock = %v, want ErrClockUntrusted", err)
	}
	if !strings.Contains(g.logs.String(), "backfill confirmation deferred: clock not trusted") {
		t.Errorf("missing WRN:\n%s", g.logs)
	}
	if s := g.r.Latest(); s.UnconfirmedBlocks != 1 {
		t.Fatalf("block removed despite untrusted error: %+v", s)
	}

	// Once NTP syncs, confirmation succeeds.
	g.host.unsynced.Store(false)
	g.clock.Advance(15 * time.Second)
	g.nudge()
	g.do(model.ConfirmBlocks{Starts: []int64{b1.Start}})
	if s := g.r.Latest(); s.UnconfirmedBlocks != 0 {
		t.Fatalf("not confirmed after clock sync: %+v", s)
	}
}

func TestF3_2_ConfirmFlushedOnShutdownAndBeforeReboot(t *testing.T) {
	// (a) Shutdown flushes pending coalesced confirmation immediately.
	b1 := model.LogEntry{Start: t0.Unix(), KWh: 1.0, OffPeak: true}
	stateText := fmt.Sprintf("version=1\nmode=Off\ncost_off_peak_kwh=1.0\ncost_last_block=%d\n", b1.Start)
	g := seededRig(t, stateText, []model.LogEntry{b1})
	g.clock.Advance(2 * time.Hour)
	g.start()
	g.nudge()
	g.r.saver.waitSwept()
	g.do(model.ConfirmBlocks{Starts: []int64{b1.Start}})
	if err := g.stop(); err != nil {
		t.Fatal(err)
	}
	entries, _, err := state.ReadBlockLog(g.logPath())
	if err != nil {
		t.Fatal(err)
	}
	if entries[0].Confirmed == 0 {
		t.Fatalf("confirm not flushed on shutdown: %+v", entries[0])
	}

	// (b) Reboot waits for pending confirmations before asking the host to reboot.
	rb := &fakeRebooter{}
	var confirmedBeforeRequest bool
	g2 := newBackfillRig(t, stateText, []model.LogEntry{b1}, withRebooter(rb))
	g2.clock.Advance(2 * time.Hour)
	g2.host.advanceBoot(config.RebootMinUptime + time.Second)
	g2.start()
	g2.nudge()
	g2.r.saver.waitSwept()
	rb.onRequest = func() {
		es, _, rerr := state.ReadBlockLog(g2.logPath())
		confirmedBeforeRequest = rerr == nil && len(es) == 1 && es[0].Confirmed > 0
	}
	g2.do(model.ConfirmBlocks{Starts: []int64{b1.Start}})
	g2.do(model.Reboot{From: haClient})
	if !confirmedBeforeRequest {
		t.Fatal("pending confirm was not flushed to disk before Rebooter.Request")
	}
}

func TestF3_2_ConfirmFlushErrorRetries(t *testing.T) {
	b1 := model.LogEntry{Start: t0.Unix(), KWh: 1.0, OffPeak: true}
	stateText := fmt.Sprintf("version=1\nmode=Off\ncost_off_peak_kwh=1.0\ncost_last_block=%d\n", b1.Start)
	g := seededRig(t, stateText, []model.LogEntry{b1})
	var calls atomic.Int32
	var failConfirm atomic.Bool
	failConfirm.Store(true)
	g.r.saver.confirmLog = func(path string, m map[int64]int64) (state.ConfirmResult, error) {
		calls.Add(1)
		if failConfirm.Load() {
			return state.ConfirmResult{}, errors.New("read-only microSD")
		}
		return state.ConfirmBlockLog(path, m)
	}
	g.clock.Advance(2 * time.Hour)
	g.start()
	g.nudge()
	g.r.saver.waitSwept()

	// Confirm b1 -> queued with 5s coalesce delay.
	g.do(model.ConfirmBlocks{Starts: []int64{b1.Start}})
	g.clock.Advance(config.ConfirmFlushDelay + time.Second)
	g.nudge()
	// Wait until failed flush attempt completes and re-queues inFlight with cooldown reset.
	g.r.saver.waitConfirmRetryPending()
	if calls.Load() != 1 {
		t.Fatalf("calls = %d, want 1", calls.Load())
	}

	// A sweep coinciding with an already-failed flush (confirmLastAt still zero before cooldown
	// starts on the next tick) skips the sweep without issuing a duplicate confirmLog write.
	g.r.saver.sweep(t0.Add(-180*24*time.Hour).Unix(), t0.Add(-90*24*time.Hour).Unix(), t0.Add(24*time.Hour).Unix())
	g.r.saver.waitSwept()
	if calls.Load() != 1 {
		t.Fatalf("sweep retried failed confirm flush: calls = %d", calls.Load())
	}

	// Next ticks at +2 s (starts 5 s cooldown) and +4 s (2 s into cooldown) must NOT retry.
	g.clock.Advance(2 * time.Second)
	g.nudge()
	g.clock.Advance(2 * time.Second)
	g.nudge()
	if calls.Load() != 1 {
		t.Fatalf("retried during cooldown: calls = %d", calls.Load())
	}

	// Recovery after cooldown (>= 5 s from cooldown start) fires via timer without waitWritten.
	failConfirm.Store(false)
	g.clock.Advance(config.ConfirmFlushDelay + time.Second)
	g.nudge()
	g.r.saver.waitConfirmFlushed(1)
	if calls.Load() != 2 {
		t.Fatalf("expected 2 confirmLog calls, got %d", calls.Load())
	}
	entries, _, err := state.ReadBlockLog(g.logPath())
	if err != nil || entries[0].Confirmed == 0 {
		t.Fatalf("entries after retry = %+v, err=%v", entries, err)
	}

	// Persistent confirmLog error must not spin or hang sweep or close.
	b2 := model.LogEntry{Start: t0.Add(30 * time.Minute).Unix(), KWh: 1.0, OffPeak: true}
	g2 := seededRig(t, fmt.Sprintf("version=1\nmode=Off\ncost_off_peak_kwh=1.0\ncost_last_block=%d\n", b2.Start), []model.LogEntry{b2})
	var failCalls, sweepCalls atomic.Int32
	g2.r.saver.confirmLog = func(string, map[int64]int64) (state.ConfirmResult, error) {
		failCalls.Add(1)
		return state.ConfirmResult{}, errors.New("broken card")
	}
	g2.r.saver.sweepLog = func(string, int64, int64, int64) (state.SweepResult, error) {
		sweepCalls.Add(1)
		return state.SweepResult{}, nil
	}
	g2.clock.Advance(2 * time.Hour)
	g2.start()
	g2.nudge()
	g2.r.saver.waitSwept()
	initialSweeps := sweepCalls.Load()

	g2.do(model.ConfirmBlocks{Starts: []int64{b2.Start}})
	g2.r.saver.sweep(t0.Add(-180*24*time.Hour).Unix(), t0.Add(-90*24*time.Hour).Unix(), t0.Add(24*time.Hour).Unix())
	g2.r.saver.waitSwept()
	if sweepCalls.Load() != initialSweeps {
		t.Fatalf("sweep ran despite failed pre-sweep confirm flush")
	}
	// Trigger shutdown with pending failed confirm: must flush once and return cleanly.
	beforeClose := failCalls.Load()
	if err := g2.stop(); err != nil {
		t.Fatal(err)
	}
	if failCalls.Load() != beforeClose+1 {
		t.Fatalf("close() retried %d times (expected 1)", failCalls.Load()-beforeClose)
	}
}

func TestF3_2_ConfirmBatchAndMaxWait(t *testing.T) {
	// (a) ConfirmFlushBatch (16): reaching 16 buffered blocks flushes immediately without clock advance.
	var batchEntries []model.LogEntry
	var batchState strings.Builder
	batchState.WriteString("version=1\nmode=Off\ncost_off_peak_kwh=16.0\n")
	for i := range config.ConfirmFlushBatch {
		st := t0.Add(-time.Duration(config.ConfirmFlushBatch-i) * 30 * time.Minute).Unix()
		batchEntries = append(batchEntries, model.LogEntry{Start: st, KWh: 1.0, OffPeak: true})
	}
	fmt.Fprintf(&batchState, "cost_last_block=%d\n", batchEntries[len(batchEntries)-1].Start)
	g := seededRig(t, batchState.String(), batchEntries)
	g.clock.Advance(2 * time.Hour)
	g.start()
	g.nudge()
	g.r.saver.waitSwept()

	first15 := make([]int64, 0, config.ConfirmFlushBatch-1)
	for _, e := range batchEntries[:config.ConfirmFlushBatch-1] {
		first15 = append(first15, e.Start)
	}
	g.do(model.ConfirmBlocks{Starts: first15})
	g.nudge()
	disk15, _, err := state.ReadBlockLog(g.logPath())
	if err != nil {
		t.Fatal(err)
	}
	if disk15[0].Confirmed != 0 {
		t.Fatalf("flushed below batch threshold: %+v", disk15[0])
	}

	// Confirming the 16th block hits ConfirmFlushBatch and flushes without waiting ConfirmFlushDelay.
	g.do(model.ConfirmBlocks{Starts: []int64{batchEntries[config.ConfirmFlushBatch-1].Start}})
	g.r.saver.waitConfirmFlushed(1)
	disk16, info16, err := state.ReadBlockLog(g.logPath())
	if err != nil {
		t.Fatal(err)
	}
	if info16.Unconfirmed != 0 || len(disk16) != config.ConfirmFlushBatch {
		t.Fatalf("batch flush incomplete: info=%+v len=%d", info16, len(disk16))
	}

	// (b) ConfirmFlushMaxWait (30s): confirmations arriving every 3s (< 5s quiet delay) still flush at 30s.
	const totalMaxWait = 12
	var waitEntries []model.LogEntry
	var waitState strings.Builder
	waitState.WriteString("version=1\nmode=Off\ncost_off_peak_kwh=12.0\n")
	for i := range totalMaxWait {
		st := t0.Add(-time.Duration(totalMaxWait-i) * 30 * time.Minute).Unix()
		waitEntries = append(waitEntries, model.LogEntry{Start: st, KWh: 1.0, OffPeak: true})
	}
	fmt.Fprintf(&waitState, "cost_last_block=%d\n", waitEntries[len(waitEntries)-1].Start)
	g2 := seededRig(t, waitState.String(), waitEntries)
	g2.clock.Advance(2 * time.Hour)
	g2.start()
	g2.nudge()
	g2.r.saver.waitSwept()

	// Confirm block 0 at t=0, then blocks 1..9 at 3s intervals (reaching t=27s).
	g2.do(model.ConfirmBlocks{Starts: []int64{waitEntries[0].Start}})
	for i := 1; i < 10; i++ {
		g2.clock.Advance(3 * time.Second)
		g2.do(model.ConfirmBlocks{Starts: []int64{waitEntries[i].Start}})
		g2.nudge()
	}
	diskMid, _, err := state.ReadBlockLog(g2.logPath())
	if err != nil {
		t.Fatal(err)
	}
	if diskMid[0].Confirmed != 0 {
		t.Fatalf("flushed before ConfirmFlushMaxWait: %+v", diskMid[0])
	}

	// At t=30s (only 3s since last confirm < 5s ConfirmFlushDelay), max wait triggers flush.
	g2.clock.Advance(3 * time.Second)
	g2.nudge()
	g2.r.saver.waitConfirmFlushed(1)
	diskEnd, infoEnd, err := state.ReadBlockLog(g2.logPath())
	if err != nil {
		t.Fatal(err)
	}
	if infoEnd.Unconfirmed != 2 || diskEnd[9].Confirmed == 0 || diskEnd[10].Confirmed != 0 {
		t.Fatalf("max wait flush wrong: info=%+v disk9=%+v disk10=%+v", infoEnd, diskEnd[9], diskEnd[10])
	}
}

func TestF2_10_ConfirmedRetention3MonthsUnconfirmed6Months(t *testing.T) {
	now := t0
	// All timestamps anchored to UTC now = t0 (2026-06-01T00:00:00Z), ordered chronologically.
	oldConfStart := now.AddDate(0, -4, 0).Truncate(time.Hour)
	oldConfAt := now.AddDate(0, -3, -1).Unix() // confirmed > 3m ago, before any unconfirmed -> DROPPED
	recentUnconf := now.AddDate(0, -2, 0).Truncate(time.Hour)
	recentConfStart := now.AddDate(0, -1, 0).Truncate(time.Hour)
	recentConfAt := now.AddDate(0, -1, 1).Unix() // confirmed < 3m ago -> KEPT

	lateStart := now.AddDate(0, -6, -1).Truncate(time.Hour)
	lateConfAt := now.AddDate(0, -1, 0).Unix() // confirmed recently, but started > 6m ago -> DROPPED

	oldUnconf := now.AddDate(0, -6, -1).Add(30 * time.Minute).Truncate(30 * time.Minute) // > 6m ago -> DROPPED

	entries := []model.LogEntry{
		{Start: lateStart.Unix(), KWh: 1, OffPeak: true, Confirmed: lateConfAt},
		{Start: oldUnconf.Unix(), KWh: 1, OffPeak: true},
		{Start: oldConfStart.Unix(), KWh: 1, OffPeak: true, Confirmed: oldConfAt},
		{Start: recentUnconf.Unix(), KWh: 2, OffPeak: true},
		{Start: recentConfStart.Unix(), KWh: 1.5, OffPeak: true, Confirmed: recentConfAt},
	}
	stateText := "version=1\nmode=Off\ncost_off_peak_kwh=6.5\n"
	g := seededRig(t, stateText, entries)
	before := g.r.Latest().Cost
	g.start()
	g.nudge()
	g.r.saver.waitSwept()
	g.nudge()

	kept, _, err := state.ReadBlockLog(g.logPath())
	if err != nil {
		t.Fatal(err)
	}
	if len(kept) != 2 || kept[0].Start != recentUnconf.Unix() || kept[1].Start != recentConfStart.Unix() {
		t.Fatalf("kept entries after 3m/6m sweep: %+v", kept)
	}
	if s := g.r.Latest(); s.Cost != before || s.UnconfirmedBlocks != 1 ||
		s.NextBackfill.Entry.Start != recentUnconf.Unix() ||
		math.Abs(s.NextBackfill.OffPeakKWh-5.0) > 1e-6 {
		t.Fatalf("post-sweep snapshot = %+v (cost before %+v)", s, before)
	}
	if !strings.Contains(g.logs.String(), "removed 2 entries older than 6 months, 1 confirmed entries older than 3 months") {
		t.Errorf("unexpected sweep log:\n%s", g.logs)
	}

	// Out-of-order confirmed entry (>3m ago) AFTER an unconfirmed kept entry (<6m) must stay across
	// sweeps so startup reconstruction after a restart produces identical cumulative totals.
	unconfEarlier := now.AddDate(0, -5, -15).Truncate(time.Hour)
	confLaterOld := now.AddDate(0, -3, -5).Truncate(time.Hour)
	g2 := seededRig(t, "version=1\nmode=Off\ncost_off_peak_kwh=3.0\n", []model.LogEntry{
		{Start: unconfEarlier.Unix(), KWh: 2.0, OffPeak: true},
		{Start: confLaterOld.Unix(), KWh: 1.0, OffPeak: true, Confirmed: oldConfAt},
	})
	g2.start()
	g2.nudge()
	g2.r.saver.waitSwept()
	g2.nudge()
	kept2, _, err := state.ReadBlockLog(g2.logPath())
	if err != nil || len(kept2) != 2 {
		t.Fatalf("out-of-order sweep dropped later confirmed entry: %+v %v", kept2, err)
	}
	live := g2.r.Latest().NextBackfill
	if err := g2.stop(); err != nil {
		t.Fatal(err)
	}
	g2Restart := newRig(t, "", func(o *Options) { o.StatePath = g2.path })
	reloaded := g2Restart.r.Latest().NextBackfill
	if reloaded.Entry.Start != unconfEarlier.Unix() || math.Abs(reloaded.OffPeakKWh-live.OffPeakKWh) > 1e-6 {
		t.Fatalf("restart shifted cumulative totals: live=%+v reloaded=%+v", live, reloaded)
	}
}

func TestF3_SweepWithPendingConfirmsAndFutureReset(t *testing.T) {
	// Valid past entries (1.0 + 0.5 kWh) + a future entry ahead of wall clock (2.0 kWh).
	past := t0.Add(-24 * time.Hour)
	past2 := t0.Add(-23 * time.Hour)
	future1 := t0.Add(72 * time.Hour)
	entries := []model.LogEntry{
		{Start: past.Unix(), KWh: 1.0, OffPeak: true},
		{Start: past2.Unix(), KWh: 0.5, OffPeak: true},
		{Start: future1.Unix(), KWh: 2.0, OffPeak: true},
	}
	stateText := fmt.Sprintf("version=1\nmode=Off\ncost_off_peak_kwh=3.5\ncost_last_block=%d\n", future1.Unix())
	g := newBackfillRig(t, stateText, entries)

	// Before Run starts, queue holds [past (1.0), past2 (1.5), future1 (3.5)].
	// On first tick, TakeSweep fires -> future1 removed synchronously from s.queue;
	// confirm past -> confirmLog flushes past BEFORE sweep runs so sweep keeps past confirmed.
	g.start()
	g.nudge()
	g.r.saver.waitSwept()
	g.nudge()

	s := g.r.Latest()
	if s.UnconfirmedBlocks != 2 {
		t.Fatalf("after future reset: UnconfirmedBlocks=%d, want 2: %+v", s.UnconfirmedBlocks, s.NextBackfill)
	}
	if math.Abs(s.NextBackfill.OffPeakKWh-1.0) > 1e-6 {
		t.Fatalf("past OffPeakKWh = %v, want 1.0", s.NextBackfill.OffPeakKWh)
	}

	// Confirm past with 5s coalesce delay, immediately trigger a sweep, and verify past is confirmed on disk.
	g.do(model.ConfirmBlocks{Starts: []int64{past.Unix()}})
	g.r.saver.sweep(t0.AddDate(0, -6, 0).Unix(), t0.AddDate(0, -3, 0).Unix(), t0.Add(24*time.Hour).Unix())
	g.r.saver.waitSwept()
	diskEntries, _, err := state.ReadBlockLog(g.logPath())
	if err != nil {
		t.Fatal(err)
	}
	if len(diskEntries) != 2 || diskEntries[0].Confirmed == 0 || diskEntries[1].Confirmed != 0 {
		t.Fatalf("diskEntries after pre-sweep confirm flush = %+v", diskEntries)
	}
}

func TestF3_NeverAffectsCharging(t *testing.T) {
	b1 := model.LogEntry{Start: t0.Unix(), KWh: 1.0, OffPeak: true}
	stateText := fmt.Sprintf("version=1\nmode=Off\ncost_off_peak_kwh=1.0\ncost_last_block=%d\n", b1.Start)
	g := seededRig(t, stateText, []model.LogEntry{b1})
	g.charging()
	pollsBefore := len(g.board.polls())
	dutyBefore := g.board.lastDuty()

	g.do(model.ConfirmBlocks{Starts: []int64{b1.Start}})
	if g.board.lastDuty() != dutyBefore || !g.r.Latest().Applied || len(g.board.polls()) <= pollsBefore {
		t.Fatalf("confirm disturbed charging: duty=%#x (was %#x), applied=%v",
			g.board.lastDuty(), dutyBefore, g.r.Latest().Applied)
	}
}

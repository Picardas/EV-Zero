// SPDX-License-Identifier: MIT

package mock

import (
	"bytes"
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/Picardas/ev-zero/internal/backend"
	"github.com/Picardas/ev-zero/internal/eoproto"
	"github.com/Picardas/ev-zero/internal/logx"
)

func discover(t *testing.T, b *Board) string {
	t.Helper()
	line, err := b.Exchange(context.Background(), "discover", eoproto.Discover(), func(l []byte) error {
		_, err := eoproto.ParseDiscover(l)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	addr, _ := eoproto.ParseDiscover(line)
	return addr
}

func poll(t *testing.T, b *Board, duty uint16) eoproto.Record {
	t.Helper()
	req, err := eoproto.Poll(Addr, duty)
	if err != nil {
		t.Fatal(err)
	}
	line, err := b.Exchange(context.Background(), "poll", req, func(l []byte) error {
		_, err := eoproto.ParsePoll(l)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	r, _ := eoproto.ParsePoll(line)
	return r
}

func states(t *testing.T, b *Board, duty uint16, n int) []uint8 {
	var out []uint8
	for range n {
		out = append(out, poll(t, b, duty).ChargerState)
	}
	return out
}

func TestIdleRecord(t *testing.T) {
	b := New()
	if addr := discover(t, b); addr != Addr {
		t.Fatalf("addr = %q", addr)
	}
	r := poll(t, b, 0)
	if r.Len != 76 || r.ChargerState != 6 || r.ChargeDuty != 0x3E8 || r.HubDutyLimit != 0 ||
		r.FirmwareVersion != 0x53 || r.MaxCurrentRaw != 0x215 || r.WatchdogTime != 0xA60 || r.P1x10 != 0 || r.FrequencyHz != 50 {
		t.Errorf("idle record = %+v", r)
	}
	if v := eoproto.Voltage(r.LiveVoltageRaw, 77.8); v < 240 || v > 242 {
		t.Errorf("voltage = %.1f", v)
	}
}

func TestChargeSequence(t *testing.T) {
	b := New()
	b.Scenario("plug")
	if got := states(t, b, 0x215, 3); string(got) != string([]uint8{7, 8, 8}) {
		t.Errorf("plug: %v", got)
	}
	b.Scenario("charge")
	if got := states(t, b, 0, 3); string(got) != string([]uint8{9, 10, 10}) {
		t.Errorf("charge at duty 0: %v", got)
	}
	if got := states(t, b, 0x215, 2); string(got) != string([]uint8{11, 12}) {
		t.Errorf("charge at 0x215: %v", got)
	}
	r := poll(t, b, 0x215)
	if r.ChargerState != 12 || r.ChargeDuty != 0x215 || r.HubDutyLimit != 0x215 || r.P1x10 != 318 {
		t.Errorf("charging record = %+v", r)
	}
	// 16 A offer: current follows the duty.
	if r := poll(t, b, 0x10B); r.P1x10 != 158 || r.HubDutyLimit != 0x10B {
		t.Errorf("16 A: p1=%d hub=%#x", r.P1x10, r.HubDutyLimit)
	}
	// Withdrawing the offer stops charging at once.
	if r := poll(t, b, 0); r.ChargerState != 10 || r.P1x10 != 0 || r.ChargeDuty != 0x3E8 {
		t.Errorf("duty 0: %+v", r)
	}
	poll(t, b, 0x215)
	poll(t, b, 0x215)
	b.Scenario("full")
	if got := states(t, b, 0x215, 2); string(got) != string([]uint8{13, 14}) {
		t.Errorf("full: %v", got)
	}
	b.Scenario("unplug")
	if got := states(t, b, 0x215, 2); string(got) != string([]uint8{5, 6}) {
		t.Errorf("unplug: %v", got)
	}
}

func TestCapAboveMax(t *testing.T) {
	b := New()
	b.Scenario("charge")
	if r := poll(t, b, 0x3E8); r.HubDutyLimit != 0x215 {
		t.Errorf("hub = %#x, want capped 0x215", r.HubDutyLimit)
	}
}

func TestFaultAndClear(t *testing.T) {
	b := New()
	b.Scenario("charge")
	states(t, b, 0x215, 4)
	b.Scenario("fault")
	r := poll(t, b, 0x215)
	if !eoproto.MainsFault(r.ChargerState) || r.P1x10 != 0 {
		t.Errorf("fault: %+v", r)
	}
	if s := poll(t, b, 0).ChargerState; s != 4 {
		t.Errorf("fault state = %d", s)
	}
	b.Scenario("clear")
	if got := states(t, b, 0, 2); string(got) != string([]uint8{9, 10}) {
		t.Errorf("clear: %v", got)
	}
}

func TestOfflineOnline(t *testing.T) {
	var buf bytes.Buffer
	logx.SetOutput(&buf)
	defer logx.SetOutput(os.Stderr)
	b := New()
	b.Scenario("offline")
	req, _ := eoproto.Poll(Addr, 0)
	_, err := b.Exchange(context.Background(), "poll", req, func([]byte) error { return nil })
	if !errors.Is(err, backend.ErrTimeout) || b.ErrorCount() != 3 {
		t.Errorf("offline: err=%v errors=%d", err, b.ErrorCount())
	}
	if !strings.Contains(buf.String(), "RS-485 poll failed: reply timeout after 3 attempts") {
		t.Errorf("log: %q", buf.String())
	}
	b.Scenario("online")
	if discover(t, b) != Addr {
		t.Error("online discover failed")
	}
}

func TestBadRequestsTimeOut(t *testing.T) {
	b := New()
	wrong, _ := eoproto.Poll("0000FFFF", 0)
	good, _ := eoproto.Poll(Addr, 0)
	corrupt := bytes.Clone(good)
	corrupt[len(corrupt)-2] ^= 1
	for _, req := range [][]byte{wrong, corrupt, []byte("+\r"), []byte("garbage\r")} {
		if _, err := b.Exchange(context.Background(), "poll", req, func([]byte) error { return nil }); !errors.Is(err, backend.ErrTimeout) {
			t.Errorf("%q: err = %v", req, err)
		}
	}
	if _, ok := b.LastDuty(); ok {
		t.Error("a bad request must not change the duty")
	}
}

func TestAcceptFailureCounts(t *testing.T) {
	b := New()
	_, err := b.Exchange(context.Background(), "discover", eoproto.Discover(), func([]byte) error { return errors.New("no") })
	if !errors.Is(err, backend.ErrBadReply) || b.ErrorCount() != 3 {
		t.Errorf("err=%v errors=%d", err, b.ErrorCount())
	}
}

func TestFinalDutyLogged(t *testing.T) {
	var buf bytes.Buffer
	logx.SetOutput(&buf)
	defer logx.SetOutput(os.Stderr)
	b := New()
	poll(t, b, 0x215)
	poll(t, b, 0)
	b.Close()
	if !strings.Contains(buf.String(), "ev-zero[INF]: mock board: final duty 0x000\n") {
		t.Errorf("log: %q", buf.String())
	}
	if d, ok := b.LastDuty(); !ok || d != 0 {
		t.Errorf("LastDuty = %#x,%v", d, ok)
	}
}

func TestUnknownScenario(t *testing.T) {
	if err := New().Scenario("explode"); err == nil || !strings.Contains(err.Error(), "plug, unplug") {
		t.Errorf("err = %v", err)
	}
}

func TestConcurrentScenarios(t *testing.T) {
	b := New()
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for j := range 50 {
				_ = b.Scenario(Scenarios[(i+j)%len(Scenarios)])
			}
		}()
		go func() {
			defer wg.Done()
			req, _ := eoproto.Poll(Addr, 0x215)
			for range 50 {
				_, _ = b.Exchange(context.Background(), "poll", req, func([]byte) error { return nil })
				_ = b.State()
			}
		}()
	}
	wg.Wait()
}

// SPDX-License-Identifier: MIT

package hw

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Picardas/ev-zero/internal/backend"
	"github.com/Picardas/ev-zero/internal/config"
	"github.com/Picardas/ev-zero/internal/logx"
)

type logLine struct {
	level logx.Level
	msg   string
}

func newTest(chip *fakeChip) (*Transport, *fakeClock, *fakeLine, *[]logLine) {
	clk := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	line := &fakeLine{}
	tr := newTransport(chip, line, clk)
	var logs []logLine
	tr.logf = func(l logx.Level, format string, a ...any) {
		if l == logx.Debug {
			return // per-attempt diagnostics; the tests check the WRN summary lines
		}
		logs = append(logs, logLine{l, fmt.Sprintf(format, a...)})
	}
	return tr, clk, line, &logs
}

func hexs(bs [][]byte) []string {
	out := make([]string, len(bs))
	for i, b := range bs {
		out[i] = fmt.Sprintf("% X", b)
	}
	return out
}

func acceptAll([]byte) error { return nil }

// TestInitSequence checks the exact SPI bytes of SPEC §6.2 and the reset pulse of §6.1.
func TestInitSequence(t *testing.T) {
	chip := &fakeChip{}
	tr, clk, line, _ := newTest(chip)
	start := clk.Now()
	if err := tr.reset(); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"18 80", "00 01", "08 00", "18 BF", "10 00", "18 03",
		"38 55", "B8 00", "38 AA", "B8 00",
		"10 07", "A8 00", "78 30",
	}
	if got := hexs(chip.transfers); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("init transfers\n got %v\nwant %v", got, want)
	}
	if fmt.Sprint(line.levels) != "[false true]" {
		t.Errorf("reset line levels = %v, want [false true]", line.levels)
	}
	if d := clk.Now().Sub(start); d != config.ResetLow+config.ResetSettle {
		t.Errorf("reset took %v", d)
	}
	if chip.dll != 1 || chip.dlh != 0 || chip.lcr != 0x03 || chip.efr != 0 || chip.efcr != 0x30 {
		t.Errorf("registers: dll=%#x dlh=%#x lcr=%#x efr=%#x efcr=%#x", chip.dll, chip.dlh, chip.lcr, chip.efr, chip.efcr)
	}
}

func TestInitScratchpadFailure(t *testing.T) {
	for _, stuck := range []byte{0x00, 0xFF} {
		chip := &fakeChip{sprStuck: &stuck}
		tr, _, _, _ := newTest(chip)
		err := tr.reset()
		want := fmt.Sprintf("SPI bridge chip not responding (SPR=0x%02X)", stuck)
		if err == nil || err.Error() != want {
			t.Errorf("stuck %#x: err = %v, want %q", stuck, err, want)
		}
	}
}

func TestInitSPIError(t *testing.T) {
	tr, _, _, _ := newTest(&fakeChip{failAll: true})
	if err := tr.reset(); err == nil {
		t.Fatal("expected error")
	}
}

const pollReq = "+00000ABCD000B5\r"

// reply returns a board reply line followed by CR, split into the given chunk sizes.
func split(s string, sizes ...int) [][]byte {
	var out [][]byte
	for _, n := range sizes {
		out = append(out, []byte(s[:n]))
		s = s[n:]
	}
	if s != "" {
		out = append(out, []byte(s))
	}
	return out
}

var record76 = "!" + strings.Repeat("0", 76) + "C1"

func TestExchangeSplitReply(t *testing.T) {
	chip := &fakeChip{}
	chip.respond = func(frame []byte) [][]byte {
		// A stray leading CR, the reply in three FIFO reads, and trailing junk after the CR
		// in the same chunk, which must be discarded.
		return split("\r"+record76+"\rJUNK", 1, 20, 40)
	}
	tr, _, _, logs := newTest(chip)
	chip.transfers = nil
	line, err := tr.Exchange(context.Background(), "poll", []byte(pollReq), acceptAll)
	if err != nil {
		t.Fatal(err)
	}
	if string(line) != record76 {
		t.Errorf("line = %q", line)
	}
	if tr.ErrorCount() != 0 || len(*logs) != 0 {
		t.Errorf("errors=%d logs=%v", tr.ErrorCount(), *logs)
	}
	got := hexs(chip.transfers)
	if got[0] != "10 07" || !strings.HasPrefix(got[1], "A8") {
		t.Errorf("attempt must start with FCR flush and LSR read: %v", got[:2])
	}
	if want := fmt.Sprintf("% X", append([]byte{0x00}, pollReq...)); got[2] != want {
		t.Errorf("THR burst = %s, want %s", got[2], want)
	}
	if !strings.HasPrefix(got[3], "C8") {
		t.Errorf("expected RXLVL read, got %s", got[3])
	}
	if len(chip.frames) != 1 || string(chip.frames[0]) != pollReq {
		t.Errorf("frames on the wire: %q", chip.frames)
	}
}

func TestExchangeTimeout(t *testing.T) {
	chip := &fakeChip{}
	tr, clk, _, logs := newTest(chip)
	start := clk.Now()
	_, err := tr.Exchange(context.Background(), "discover", []byte("+15C\r"), acceptAll)
	if !errors.Is(err, backend.ErrTimeout) {
		t.Fatalf("err = %v, want ErrTimeout", err)
	}
	if tr.ErrorCount() != 3 || len(chip.frames) != 3 {
		t.Errorf("errors=%d frames=%d, want 3 and 3", tr.ErrorCount(), len(chip.frames))
	}
	want := 3*config.ReplyTimeout + 2*config.AttemptGap
	if d := clk.Now().Sub(start); d < want || d > want+10*time.Millisecond {
		t.Errorf("elapsed %v, want about %v", d, want)
	}
	wantLog := "RS-485 discover failed: reply timeout after 3 attempts (LSR=0x60)"
	if len(*logs) != 1 || (*logs)[0].msg != wantLog || (*logs)[0].level != logx.Warn {
		t.Errorf("logs = %v, want %q", *logs, wantLog)
	}
}

func TestExchangeOverrunThenSuccess(t *testing.T) {
	chip := &fakeChip{}
	n := 0
	chip.respond = func([]byte) [][]byte {
		n++
		if n == 1 {
			return [][]byte{[]byte(record76 + "\r")} // 80 bytes arriving at once overflow the FIFO
		}
		return split(record76+"\r", 30, 30)
	}
	tr, _, _, logs := newTest(chip)
	line, err := tr.Exchange(context.Background(), "poll", []byte(pollReq), acceptAll)
	if err != nil || string(line) != record76 {
		t.Fatalf("line=%q err=%v", line, err)
	}
	if tr.ErrorCount() != 1 || len(*logs) != 0 {
		t.Errorf("errors=%d logs=%v, want 1 and none", tr.ErrorCount(), *logs)
	}
}

func TestExchangeOverrunAllAttempts(t *testing.T) {
	chip := &fakeChip{respond: func([]byte) [][]byte { return [][]byte{[]byte(record76 + "\r")} }}
	tr, _, _, logs := newTest(chip)
	_, err := tr.Exchange(context.Background(), "poll", []byte(pollReq), acceptAll)
	if !errors.Is(err, backend.ErrOverrun) {
		t.Fatalf("err = %v", err)
	}
	if want := "RS-485 poll failed: FIFO overrun (LSR=0x62)"; len(*logs) != 1 || (*logs)[0].msg != want {
		t.Errorf("logs = %v, want %q", *logs, want)
	}
}

func TestExchangeBadReply(t *testing.T) {
	bad := "!\x01garbage\xff"
	chip := &fakeChip{respond: func([]byte) [][]byte { return [][]byte{[]byte(bad + "\r")} }}
	tr, _, _, logs := newTest(chip)
	errBad := errors.New("checksum mismatch")
	_, err := tr.Exchange(context.Background(), "poll", []byte(pollReq), func([]byte) error { return errBad })
	if !errors.Is(err, backend.ErrBadReply) || !errors.Is(err, errBad) {
		t.Fatalf("err = %v", err)
	}
	if tr.ErrorCount() != 3 {
		t.Errorf("errors = %d", tr.ErrorCount())
	}
	want := `RS-485 poll failed: bad/checksum reply (len=10): !\x01garbage\xFF`
	if len(*logs) != 1 || (*logs)[0].msg != want {
		t.Errorf("logs = %v, want %q", *logs, want)
	}
}

func TestExchangeTooLong(t *testing.T) {
	long := strings.Repeat("A", 200) + "\r"
	chip := &fakeChip{respond: func([]byte) [][]byte { return split(long, 60, 60, 60) }}
	tr, _, _, logs := newTest(chip)
	_, err := tr.Exchange(context.Background(), "poll", []byte(pollReq), acceptAll)
	if !errors.Is(err, backend.ErrBus) {
		t.Fatalf("err = %v", err)
	}
	if want := "RS-485 poll failed: bus/buffer error (-4, LSR=0x60)"; len(*logs) != 1 || (*logs)[0].msg != want {
		t.Errorf("logs = %v, want %q", *logs, want)
	}
}

func TestExchangeRXLevelTooHigh(t *testing.T) {
	chip := &fakeChip{rxlvlBug: 65}
	tr, _, _, logs := newTest(chip)
	_, err := tr.Exchange(context.Background(), "poll", []byte(pollReq), acceptAll)
	if !errors.Is(err, backend.ErrBus) {
		t.Fatalf("err = %v", err)
	}
	if want := "RS-485 poll failed: bus/buffer error (-3, LSR=0x60)"; len(*logs) != 1 || (*logs)[0].msg != want {
		t.Errorf("logs = %v", *logs)
	}
}

func TestExchangeFrameChecks(t *testing.T) {
	tr, _, _, logs := newTest(&fakeChip{})
	for _, req := range []string{"", "+15C", "+" + strings.Repeat("0", 63) + "\r"} {
		if _, err := tr.Exchange(context.Background(), "poll", []byte(req), acceptAll); !errors.Is(err, backend.ErrBus) {
			t.Errorf("%q: err = %v", req, err)
		}
	}
	if tr.ErrorCount() != 0 || len(*logs) != 3 {
		t.Errorf("errors=%d logs=%d", tr.ErrorCount(), len(*logs))
	}
	// 63 bytes plus CR is exactly the FIFO size and is allowed.
	chip := &fakeChip{respond: func([]byte) [][]byte { return [][]byte{[]byte("?OK\r")} }}
	tr, _, _, _ = newTest(chip)
	if _, err := tr.Exchange(context.Background(), "poll", []byte(strings.Repeat("0", 63)+"\r"), acceptAll); err != nil {
		t.Errorf("64-byte frame: %v", err)
	}
}

func TestExchangeCancelledStillAttemptsOnce(t *testing.T) {
	chip := &fakeChip{}
	tr, _, _, _ := newTest(chip)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := tr.Exchange(ctx, "poll", []byte(pollReq), acceptAll); err == nil {
		t.Fatal("expected timeout")
	}
	if len(chip.frames) != 1 || tr.ErrorCount() != 1 {
		t.Errorf("frames=%d errors=%d, want 1 and 1", len(chip.frames), tr.ErrorCount())
	}
}

func TestExchangeAcceptRetry(t *testing.T) {
	chip := &fakeChip{respond: func([]byte) [][]byte { return [][]byte{[]byte(record76 + "\r")[:40], []byte(record76 + "\r")[40:]} }}
	tr, _, _, _ := newTest(chip)
	calls := 0
	line, err := tr.Exchange(context.Background(), "poll", []byte(pollReq), func(l []byte) error {
		calls++
		if calls < 3 {
			return errors.New("nope")
		}
		return nil
	})
	if err != nil || !bytes.Equal(line, []byte(record76)) || tr.ErrorCount() != 2 {
		t.Errorf("line=%q err=%v errors=%d", line, err, tr.ErrorCount())
	}
}

func TestEscape(t *testing.T) {
	if got := escape([]byte("a\r\n ~\x7f\x00Z")); got != `a\x0D\x0A ~\x7F\x00Z` {
		t.Errorf("escape = %q", got)
	}
}

func TestCheckDevices(t *testing.T) {
	ok := Options{SPIDev: config.DefaultSPIDev, GPIOChip: config.DefaultGPIOChip, Pin: config.DefaultResetPin}
	if err := CheckDevices(ok); err != nil {
		t.Error(err)
	}
	for _, o := range []Options{
		{SPIDev: "/dev/spidev0.1", Pin: 16},
		{SPIDev: config.DefaultSPIDev, Pin: 17},
		{SPIDev: config.DefaultSPIDev, Pin: 20},
		{SPIDev: config.DefaultSPIDev, Pin: 22},
		{SPIDev: config.DefaultSPIDev, Pin: -1},
	} {
		if CheckDevices(o) == nil {
			t.Errorf("%+v accepted", o)
		}
	}
}

func TestAddr(t *testing.T) {
	for _, c := range []struct {
		reg  byte
		read bool
		want byte
	}{{regLCR, false, 0x18}, {regSPR, true, 0xB8}, {regLSR, true, 0xA8}, {regRXLVL, true, 0xC8}, {regEFCR, false, 0x78}, {regRHR, true, 0x80}} {
		if got := addr(c.reg, c.read); got != c.want {
			t.Errorf("addr(%#x,%v) = %#x, want %#x", c.reg, c.read, got, c.want)
		}
	}
}

func TestAttemptBusyPollsOnceReplyStarts(t *testing.T) {
	// A reply split into many small chunks with empty RXLVL reads in between must not sleep
	// between chunks (that is what overruns the FIFO on a loaded Pi Zero).
	reply := "?0000ABCD09\r"
	chip := &fakeChip{respond: func([]byte) [][]byte { return split(reply, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1) }, emptyBetween: 3}
	tr, clk, _, _ := newTest(chip)
	start := clk.t
	line, err := tr.Exchange(context.Background(), "discover", []byte("+15C\r"), acceptAll)
	if err != nil || string(line) != "?0000ABCD09" {
		t.Fatalf("line=%q err=%v", line, err)
	}
	if slept := clk.t.Sub(start); slept > 5*time.Millisecond {
		t.Errorf("slept %v while the reply was arriving; want busy polling", slept)
	}
}

// TestDiscoverReplyTimeLogged: a successful discover logs how long the board took to answer, as a
// warning when it is close to the reply timeout; polls log nothing (SPEC §6.3).
func TestDiscoverReplyTimeLogged(t *testing.T) {
	for _, tc := range []struct {
		name  string
		op    string
		empty int // RXLVL reads that find nothing, 1 ms (config.RXPoll) apart
		level logx.Level
		minMS int64
	}{
		{"fast discover", "discover", 120, logx.Info, 120},
		{"slow discover", "discover", 800, logx.Warn, 750},
		{"poll is not logged", "poll", 800, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reply := "?0000ABCD09\r"
			chip := &fakeChip{respond: func([]byte) [][]byte { return split(reply, len(reply)) }, emptyBetween: tc.empty}
			tr, _, _, logs := newTest(chip)
			if _, err := tr.Exchange(context.Background(), tc.op, []byte("+15C\r"), acceptAll); err != nil {
				t.Fatal(err)
			}
			if tc.op != "discover" {
				if len(*logs) != 0 {
					t.Fatalf("logs = %v", *logs)
				}
				return
			}
			if len(*logs) != 1 || (*logs)[0].level != tc.level {
				t.Fatalf("logs = %v, want one at level %v", *logs, tc.level)
			}
			var ms int64
			var attempt int
			if _, err := fmt.Sscanf((*logs)[0].msg, "RS-485 discover answered in %d ms (attempt %d)", &ms, &attempt); err != nil {
				t.Fatalf("log %q: %v", (*logs)[0].msg, err)
			}
			if ms < tc.minMS || ms > int64(tc.empty)+10 || attempt != 1 {
				t.Errorf("logged %d ms, attempt %d; want about %d ms, attempt 1", ms, attempt, tc.empty)
			}
			if tc.level == logx.Warn && !strings.Contains((*logs)[0].msg, "close to the 1000 ms reply timeout") {
				t.Errorf("warning lacks the timeout: %q", (*logs)[0].msg)
			}
		})
	}
}

// SPDX-License-Identifier: MIT

// Package hw is the real backend: spidev, the GPIO chardev v2 uAPI and the SC16IS7xx
// SPI-to-UART bridge that drives the EO controller board's RS-485 link (SPEC §6).
//
// The register-level logic (bridge.go) talks to small interfaces so that it can be tested
// against an emulated SC16IS7xx; the Linux device code lives in the _linux.go files.
package hw

import (
	"context"
	"errors"
	"fmt"
	"io"
	"runtime"
	"sync/atomic"
	"time"

	"github.com/Picardas/ev-zero/internal/backend"
	"github.com/Picardas/ev-zero/internal/config"
	"github.com/Picardas/ev-zero/internal/logx"
)

// Options selects the devices (CLI --spi, --gpio, --pin).
type Options struct {
	SPIDev   string
	GPIOChip string
	Pin      int
}

// resetLine is the SC16IS7xx active-low RESET output (GPIO16).
type resetLine interface {
	Set(high bool) error
}

// clock is injected so that transaction timing can be tested without real sleeps.
type clock interface {
	Now() time.Time
	Sleep(time.Duration)
}

type realClock struct{}

func (realClock) Now() time.Time        { return time.Now() }
func (realClock) Sleep(d time.Duration) { time.Sleep(d) }

// Transport implements backend.Transport on the SC16IS7xx bridge. It must be used from one
// goroutine at a time; the controller Runner is its only user (SPEC §3.1).
type Transport struct {
	spi     spiDev
	line    resetLine
	clk     clock
	closers []io.Closer
	errors  atomic.Uint64
	// logf emits the final failure line; tests replace it to capture output.
	logf func(level logx.Level, format string, a ...any)
}

var _ backend.Transport = (*Transport)(nil)

// Forbidden devices belong to the ADE78xx CT front end and must never be touched (SPEC §6.1 step 6).
var (
	forbiddenPins = map[int]bool{17: true, 20: true, 22: true}
	forbiddenSPI  = "/dev/spidev0.1"
)

// CheckDevices rejects device choices that would touch the CT front end (SPEC §6.1 step 6).
func CheckDevices(opt Options) error {
	if opt.SPIDev == forbiddenSPI {
		return fmt.Errorf("refusing %s: it belongs to the CT front end", forbiddenSPI)
	}
	if forbiddenPins[opt.Pin] {
		return fmt.Errorf("refusing GPIO %d: it belongs to the CT front end", opt.Pin)
	}
	if opt.Pin < 0 || opt.Pin > 63 {
		return fmt.Errorf("invalid GPIO line %d", opt.Pin)
	}
	return nil
}

func newTransport(spi spiDev, line resetLine, clk clock, closers ...io.Closer) *Transport {
	return &Transport{spi: spi, line: line, clk: clk, closers: closers, logf: logx.Limitedf}
}

// reset pulses RESET low for 1 ms, waits 5 ms and runs the init table (SPEC §6.1 step 5, §6.2).
func (t *Transport) reset() error {
	if err := t.line.Set(false); err != nil {
		return fmt.Errorf("bridge reset: %w", err)
	}
	t.clk.Sleep(config.ResetLow)
	if err := t.line.Set(true); err != nil {
		return fmt.Errorf("bridge reset: %w", err)
	}
	t.clk.Sleep(config.ResetSettle)
	return bridge{t.spi}.init()
}

// Reset implements backend.Transport.
func (t *Transport) Reset(ctx context.Context) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	return t.reset()
}

// ErrorCount implements backend.Transport.
func (t *Transport) ErrorCount() uint64 { return t.errors.Load() }

// Close implements backend.Transport. Closing the spidev fd releases the flock.
func (t *Transport) Close() error {
	var errs []error
	for i := len(t.closers) - 1; i >= 0; i-- {
		errs = append(errs, t.closers[i].Close())
	}
	t.closers = nil
	return errors.Join(errs...)
}

// Exchange implements backend.Transport (SPEC §6.3).
//
// The first attempt is always made, even if ctx is already cancelled, so that the shutdown
// duty-0 poll is never skipped; ctx only cuts the retries short.
func (t *Transport) Exchange(ctx context.Context, op string, req []byte, accept func(line []byte) error) ([]byte, error) {
	if n := len(req); n == 0 || req[n-1] != '\r' || n > config.FIFOSize {
		// A malformed frame is a caller bug; retrying cannot help, so fail without counting.
		err := &attemptError{kind: backend.ErrBus, code: codeTooLong, cause: fmt.Errorf("invalid request frame (len=%d)", n)}
		t.logf(logx.Warn, "RS-485 %s failed: bus/buffer error (%d, LSR=0x%02X)", op, err.code, err.lsr)
		return nil, fmt.Errorf("RS-485 %s: %w", op, err)
	}

	// The 1 ms RXLVL polling must not migrate between OS threads mid-reply (SPEC §3.1, R5).
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	var last *attemptError
	n := 0
	for n < config.Attempts {
		if n > 0 {
			if ctx.Err() != nil {
				break
			}
			t.clk.Sleep(config.AttemptGap)
		}
		n++
		start := t.clk.Now()
		line, err := t.attempt(req)
		if err == nil {
			aerr := accept(line)
			if aerr == nil {
				if op == "discover" {
					t.logDiscover(t.clk.Now().Sub(start), n)
				}
				return line, nil
			}
			err = &attemptError{kind: backend.ErrBadReply, line: line, cause: aerr}
		}
		t.errors.Add(1)
		last = err.(*attemptError)
		t.logf(logx.Debug, "RS-485 %s attempt %d failed: %v", op, n, last)
	}
	t.logFailure(op, n, last)
	return nil, fmt.Errorf("RS-485 %s failed after %d attempts: %w", op, n, last)
}

// logDiscover records how long the board took to answer discovery (SPEC §6.3). The original EO
// software waited up to 3.6 s for this reply, but each EV-Zero attempt times out after
// config.ReplyTimeout, so an answer close to that is a warning. Discovery runs only when the board
// is (re)connected, so this logs rarely.
func (t *Transport) logDiscover(d time.Duration, attempt int) {
	ms := d.Milliseconds()
	if d >= config.DiscoverSlowWarn {
		t.logf(logx.Warn, "RS-485 discover answered in %d ms (attempt %d), close to the %d ms reply timeout",
			ms, attempt, config.ReplyTimeout.Milliseconds())
		return
	}
	t.logf(logx.Info, "RS-485 discover answered in %d ms (attempt %d)", ms, attempt)
}

// logFailure writes the final failure line, naming the last error (SPEC §6.3). Each kind has
// its own call site, so the rate limit (SPEC §11) applies per kind.
func (t *Transport) logFailure(op string, attempts int, e *attemptError) {
	switch e.kind {
	case backend.ErrTimeout:
		t.logf(logx.Warn, "RS-485 %s failed: reply timeout after %d attempts (LSR=0x%02X)", op, attempts, e.lsr)
	case backend.ErrOverrun:
		t.logf(logx.Warn, "RS-485 %s failed: FIFO overrun (LSR=0x%02X)", op, e.lsr)
	case backend.ErrBus:
		t.logf(logx.Warn, "RS-485 %s failed: bus/buffer error (%d, LSR=0x%02X)", op, e.code, e.lsr)
	default:
		t.logf(logx.Warn, "RS-485 %s failed: bad/checksum reply (len=%d): %s", op, len(e.line), escape(e.line))
	}
}

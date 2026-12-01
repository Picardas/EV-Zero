// SPDX-License-Identifier: MIT

package hw

import (
	"fmt"
	"time"

	"github.com/Picardas/ev-zero/internal/backend"
	"github.com/Picardas/ev-zero/internal/config"
)

// SC16IS7xx channel-A registers (SPEC §6.1–6.3).
const (
	regRHR   = 0x00 // RHR (read) / THR (write); DLL when LCR[7] = 1
	regDLH   = 0x01 // DLH when LCR[7] = 1
	regFCR   = 0x02 // FCR (write); EFR when LCR = 0xBF
	regLCR   = 0x03
	regLSR   = 0x05
	regSPR   = 0x07
	regRXLVL = 0x09
	regEFCR  = 0x0F

	regTHR = regRHR
	regDLL = regRHR
	regEFR = regFCR

	addrRead = 0x80
	channel  = 0 // channel A

	lsrOverrun = 0x02
	fcrFlush   = 0x07 // FIFO enable, reset RX and TX
)

// Bus/buffer error codes reported in the final RS-485 error log line (SPEC §6.3).
const (
	codeRXLevel  = -3 // RXLVL above the FIFO size
	codeTooLong  = -4 // reply longer than config.MaxReplyChars
	codeSPIError = -5 // spidev ioctl failed
)

// spiDev is one full-duplex SPI device. Transfer clocks buf out and replaces it in place with
// the bytes clocked in, as a single SPI_IOC_MESSAGE(1) with tx_buf == rx_buf.
type spiDev interface {
	Transfer(buf []byte) error
}

// addr returns the register address byte: R(0x80) | reg<<3 | ch<<1 (SPEC §6.1 step 3).
func addr(reg byte, read bool) byte {
	a := reg<<3 | channel<<1
	if read {
		a |= addrRead
	}
	return a
}

// bridge performs register-level access to the SC16IS7xx.
type bridge struct{ spi spiDev }

func (b bridge) write(reg, val byte) error {
	return b.spi.Transfer([]byte{addr(reg, false), val})
}

func (b bridge) read(reg byte) (byte, error) {
	buf := []byte{addr(reg, true), 0}
	if err := b.spi.Transfer(buf); err != nil {
		return 0, err
	}
	return buf[1], nil
}

// init runs the exact SC16IS7xx init table (SPEC §6.2).
func (b bridge) init() error {
	for _, w := range [...][2]byte{
		{regLCR, 0x80}, // divisor latch enable
		{regDLL, 0x01}, // divisor 1: proven on real hardware; the crystal is unconfirmed (SPEC R6)
		{regDLH, 0x00},
		{regLCR, 0xBF}, // enhanced register access
		{regEFR, 0x00},
		{regLCR, 0x03}, // 8N1
	} {
		if err := b.write(w[0], w[1]); err != nil {
			return fmt.Errorf("SC16IS7xx init: %w", err)
		}
	}
	// Scratchpad liveness check: a missing or unpowered chip reads back 0x00 or 0xFF.
	for _, v := range [...]byte{0x55, 0xAA} {
		if err := b.write(regSPR, v); err != nil {
			return fmt.Errorf("SC16IS7xx init: %w", err)
		}
		got, err := b.read(regSPR)
		if err != nil {
			return fmt.Errorf("SC16IS7xx init: %w", err)
		}
		if got != v {
			return fmt.Errorf("SPI bridge chip not responding (SPR=0x%02X)", got)
		}
	}
	if err := b.write(regFCR, fcrFlush); err != nil {
		return fmt.Errorf("SC16IS7xx init: %w", err)
	}
	if _, err := b.read(regLSR); err != nil { // clears stale line status
		return fmt.Errorf("SC16IS7xx init: %w", err)
	}
	// EFCR 0x30: RTSCON|RTSINVER, automatic RS-485 driver direction from RTS.
	if err := b.write(regEFCR, 0x30); err != nil {
		return fmt.Errorf("SC16IS7xx init: %w", err)
	}
	return nil
}

// attemptError describes one failed transaction attempt.
type attemptError struct {
	kind  error // backend.ErrTimeout, ErrOverrun, ErrBus or ErrBadReply
	code  int   // bus/buffer error code
	lsr   byte  // last LSR value read
	line  []byte
	cause error
}

func (e *attemptError) Error() string {
	switch e.kind {
	case backend.ErrBus:
		if e.cause != nil {
			return fmt.Sprintf("%v (%d, LSR=0x%02X): %v", e.kind, e.code, e.lsr, e.cause)
		}
		return fmt.Sprintf("%v (%d, LSR=0x%02X)", e.kind, e.code, e.lsr)
	case backend.ErrBadReply:
		return fmt.Sprintf("%v (len=%d): %s: %v", e.kind, len(e.line), escape(e.line), e.cause)
	default:
		return fmt.Sprintf("%v (LSR=0x%02X)", e.kind, e.lsr)
	}
}

func (e *attemptError) Unwrap() []error {
	if e.cause != nil {
		return []error{e.kind, e.cause}
	}
	return []error{e.kind}
}

// attempt performs one request/reply exchange (SPEC §6.3 steps 2–5). req includes the trailing
// CR. The returned line has the CR stripped.
func (t *Transport) attempt(req []byte) ([]byte, error) {
	b := bridge{t.spi}
	busErr := func(code int, lsr byte, err error) error {
		return &attemptError{kind: backend.ErrBus, code: code, lsr: lsr, cause: err}
	}
	if err := b.write(regFCR, fcrFlush); err != nil {
		return nil, busErr(codeSPIError, 0, err)
	}
	lsr, err := b.read(regLSR)
	if err != nil {
		return nil, busErr(codeSPIError, 0, err)
	}
	thr := make([]byte, 1+len(req))
	thr[0] = addr(regTHR, false)
	copy(thr[1:], req)
	if err := t.spi.Transfer(thr); err != nil {
		return nil, busErr(codeSPIError, lsr, err)
	}

	line := make([]byte, 0, config.MaxReplyChars)
	rx := make([]byte, 1+config.FIFOSize)
	deadline := t.clk.Now().Add(config.ReplyTimeout)
	var lastData time.Time // zero until the first reply byte arrives
	spins := 0
	for t.clk.Now().Before(deadline) {
		n, err := b.read(regRXLVL)
		if err != nil {
			return nil, busErr(codeSPIError, lsr, err)
		}
		if n == 0 {
			// Sleep while waiting for the reply to start; busy-poll once it is arriving.
			if lastData.IsZero() || spins >= config.RXBusySpins || t.clk.Now().Sub(lastData) > config.RXBusyWindow {
				t.clk.Sleep(config.RXPoll)
			} else {
				spins++
			}
			continue
		}
		lastData, spins = t.clk.Now(), 0
		if int(n) > config.FIFOSize {
			return nil, busErr(codeRXLevel, lsr, nil)
		}
		buf := rx[:1+int(n)]
		clear(buf)
		buf[0] = addr(regRHR, true)
		if err := t.spi.Transfer(buf); err != nil {
			return nil, busErr(codeSPIError, lsr, err)
		}
		if lsr, err = b.read(regLSR); err != nil {
			return nil, busErr(codeSPIError, lsr, err)
		}
		if lsr&lsrOverrun != 0 {
			return nil, &attemptError{kind: backend.ErrOverrun, lsr: lsr}
		}
		for _, c := range buf[1:] {
			if c == '\r' {
				if len(line) == 0 {
					continue // leading CR from the previous frame's tail
				}
				return line, nil // one request, one reply: anything after the CR is stale
			}
			if len(line) == config.MaxReplyChars {
				return nil, busErr(codeTooLong, lsr, nil)
			}
			line = append(line, c)
		}
	}
	return nil, &attemptError{kind: backend.ErrTimeout, lsr: lsr}
}

// escape renders b for a log line: 0x20–0x7E as-is, anything else as \xHH (SPEC §6.3).
func escape(b []byte) string {
	out := make([]byte, 0, len(b))
	for _, c := range b {
		if c >= 0x20 && c <= 0x7E {
			out = append(out, c)
		} else {
			out = fmt.Appendf(out, `\x%02X`, c)
		}
	}
	return string(out)
}

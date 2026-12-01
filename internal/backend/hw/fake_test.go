// SPDX-License-Identifier: MIT

package hw

import (
	"bytes"
	"errors"
	"time"
)

// fakeClock advances only when Sleep is called.
type fakeClock struct{ t time.Time }

func (c *fakeClock) Now() time.Time        { return c.t }
func (c *fakeClock) Sleep(d time.Duration) { c.t = c.t.Add(d) }

// fakeLine records reset-line levels.
type fakeLine struct{ levels []bool }

func (l *fakeLine) Set(high bool) error { l.levels = append(l.levels, high); return nil }

// fakeChip emulates the SC16IS7xx channel-A registers used by EV-Zero, plus a board on the
// far side of the RS-485 link.
type fakeChip struct {
	lcr, dll, dlh, efr, spr, efcr byte
	rx                            []byte // RX FIFO
	tx                            []byte // THR bytes since the last CR
	oe                            bool   // overrun flag, cleared by an LSR read
	transfers                     [][]byte

	// respond returns the reply for a complete request frame, as chunks: each RXLVL read
	// moves the next chunk "off the wire" into the RX FIFO.
	respond  func(frame []byte) [][]byte
	pending  [][]byte
	frames   [][]byte
	rxlvlBug byte // if non-zero, RXLVL reports this value
	// emptyBetween makes this many RXLVL reads report 0 before each pending chunk arrives,
	// to model bytes trickling in between polls.
	emptyBetween int
	gap          int
	sprStuck     *byte
	failAll      bool
}

func (f *fakeChip) Transfer(buf []byte) error {
	f.transfers = append(f.transfers, bytes.Clone(buf))
	if f.failAll {
		return errors.New("EIO")
	}
	a := buf[0]
	if (a>>1)&3 != 0 {
		return errors.New("fake: only channel A is wired")
	}
	reg := (a >> 3) & 0x0F
	dlab := f.lcr&0x80 != 0
	if a&0x80 != 0 { // read
		var v byte
		switch {
		case reg == regRHR && !dlab:
			for i := 1; i < len(buf); i++ {
				if len(f.rx) > 0 {
					buf[i], f.rx = f.rx[0], f.rx[1:]
				} else {
					buf[i] = 0
				}
			}
			return nil
		case reg == regLSR:
			v = 0x60 // THR and TX empty
			if len(f.rx) > 0 {
				v |= 0x01
			}
			if f.oe {
				v |= lsrOverrun
				f.oe = false
			}
		case reg == regRXLVL:
			if len(f.pending) > 0 && f.gap < f.emptyBetween && len(f.rx) == 0 {
				f.gap++
			} else if len(f.pending) > 0 {
				f.gap = 0
				f.rx = append(f.rx, f.pending[0]...)
				f.pending = f.pending[1:]
				if len(f.rx) > 64 {
					f.rx, f.oe = f.rx[:64], true
				}
			}
			v = byte(len(f.rx))
			if f.rxlvlBug != 0 {
				v = f.rxlvlBug
			}
		case reg == regSPR:
			v = f.spr
			if f.sprStuck != nil {
				v = *f.sprStuck
			}
		}
		buf[1] = v
		return nil
	}
	v := buf[1]
	switch {
	case reg == regDLL && dlab:
		f.dll = v
	case reg == regDLH && dlab:
		f.dlh = v
	case reg == regTHR:
		for _, c := range buf[1:] {
			f.tx = append(f.tx, c)
			if c == '\r' {
				frame := f.tx
				f.frames = append(f.frames, frame)
				f.tx = nil
				if f.respond != nil {
					f.pending = append(f.pending, f.respond(frame)...)
				}
			}
		}
	case reg == regEFR && f.lcr == 0xBF:
		f.efr = v
	case reg == regFCR:
		if v&0x02 != 0 {
			// By the next attempt the previous reply has long finished arriving, so the
			// flush discards it whole.
			f.rx, f.pending = nil, nil
		}
		if v&0x04 != 0 {
			f.tx = nil
		}
	case reg == regLCR:
		f.lcr = v
	case reg == regSPR:
		f.spr = v
	case reg == regEFCR:
		f.efcr = v
	}
	return nil
}

// SPDX-License-Identifier: MIT

// Package backend defines the transport to the EO controller board (SPEC §6).
package backend

import (
	"context"
	"errors"
)

// Transport errors. Exchange returns the error of the last failed attempt, wrapped.
var (
	ErrTimeout  = errors.New("reply timeout")
	ErrOverrun  = errors.New("FIFO overrun")
	ErrBus      = errors.New("bus/buffer error")
	ErrBadReply = errors.New("bad/checksum reply")
)

// Transport sends one request frame and returns one accepted reply line.
type Transport interface {
	// Exchange sends req (a complete frame including the trailing CR) and returns the reply line
	// (CR stripped) for which accept returns nil. It makes up to config.Attempts attempts,
	// config.AttemptGap apart; a timeout, overrun, bus error or accept error fails an attempt and
	// increments the error counter. op ("discover" or "poll") is used in log messages (SPEC §6.3).
	Exchange(ctx context.Context, op string, req []byte, accept func(line []byte) error) ([]byte, error)
	// Reset pulses the bridge reset line and re-runs the bridge init (SPEC §6.1–6.2).
	Reset(ctx context.Context) error
	// ErrorCount returns the total number of failed attempts since start.
	ErrorCount() uint64
	// Close releases the devices.
	Close() error
}

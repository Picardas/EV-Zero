// SPDX-License-Identifier: MIT

// Package controller owns the charging logic and the hardware (SPEC §3.1, §8). core.go is pure
// logic; Runner is the single goroutine that drives the backend and publishes Snapshots.
package controller

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"time"

	"github.com/Picardas/ev-zero/internal/backend"
	"github.com/Picardas/ev-zero/internal/config"
	"github.com/Picardas/ev-zero/internal/eoproto"
)

// ErrDutyNotConfirmed is wrapped when the board's duty echo fails the check of SPEC §8.3.
// The wrapped message is the spec's "duty NOT confirmed: board reports 0x%03X, sent 0x%03X".
var ErrDutyNotConfirmed = errors.New("duty NOT confirmed")

func discover(ctx context.Context, tr backend.Transport) (string, error) {
	var addr string
	_, err := tr.Exchange(ctx, "discover", eoproto.Discover(), func(line []byte) error {
		a, err := eoproto.ParseDiscover(line)
		addr = a
		return err
	})
	if err != nil {
		return "", err
	}
	return addr, nil
}

func poll(ctx context.Context, tr backend.Transport, addr string, duty uint16) (eoproto.Record, error) {
	frame, err := eoproto.Poll(addr, duty)
	if err != nil {
		return eoproto.Record{}, err
	}
	var rec eoproto.Record
	_, err = tr.Exchange(ctx, "poll", frame, func(line []byte) error {
		r, err := eoproto.ParsePoll(line)
		rec = r
		return err
	})
	if err != nil {
		return eoproto.Record{}, err
	}
	return rec, nil
}

// pollConfirmed polls and applies the echo check, re-polling once after 50 ms (SPEC §8.3).
// On ErrDutyNotConfirmed the returned record is the board's last reply.
func pollConfirmed(ctx context.Context, tr backend.Transport, addr string, duty uint16) (eoproto.Record, error) {
	rec, err := poll(ctx, tr, addr, duty)
	if err != nil || EchoAccepted(duty, rec.HubDutyLimit) {
		return rec, err
	}
	t := time.NewTimer(config.DutyConfirmRetry)
	select {
	case <-ctx.Done():
		t.Stop()
		return eoproto.Record{}, ctx.Err()
	case <-t.C:
	}
	rec, err = poll(ctx, tr, addr, duty)
	if err != nil || EchoAccepted(duty, rec.HubDutyLimit) {
		return rec, err
	}
	return rec, fmt.Errorf("%w: board reports 0x%03X, sent 0x%03X", ErrDutyNotConfirmed, rec.HubDutyLimit, duty)
}

// Probe discovers the board and performs one duty-0 poll (CLI "probe").
func Probe(ctx context.Context, tr backend.Transport) (addr string, rec eoproto.Record, err error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if addr, err = discover(ctx, tr); err != nil {
		return "", eoproto.Record{}, err
	}
	rec, err = poll(ctx, tr, addr, 0)
	return addr, rec, err
}

// StopCharge discovers the board and commands duty 0, returning nil once the board confirms it
// (CLI "stop-charge", ExecStopPost).
func StopCharge(ctx context.Context, tr backend.Transport) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	addr, err := discover(ctx, tr)
	if err != nil {
		return err
	}
	_, err = pollConfirmed(ctx, tr, addr, 0)
	return err
}

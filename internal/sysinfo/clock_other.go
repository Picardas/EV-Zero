// SPDX-License-Identifier: MIT

//go:build !linux

package sysinfo

import (
	"errors"
	"time"
)

// Values of the Linux constants, so ClockSynced compiles everywhere.
const (
	timeError = 5
	staUnsync = 0x40
)

// adjtimex is Linux-only; elsewhere the clock is reported unsynced, so timers never start.
func adjtimex() (int, int64, error) { return 0, 0, errors.New("adjtimex not supported") }

// boottime is Linux-only; elsewhere clock trust falls back to adjtimex, which is never synced.
func boottime() (time.Duration, error) { return 0, errors.New("CLOCK_BOOTTIME not supported") }

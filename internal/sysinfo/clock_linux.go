// SPDX-License-Identifier: MIT

package sysinfo

import (
	"time"

	"golang.org/x/sys/unix"
)

const (
	timeError = unix.TIME_ERROR
	staUnsync = unix.STA_UNSYNC
)

// adjtimex queries the kernel clock state without changing it (modes 0; SPEC §8.1).
func adjtimex() (int, int64, error) {
	var tx unix.Timex
	state, err := unix.Adjtimex(&tx)
	return state, int64(tx.Status), err
}

// boottime reads CLOCK_BOOTTIME (SPEC §8.1.1).
func boottime() (time.Duration, error) {
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_BOOTTIME, &ts); err != nil {
		return 0, err
	}
	return time.Duration(ts.Nano()), nil
}

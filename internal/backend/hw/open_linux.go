// SPDX-License-Identifier: MIT

package hw

import (
	"errors"
	"runtime"
)

// Open brings up the hardware (SPEC §6.1–6.2): it opens and locks spidev, requests the
// reset line, pulses the bridge reset and runs the init table including the scratchpad check.
func Open(opt Options) (*Transport, error) {
	if err := CheckDevices(opt); err != nil {
		return nil, err
	}
	spi, err := openSPI(opt.SPIDev)
	if err != nil {
		return nil, err
	}
	line, err := openLine(opt.GPIOChip, opt.Pin)
	if err != nil {
		return nil, errors.Join(err, spi.Close())
	}
	t := newTransport(spi, line, realClock{}, spi, line)
	runtime.LockOSThread()
	err = t.reset()
	runtime.UnlockOSThread()
	if err != nil {
		return nil, errors.Join(err, t.Close())
	}
	return t, nil
}

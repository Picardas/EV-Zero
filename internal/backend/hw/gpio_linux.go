// SPDX-License-Identifier: MIT

package hw

import (
	"fmt"
	"unsafe"

	"golang.org/x/sys/unix"
)

// gpioV2LineFlagOutput is GPIO_V2_LINE_FLAG_OUTPUT from <linux/gpio.h>.
const gpioV2LineFlagOutput = 1 << 3

// gpioLine is one requested GPIO line (chardev v2 uAPI), held open for the process lifetime.
type gpioLine struct {
	fd  int
	pin int
}

// openLine requests line pin on chip as an output, initially low, consumer "ev-zero"
// (SPEC §6.1 step 4). Requesting it low already asserts the bridge RESET.
func openLine(chip string, pin int) (*gpioLine, error) {
	cfd, err := unix.Open(chip, unix.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", chip, err)
	}
	// The line fd stays valid after the chip fd is closed.
	defer unix.Close(cfd)

	var req unix.GPIOV2LineRequest
	req.Offsets[0] = uint32(pin)
	copy(req.Consumer[:len(req.Consumer)-1], "ev-zero")
	req.Num_lines = 1
	req.Config.Flags = gpioV2LineFlagOutput
	req.Config.Num_attrs = 1
	req.Config.Attrs[0].Attr.Id = unix.GPIO_V2_LINE_ATTR_ID_OUTPUT_VALUES
	req.Config.Attrs[0].Attr.Flags = 0 // the union's "values" member: line low
	req.Config.Attrs[0].Mask = 1
	if err := ioctl(cfd, unix.GPIO_V2_GET_LINE_IOCTL, unsafe.Pointer(&req)); err != nil {
		return nil, fmt.Errorf("request GPIO %d on %s: %w", pin, chip, err)
	}
	return &gpioLine{fd: int(req.Fd), pin: pin}, nil
}

// Set implements resetLine.
func (g *gpioLine) Set(high bool) error {
	v := unix.GPIOV2LineValues{Mask: 1}
	if high {
		v.Bits = 1
	}
	if err := ioctl(g.fd, unix.GPIO_V2_LINE_SET_VALUES_IOCTL, unsafe.Pointer(&v)); err != nil {
		return fmt.Errorf("set GPIO %d: %w", g.pin, err)
	}
	return nil
}

// Close implements io.Closer.
func (g *gpioLine) Close() error { return unix.Close(g.fd) }

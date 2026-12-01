// SPDX-License-Identifier: MIT

package hw

import (
	"errors"
	"fmt"
	"runtime"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/Picardas/ev-zero/internal/config"
)

// spidev ioctls from <linux/spi/spidev.h> (magic 'k'); x/sys/unix does not define them.
const (
	spiIocWrMode        = 0x40016b01 // _IOW('k', 1, __u8)
	spiIocWrBitsPerWord = 0x40016b03 // _IOW('k', 3, __u8)
	spiIocWrMaxSpeedHz  = 0x40046b04 // _IOW('k', 4, __u32)
	spiIocMessage1      = 0x40206b00 // SPI_IOC_MESSAGE(1): _IOW('k', 0, char[32])
)

// spiIocTransfer is struct spi_ioc_transfer (32 bytes on every architecture).
type spiIocTransfer struct {
	txBuf, rxBuf   uint64
	len, speedHz   uint32
	delayUsecs     uint16
	bitsPerWord    uint8
	csChange       uint8
	txNbits        uint8
	rxNbits        uint8
	wordDelayUsecs uint8
	pad            uint8
}

// Compile-time check that the struct is exactly 32 bytes (one fails to compile if not).
var (
	_ [32 - unsafe.Sizeof(spiIocTransfer{})]struct{}
	_ [unsafe.Sizeof(spiIocTransfer{}) - 32]struct{}
)

// ioctl issues one ioctl, retrying on EINTR (SPEC §6.1 step 2).
func ioctl(fd int, req uintptr, arg unsafe.Pointer) error {
	for {
		_, _, e := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), req, uintptr(arg))
		switch e {
		case 0:
			return nil
		case unix.EINTR:
			continue
		default:
			return e
		}
	}
}

// spidev is an open, exclusively locked /dev/spidevB.C.
type spidev struct {
	fd   int
	path string
}

// openSPI opens and flocks path, then sets mode 0, 8 bits and 1 MHz (SPEC §6.1 steps 1–2).
func openSPI(path string) (*spidev, error) {
	fd, err := unix.Open(path, unix.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	if err := flockRetry(fd, path); err != nil {
		unix.Close(fd)
		return nil, err
	}
	mode, bits, speed := uint8(0), uint8(8), uint32(config.SPISpeedHz)
	for _, s := range []struct {
		req uintptr
		arg unsafe.Pointer
	}{
		{spiIocWrMode, unsafe.Pointer(&mode)},
		{spiIocWrBitsPerWord, unsafe.Pointer(&bits)},
		{spiIocWrMaxSpeedHz, unsafe.Pointer(&speed)},
	} {
		if err := ioctl(fd, s.req, s.arg); err != nil {
			unix.Close(fd)
			return nil, fmt.Errorf("configure %s: %w", path, err)
		}
	}
	return &spidev{fd: fd, path: path}, nil
}

// flockRetry takes an exclusive lock, retrying every 25 ms for up to 2 s, so that probe and
// stop-charge never run against the bus while the daemon holds it (SPEC §4, §6.1).
func flockRetry(fd int, path string) error {
	deadline := time.Now().Add(config.FlockWait)
	for {
		err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB)
		switch {
		case err == nil:
			return nil
		case errors.Is(err, unix.EINTR):
			continue
		case !errors.Is(err, unix.EWOULDBLOCK):
			return fmt.Errorf("flock %s: %w", path, err)
		case time.Now().After(deadline):
			return fmt.Errorf("another ev-zero process holds %s", path)
		}
		time.Sleep(config.FlockRetry)
	}
}

// Transfer implements spiDev with one full-duplex SPI_IOC_MESSAGE(1), tx_buf == rx_buf.
func (s *spidev) Transfer(buf []byte) error {
	if len(buf) == 0 {
		return nil
	}
	// The kernel reads the buffer address out of the struct, so pin it for the duration.
	var p runtime.Pinner
	p.Pin(&buf[0])
	defer p.Unpin()
	ptr := uint64(uintptr(unsafe.Pointer(&buf[0])))
	tr := spiIocTransfer{
		txBuf:       ptr,
		rxBuf:       ptr,
		len:         uint32(len(buf)),
		speedHz:     config.SPISpeedHz,
		bitsPerWord: 8,
	}
	if err := ioctl(s.fd, spiIocMessage1, unsafe.Pointer(&tr)); err != nil {
		return fmt.Errorf("spi transfer on %s: %w", s.path, err)
	}
	return nil
}

// Close implements io.Closer; it also releases the flock.
func (s *spidev) Close() error { return unix.Close(s.fd) }

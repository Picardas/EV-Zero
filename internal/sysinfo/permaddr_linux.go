// SPDX-License-Identifier: MIT

package sysinfo

import (
	"fmt"
	"net"
	"runtime"
	"unsafe"

	"golang.org/x/sys/unix"
)

// ETHTOOL_GPERMADDR (linux/ethtool.h, linux/sockios.h, linux/netdevice.h).
const (
	siocEthtool       = 0x8946 // SIOCETHTOOL
	ethtoolGPermAddr  = 0x20   // ETHTOOL_GPERMADDR
	maxAddrLen        = 32     // MAX_ADDR_LEN
	ifreqUnionPadding = 24     // at least the size of struct ifreq's union on any architecture
)

// ethtoolPermAddr is struct ethtool_perm_addr with room for MAX_ADDR_LEN bytes of address.
type ethtoolPermAddr struct {
	cmd  uint32
	size uint32 // in: room in data; out: the address length
	data [maxAddrLen]byte
}

// ifreqData is struct ifreq with ifr_data set. The pointer is kept as an unsafe.Pointer, not a
// uintptr, so the garbage collector sees it, as golang.org/x/sys/unix does for its ethtool calls.
type ifreqData struct {
	name [unix.IFNAMSIZ]byte
	data unsafe.Pointer
	_    [ifreqUnionPadding - unsafe.Sizeof(uintptr(0))]byte
}

// permAddr asks the kernel for iface's permanent MAC address (ETHTOOL_GPERMADDR). It needs no
// privileges. Drivers that do not report one give an all-zero address, which checkMAC rejects.
func permAddr(iface string) (net.HardwareAddr, error) {
	if len(iface) == 0 || len(iface) >= unix.IFNAMSIZ {
		return nil, fmt.Errorf("invalid interface name %q", iface)
	}
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("ETHTOOL_GPERMADDR %s: socket: %w", iface, err)
	}
	defer unix.Close(fd)

	epa := &ethtoolPermAddr{cmd: ethtoolGPermAddr, size: maxAddrLen}
	ifr := &ifreqData{data: unsafe.Pointer(epa)}
	copy(ifr.name[:], iface)
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), siocEthtool, uintptr(unsafe.Pointer(ifr)))
	runtime.KeepAlive(ifr)
	runtime.KeepAlive(epa)
	if errno != 0 {
		return nil, fmt.Errorf("ETHTOOL_GPERMADDR %s: %w", iface, errno)
	}
	if epa.size > maxAddrLen {
		return nil, fmt.Errorf("ETHTOOL_GPERMADDR %s: bad address length %d", iface, epa.size)
	}
	hw := net.HardwareAddr(append([]byte(nil), epa.data[:epa.size]...))
	if err := checkMAC(hw); err != nil {
		return nil, fmt.Errorf("ETHTOOL_GPERMADDR %s: %w", iface, err)
	}
	return hw, nil
}

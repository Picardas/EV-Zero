// SPDX-License-Identifier: MIT

//go:build !linux

package sysinfo

import (
	"errors"
	"net"
)

// permAddr is Linux-only; elsewhere WlanMAC falls back to sysfs, which is not there either.
func permAddr(string) (net.HardwareAddr, error) {
	return nil, errors.New("ETHTOOL_GPERMADDR not supported")
}

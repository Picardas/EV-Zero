// SPDX-License-Identifier: MIT

//go:build !linux

package hw

import "errors"

// Open is only available on Linux; elsewhere use the mock backend (--mock).
func Open(opt Options) (*Transport, error) {
	if err := CheckDevices(opt); err != nil {
		return nil, err
	}
	return nil, errors.New("hardware backend requires Linux (spidev, GPIO chardev); use --mock")
}

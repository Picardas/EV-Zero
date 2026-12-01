// SPDX-License-Identifier: MIT

// Package reboot asks systemd to reboot the host (SPEC §8.8). The daemon stays unprivileged: it
// only creates a request file in its RuntimeDirectory. ev-zero-reboot.path sees the file and starts
// ev-zero-reboot.service, which removes it, and systemd reboots because that unit has
// SuccessAction=reboot.
package reboot

import (
	"errors"
	"io/fs"
	"os"
)

// File is a Rebooter backed by the request file at Path (config.RebootRequestFile).
type File struct{ Path string }

// Request creates the request file. A file that already exists counts as a request.
func (f File) Request() error {
	fd, err := os.OpenFile(f.Path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return fd.Close()
}

// Cancel removes the request file. A file that is already gone is not an error.
func (f File) Cancel() error {
	if err := os.Remove(f.Path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

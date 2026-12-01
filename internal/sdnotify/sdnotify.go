// SPDX-License-Identifier: MIT

// Package sdnotify sends systemd service notifications over $NOTIFY_SOCKET without libsystemd.
package sdnotify

import (
	"net"
	"os"
)

// Notify sends state (e.g. "READY=1") to systemd. It is a no-op when not run under systemd.
func Notify(state string) error {
	path := os.Getenv("NOTIFY_SOCKET")
	if path == "" {
		return nil
	}
	if path[0] == '@' {
		path = "\x00" + path[1:]
	}
	c, err := net.DialUnix("unixgram", nil, &net.UnixAddr{Name: path, Net: "unixgram"})
	if err != nil {
		return err
	}
	defer c.Close()
	_, err = c.Write([]byte(state))
	return err
}

// Ready reports that start-up is complete.
func Ready() error { return Notify("READY=1") }

// Watchdog pings the systemd watchdog.
func Watchdog() error { return Notify("WATCHDOG=1") }

// Stopping reports that shutdown has begun.
func Stopping() error { return Notify("STOPPING=1") }

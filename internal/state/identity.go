// SPDX-License-Identifier: MIT

package state

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"strings"
)

// maxIdentityBytes bounds the identity file read; a valid file is 33 bytes.
const maxIdentityBytes = 1 << 10

// Identity is the identity file's contents (SPEC §9.7): wlan0's permanent MAC address, saved by
// the daemon the first time it sees it. The daemon falls back to it while wlan0 is not up yet or
// has a randomised address, so Home Assistant keeps seeing the same device.
type Identity struct {
	WlanMAC string // lower-case colon form; empty if none is saved
}

// FormatIdentity renders id in the file format: "version=1\nwlan_mac=<mac>\n".
func FormatIdentity(id Identity) []byte {
	return fmt.Appendf(nil, "version=1\nwlan_mac=%s\n", strings.ToLower(id.WlanMAC))
}

// ParseIdentity decodes the file contents. Lines are key=value; CRLF, blank lines, lines
// without '=' and unknown keys are ignored. wlan_mac must be a 48-bit unicast MAC address other
// than all zeros, and is returned in lower-case colon form. An invalid value is dropped and
// reported in the warnings.
func ParseIdentity(data []byte) (Identity, []string) {
	var id Identity
	var warns []string
	for line := range bytes.Lines(data) {
		key, val, ok := strings.Cut(strings.TrimSpace(string(line)), "=")
		if !ok {
			continue
		}
		key, val = strings.TrimSpace(key), strings.TrimSpace(val)
		switch key {
		case "version":
			if val != "1" {
				warns = append(warns, fmt.Sprintf("identity file: unexpected version %q (reading anyway)", val))
			}
		case "wlan_mac":
			mac, err := normalizeMAC(val)
			if err != nil {
				id.WlanMAC = ""
				warns = append(warns, fmt.Sprintf("identity file: invalid wlan_mac=%q (ignored): %v", val, err))
				continue
			}
			id.WlanMAC = mac
		}
	}
	return id, warns
}

// LoadIdentity reads the identity file at path. A missing file returns a zero Identity and no
// error. Invalid values are dropped and reported in the warnings. A file over 1 KiB, or any other
// read error, returns a zero Identity and the error.
func LoadIdentity(path string) (Identity, []string, error) {
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return Identity{}, nil, nil
	}
	if err != nil {
		return Identity{}, nil, fmt.Errorf("read identity file: %w", err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxIdentityBytes+1))
	if err != nil {
		return Identity{}, nil, fmt.Errorf("read identity file %s: %w", path, err)
	}
	if len(data) > maxIdentityBytes {
		return Identity{}, nil, fmt.Errorf("read identity file %s: larger than %d bytes", path, maxIdentityBytes)
	}
	id, warns := ParseIdentity(data)
	return id, warns, nil
}

// SaveIdentity writes id to path atomically, as Save does. id.WlanMAC must be a valid MAC
// address (see ParseIdentity).
func SaveIdentity(path string, id Identity) error {
	mac, err := normalizeMAC(id.WlanMAC)
	if err != nil {
		return fmt.Errorf("save identity: %w", err)
	}
	if err := saveAtomic(path, FormatIdentity(Identity{WlanMAC: mac})); err != nil {
		return fmt.Errorf("save identity: %w", err)
	}
	return nil
}

// normalizeMAC checks that s is a 48-bit unicast MAC address other than all zeros and returns it
// in lower-case colon form.
func normalizeMAC(s string) (string, error) {
	hw, err := net.ParseMAC(s)
	if err != nil {
		return "", err
	}
	switch {
	case len(hw) != 6:
		return "", fmt.Errorf("not a 48-bit MAC: %s", hw)
	case bytes.Equal(hw, make(net.HardwareAddr, 6)):
		return "", errors.New("all-zero MAC")
	case hw[0]&1 != 0:
		return "", fmt.Errorf("multicast or broadcast MAC: %s", hw)
	}
	return hw.String(), nil
}

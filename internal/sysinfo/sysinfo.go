// SPDX-License-Identifier: MIT

// Package sysinfo reads host information: clock sync, boot time and ID, CPU temperature, Wi-Fi RSSI
// and the network interfaces' MAC addresses (SPEC §8.1, §9.7).
package sysinfo

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Picardas/ev-zero/internal/model"
)

// Info is the host-information source used by the controller. Tests substitute a fake.
type Info interface {
	ClockSynced() bool
	Boottime() (time.Duration, bool)
	BootID() (string, bool)
	CPUTemp() (celsius float64, ok bool)
	RSSI() (dBm float64, ok bool)
}

// Default host paths (SPEC §8.1, §9.7).
const (
	DefaultThermalPath  = "/sys/class/thermal/thermal_zone0/temp"
	DefaultWirelessPath = "/proc/net/wireless"
	DefaultNetClassDir  = "/sys/class/net"
	DefaultBootIDPath   = "/proc/sys/kernel/random/boot_id"
	wifiIface           = "wlan0"
	ethIface            = "eth0"
	maxRead             = 8 << 10 // these files are a few hundred bytes
)

// Host is the real implementation. The zero value reads the standard paths; the fields exist so
// tests can point it elsewhere.
type Host struct {
	ThermalPath  string                                      // default DefaultThermalPath
	WirelessPath string                                      // default DefaultWirelessPath
	NetClassDir  string                                      // default DefaultNetClassDir
	BootIDPath   string                                      // default DefaultBootIDPath
	Adjtimex     func() (state int, status int64, err error) // default: unix.Adjtimex with modes 0
	ReadBoottime func() (time.Duration, error)               // default: clock_gettime(CLOCK_BOOTTIME)
	// PermAddr returns an interface's permanent (burned-in) MAC address. The default asks the
	// kernel with the ETHTOOL_GPERMADDR ioctl, which is Linux-only.
	PermAddr func(iface string) (net.HardwareAddr, error)
}

var _ Info = Host{}

func or(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

func readSmall(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, maxRead))
}

// ClockSynced reports adjtimex sync: ret != TIME_ERROR and STA_UNSYNC clear.
func (h Host) ClockSynced() bool {
	fn := h.Adjtimex
	if fn == nil {
		fn = adjtimex
	}
	state, status, err := fn()
	return err == nil && state != timeError && status&staUnsync == 0
}

// Boottime reads CLOCK_BOOTTIME: the time since boot, unaffected by changes to the wall clock.
func (h Host) Boottime() (time.Duration, bool) {
	fn := h.ReadBoottime
	if fn == nil {
		fn = boottime
	}
	d, err := fn()
	return d, err == nil && d >= 0
}

// BootID reads the kernel's random boot ID, which is new on every boot.
func (h Host) BootID() (string, bool) {
	b, err := readSmall(or(h.BootIDPath, DefaultBootIDPath))
	if err != nil {
		return "", false
	}
	id := string(bytes.TrimSpace(b))
	if !model.ValidBootID(id) {
		return "", false
	}
	return id, true
}

// CPUTemp reads /sys/class/thermal/thermal_zone0/temp (millidegrees).
func (h Host) CPUTemp() (float64, bool) {
	b, err := readSmall(or(h.ThermalPath, DefaultThermalPath))
	if err != nil {
		return 0, false
	}
	milli, err := strconv.ParseInt(string(bytes.TrimSpace(b)), 10, 64)
	if err != nil {
		return 0, false
	}
	return float64(milli) / 1000, true
}

// RSSI reads the wlan0 signal level (dBm) from /proc/net/wireless.
func (h Host) RSSI() (float64, bool) {
	b, err := readSmall(or(h.WirelessPath, DefaultWirelessPath))
	if err != nil {
		return 0, false
	}
	return parseWireless(b, wifiIface)
}

// parseWireless finds iface's row, "wlan0: 0000   70.  -40.  -256 ...", and returns its
// level column.
func parseWireless(b []byte, iface string) (float64, bool) {
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		name, rest, ok := strings.Cut(strings.TrimSpace(sc.Text()), ":")
		if !ok || name != iface {
			continue
		}
		f := strings.Fields(rest)
		if len(f) < 3 {
			return 0, false
		}
		v, err := strconv.ParseFloat(strings.TrimSuffix(f[2], "."), 64)
		if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
			return 0, false
		}
		return v, true
	}
	return 0, false
}

// WlanMAC returns wlan0's MAC address in lower-case colon form, and whether it is the permanent
// (burned-in) address. The permanent address comes from PermAddr, else from the current address
// if the kernel reports it was never changed (addr_assign_type 0, NET_ADDR_PERM). Otherwise the
// current address is returned with permanent false: it may be randomised. A missing wlan0, or an
// address that is all zeros or not 48-bit unicast, is an error.
func (h Host) WlanMAC() (mac string, permanent bool, err error) {
	fn := h.PermAddr
	if fn == nil {
		fn = permAddr
	}
	hw, permErr := fn(wifiIface)
	if permErr == nil {
		permErr = checkMAC(hw)
	}
	if permErr == nil {
		return hw.String(), true, nil
	}
	dir := or(h.NetClassDir, DefaultNetClassDir)
	mac, err = readMAC(filepath.Join(dir, wifiIface, "address"))
	if err != nil {
		return "", false, fmt.Errorf("%s: %w", wifiIface, err)
	}
	// A missing addr_assign_type (an old kernel) counts as not permanent.
	t, terr := readSmall(filepath.Join(dir, wifiIface, "addr_assign_type"))
	return mac, terr == nil && string(bytes.TrimSpace(t)) == "0", nil
}

// EthMAC returns eth0's current MAC address in lower-case colon form. A missing eth0, or an
// address that is all zeros or not 48-bit unicast, is an error.
func (h Host) EthMAC() (string, error) {
	mac, err := readMAC(filepath.Join(or(h.NetClassDir, DefaultNetClassDir), ethIface, "address"))
	if err != nil {
		return "", fmt.Errorf("%s: %w", ethIface, err)
	}
	return mac, nil
}

func readMAC(path string) (string, error) {
	b, err := readSmall(path)
	if err != nil {
		return "", err
	}
	hw, err := net.ParseMAC(string(bytes.TrimSpace(b)))
	if err != nil {
		return "", err
	}
	if err := checkMAC(hw); err != nil {
		return "", err
	}
	return hw.String(), nil
}

// checkMAC accepts a 48-bit unicast MAC address other than all zeros.
func checkMAC(hw net.HardwareAddr) error {
	switch {
	case len(hw) != 6:
		return fmt.Errorf("not a 48-bit MAC: %s", hw)
	case bytes.Equal(hw, make(net.HardwareAddr, 6)):
		return errors.New("all-zero MAC")
	case hw[0]&1 != 0:
		return fmt.Errorf("multicast MAC: %s", hw)
	}
	return nil
}

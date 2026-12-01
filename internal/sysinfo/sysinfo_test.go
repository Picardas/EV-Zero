// SPDX-License-Identifier: MIT

package sysinfo

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestClockSynced(t *testing.T) {
	cases := []struct {
		state  int
		status int64
		err    error
		want   bool
	}{
		{0, 0, nil, true},              // TIME_OK
		{1, 0x2001, nil, true},         // TIME_INS, PLL|NANO
		{timeError, 0, nil, false},     // TIME_ERROR
		{0, staUnsync, nil, false},     // STA_UNSYNC
		{0, staUnsync | 1, nil, false}, // with other bits
		{0, 0, errors.New("EPERM"), false},
	}
	for _, c := range cases {
		h := Host{Adjtimex: func() (int, int64, error) { return c.state, c.status, c.err }}
		if got := h.ClockSynced(); got != c.want {
			t.Errorf("state=%d status=%#x err=%v: got %v", c.state, c.status, c.err, got)
		}
	}
	_ = Host{}.ClockSynced() // the real syscall must not fail the test whatever the host state
}

func TestBoottime(t *testing.T) {
	for _, c := range []struct {
		d    time.Duration
		err  error
		want bool
	}{
		{0, nil, true},
		{90 * time.Hour, nil, true},
		{-time.Second, nil, false},
		{time.Hour, errors.New("EINVAL"), false},
	} {
		h := Host{ReadBoottime: func() (time.Duration, error) { return c.d, c.err }}
		if d, ok := h.Boottime(); ok != c.want || (ok && d != c.d) {
			t.Errorf("%v %v: got %v %v", c.d, c.err, d, ok)
		}
	}
	d1, ok1 := Host{}.Boottime()
	d2, ok2 := Host{}.Boottime()
	if runtime.GOOS == "linux" && (!ok1 || !ok2 || d1 <= 0 || d2 < d1) {
		t.Errorf("CLOCK_BOOTTIME: %v %v, %v %v", d1, ok1, d2, ok2)
	}
	if runtime.GOOS != "linux" && (ok1 || ok2) {
		t.Error("boottime reported off Linux")
	}
}

func TestBootID(t *testing.T) {
	dir := t.TempDir()
	const id = "6f1c9a3e-2b4d-4e8f-9a1b-0c2d3e4f5a6b"
	for _, c := range []struct {
		content string
		want    string
	}{
		{id + "\n", id},
		{id, id},
		{strings.ToUpper(id) + "\n", ""},
		{"6f1c9a3e2b4d4e8f9a1b0c2d3e4f5a6b\n", ""},
		{"6f1c9a3e-2b4d-4e8f-9a1b-0c2d3e4f5a6g\n", ""},
		{id + "x\n", ""},
		{"", ""},
		{strings.Repeat("a", 2*maxRead), ""},
	} {
		p := filepath.Join(dir, "boot_id")
		write(t, p, c.content)
		got, ok := Host{BootIDPath: p}.BootID()
		if got != c.want || ok != (c.want != "") {
			t.Errorf("%.40q: got %q %v", c.content, got, ok)
		}
	}
	if _, ok := (Host{BootIDPath: filepath.Join(dir, "missing")}).BootID(); ok {
		t.Error("missing file")
	}
	if id, ok := (Host{}).BootID(); runtime.GOOS == "linux" && ok && len(id) != 36 {
		t.Errorf("real boot_id %q", id)
	}
}

func TestCPUTemp(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "temp")
	h := Host{ThermalPath: p}
	if _, ok := h.CPUTemp(); ok {
		t.Fatal("missing file reported ok")
	}
	for in, want := range map[string]float64{"23400\n": 23.4, "-5000": -5, "0\n": 0} {
		write(t, p, in)
		if got, ok := h.CPUTemp(); !ok || got != want {
			t.Errorf("%q: got %v %v", in, got, ok)
		}
	}
	for _, bad := range []string{"", "abc", "23.4", strings.Repeat("9", 40)} {
		write(t, p, bad)
		if _, ok := h.CPUTemp(); ok {
			t.Errorf("%q accepted", bad)
		}
	}
}

const wireless = `Inter-| sta-|   Quality        |   Discarded packets               | Missed | WE
 face | tus | link level noise |  nwid  crypt   frag  retry   misc | beacon | 22
 wlan0: 0000   40.  -70.  -256        0      0      0      0      0        0
`

func TestRSSI(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "wireless")
	h := Host{WirelessPath: p}
	if _, ok := h.RSSI(); ok {
		t.Fatal("missing file reported ok")
	}
	cases := []struct {
		in   string
		want float64
		ok   bool
	}{
		{wireless, -70, true},
		{strings.Replace(wireless, "-70.", "-42", 1), -42, true},
		{strings.Replace(wireless, "wlan0", "wlan1", 1), 0, false},
		{wireless[:strings.Index(wireless, " wlan0")], 0, false}, // interface down: header only
		{" wlan0: 0000 40.\n", 0, false},
		{" wlan0: 0000 40. abc.\n", 0, false},
		{" wlan0: 0000 40. NaN\n", 0, false},
		{"", 0, false},
	}
	for _, c := range cases {
		write(t, p, c.in)
		got, ok := h.RSSI()
		if ok != c.ok || got != c.want {
			t.Errorf("%q: got %v %v, want %v %v", c.in, got, ok, c.want, c.ok)
		}
	}
}

// noPerm is a PermAddr for drivers that report no permanent address.
func noPerm(string) (net.HardwareAddr, error) { return nil, errors.New("no permanent address") }

func TestWlanMAC(t *testing.T) {
	dir := t.TempDir()
	h := Host{NetClassDir: dir, PermAddr: noPerm}
	addr := filepath.Join(dir, "wlan0", "address")
	assign := filepath.Join(dir, "wlan0", "addr_assign_type")
	if _, _, err := h.WlanMAC(); err == nil {
		t.Fatal("no wlan0: want error")
	}
	// Current address only: not known to be permanent without addr_assign_type.
	write(t, addr, "02:00:00:00:00:03\n")
	if m, perm, err := h.WlanMAC(); err != nil || m != "02:00:00:00:00:03" || perm {
		t.Fatalf("no addr_assign_type: %q %v %v", m, perm, err)
	}
	for typ, want := range map[string]bool{"0\n": true, "1\n": false, "3\n": false, "": false, "x": false} {
		write(t, assign, typ)
		if m, perm, err := h.WlanMAC(); err != nil || m != "02:00:00:00:00:03" || perm != want {
			t.Errorf("addr_assign_type %q: %q %v %v", typ, m, perm, err)
		}
	}
	upper := "AA:BB:CC:DD:EE:FF" // documented placeholder
	write(t, addr, upper+"\n")
	if m, _, err := h.WlanMAC(); err != nil || m != strings.ToLower(upper) {
		t.Fatalf("lower case: %q %v", m, err)
	}
	for _, bad := range []string{"00:00:00:00:00:00\n", multicast("02:00:00:00:00:03"), "garbage", "02:00:00:00:00:01:02:03", ""} {
		write(t, addr, bad)
		if m, _, err := h.WlanMAC(); err == nil {
			t.Errorf("%q accepted as %q", bad, m)
		}
	}

	// The permanent address wins over the current one, even when the current one is invalid.
	write(t, assign, "3\n")
	perm := func(mac string) func(string) (net.HardwareAddr, error) {
		return func(iface string) (net.HardwareAddr, error) {
			if iface != "wlan0" {
				t.Errorf("PermAddr(%q)", iface)
			}
			return net.ParseMAC(mac)
		}
	}
	h.PermAddr = perm("02:00:00:00:00:04")
	if m, p, err := h.WlanMAC(); err != nil || m != "02:00:00:00:00:04" || !p {
		t.Fatalf("permanent: %q %v %v", m, p, err)
	}
	// An unusable permanent address falls back to the current one.
	write(t, addr, "02:00:00:00:00:03\n")
	for _, bad := range []string{"00:00:00:00:00:00", multicast("02:00:00:00:00:04"), "02:00:00:00:00:00:00:04"} {
		h.PermAddr = perm(bad)
		if m, p, err := h.WlanMAC(); err != nil || m != "02:00:00:00:00:03" || p {
			t.Errorf("permanent %q: %q %v %v", bad, m, p, err)
		}
	}
}

func TestEthMAC(t *testing.T) {
	dir := t.TempDir()
	h := Host{NetClassDir: dir, PermAddr: noPerm}
	if _, err := h.EthMAC(); err == nil {
		t.Fatal("no eth0: want error")
	}
	write(t, filepath.Join(dir, "eth0", "address"), "02:00:00:00:00:02\n")
	if m, err := h.EthMAC(); err != nil || m != "02:00:00:00:00:02" {
		t.Fatalf("eth0: %q %v", m, err)
	}
	write(t, filepath.Join(dir, "eth0", "address"), "00:00:00:00:00:00\n")
	if _, err := h.EthMAC(); err == nil || !strings.Contains(err.Error(), "all-zero") {
		t.Fatalf("all-zero: %v", err)
	}
}

// multicast sets the group bit of mac's first octet (built at run time: the repository only holds
// placeholder MACs).
func multicast(mac string) string {
	hw, err := net.ParseMAC(mac)
	if err != nil {
		panic(err)
	}
	hw[0] |= 1
	return hw.String()
}

// TestPermAddrReal runs the real ETHTOOL_GPERMADDR ioctl. Loopback has no permanent address and
// a missing interface is an error; qemu-user may not translate the ioctl at all.
func TestPermAddrReal(t *testing.T) {
	tolerated := func(err error) bool {
		return errors.Is(err, unix.ENODEV) || errors.Is(err, unix.ENOTTY) || errors.Is(err, unix.EINVAL) ||
			errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.ENOSYS)
	}
	if _, err := permAddr("evzero-none0"); err == nil {
		t.Error("missing interface: no error")
	} else if runtime.GOOS == "linux" && !tolerated(err) {
		t.Errorf("missing interface: %v", err)
	}
	if hw, err := permAddr("lo"); err == nil {
		t.Errorf("lo: permanent address %s", hw)
	}
	for _, name := range []string{"", strings.Repeat("x", 16)} {
		if _, err := permAddr(name); err == nil {
			t.Errorf("%q accepted", name)
		}
	}
	_, _, _ = Host{}.WlanMAC() // real host: any answer is fine
	_, _ = Host{}.EthMAC()
}

// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Picardas/ev-zero/internal/sysinfo"
)

// Placeholder MACs: the permanent wlan0 address, a randomised current one, a saved one and eth0.
const (
	permMAC  = "02:00:00:00:00:03"
	randMAC  = "02:00:00:00:00:04"
	savedMAC = "02:00:00:00:00:05"
	ethMAC   = "02:00:00:00:00:06"
)

// fakeNet is a fake /sys/class/net plus a settable permanent wlan0 address.
type fakeNet struct {
	t    *testing.T
	dir  string
	mu   sync.Mutex
	perm string // "" means the driver reports none
}

func newFakeNet(t *testing.T) *fakeNet {
	return &fakeNet{t: t, dir: t.TempDir()}
}

func (f *fakeNet) host() *sysinfo.Host {
	return &sysinfo.Host{NetClassDir: f.dir, PermAddr: f.permAddr}
}

func (f *fakeNet) permAddr(iface string) (net.HardwareAddr, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if iface != "wlan0" || f.perm == "" {
		return nil, errors.New("no permanent address")
	}
	return net.ParseMAC(f.perm)
}

func (f *fakeNet) setPerm(mac string) {
	f.mu.Lock()
	f.perm = mac
	f.mu.Unlock()
}

// iface writes iface's address and addr_assign_type ("" leaves the latter out).
func (f *fakeNet) iface(name, mac, assignType string) {
	f.t.Helper()
	d := filepath.Join(f.dir, name)
	if err := os.MkdirAll(d, 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d, "address"), []byte(mac+"\n"), 0o644); err != nil {
		f.t.Fatal(err)
	}
	if assignType != "" {
		if err := os.WriteFile(filepath.Join(d, "addr_assign_type"), []byte(assignType+"\n"), 0o644); err != nil {
			f.t.Fatal(err)
		}
	}
}

func writeIdentity(t *testing.T, path, mac string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("version=1\nwlan_mac="+mac+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func readIdentity(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func identityContent(mac string) string { return "version=1\nwlan_mac=" + mac + "\n" }

func TestMACResolverOrder(t *testing.T) {
	for _, c := range []struct {
		name      string
		setup     func(f *fakeNet)
		saved     string
		want      string
		src       macSource
		wantSaved string // identity file afterwards ("" = none)
		log       string
	}{
		{"none", func(*fakeNet) {}, "", "", macNone, "", ""},
		{"eth0 only", func(f *fakeNet) { f.iface("eth0", ethMAC, "0") }, "", ethMAC, macEth, "", ""},
		{"current wlan0 over eth0", func(f *fakeNet) { f.iface("wlan0", randMAC, "3"); f.iface("eth0", ethMAC, "0") }, "", randMAC, macCurrent, "", ""},
		{"saved over current wlan0", func(f *fakeNet) { f.iface("wlan0", randMAC, "3"); f.iface("eth0", ethMAC, "0") }, savedMAC, savedMAC, macSaved, savedMAC, ""},
		{"saved over eth0", func(f *fakeNet) { f.iface("eth0", ethMAC, "0") }, savedMAC, savedMAC, macSaved, savedMAC, ""},
		{"saved with no interfaces", func(*fakeNet) {}, savedMAC, savedMAC, macSaved, savedMAC, ""},
		{"permanent via ioctl, first save", func(f *fakeNet) { f.setPerm(permMAC); f.iface("wlan0", randMAC, "3") }, "", permMAC, macPermanent, permMAC, "saved the wlan0 MAC address " + permMAC},
		{"permanent via addr_assign_type", func(f *fakeNet) { f.iface("wlan0", permMAC, "0") }, "", permMAC, macPermanent, permMAC, "saved the wlan0 MAC address"},
		{"permanent matches saved", func(f *fakeNet) { f.setPerm(permMAC) }, permMAC, permMAC, macPermanent, permMAC, ""},
		{"permanent over saved", func(f *fakeNet) { f.setPerm(permMAC) }, savedMAC, permMAC, macPermanent, permMAC, "Home Assistant will see a new device"},
	} {
		t.Run(c.name, func(t *testing.T) {
			logs := captureLogs(t)
			f := newFakeNet(t)
			c.setup(f)
			path := filepath.Join(t.TempDir(), "identity-file-example.txt")
			if c.saved != "" {
				writeIdentity(t, path, c.saved)
			}
			r := newMACResolver(f.host(), path)
			mac, src := r.resolve()
			if mac != c.want || src != c.src {
				t.Fatalf("got %q %v, want %q %v", mac, src, c.want, c.src)
			}
			want := ""
			if c.wantSaved != "" {
				want = identityContent(c.wantSaved)
			}
			if got := readIdentity(t, path); got != want {
				t.Errorf("identity file %q, want %q", got, want)
			}
			if c.log != "" && !strings.Contains(logs.String(), c.log) {
				t.Errorf("log missing %q:\n%s", c.log, logs.String())
			}
			if c.log == "" && strings.Contains(logs.String(), "saved the wlan0") {
				t.Errorf("unexpected save:\n%s", logs.String())
			}
			// A second resolve gives the same answer and logs nothing new.
			logs.Reset()
			if mac2, src2 := r.resolve(); mac2 != mac || src2 != src || strings.Contains(logs.String(), "WRN") {
				t.Errorf("second resolve: %q %v\n%s", mac2, src2, logs.String())
			}
		})
	}
}

func TestMACResolverBadIdentityFile(t *testing.T) {
	logs := captureLogs(t)
	f := newFakeNet(t)
	f.iface("wlan0", randMAC, "3")
	path := filepath.Join(t.TempDir(), "identity-file-example.txt")
	writeIdentity(t, path, "00:00:00:00:00:00")
	if mac, src := newMACResolver(f.host(), path).resolve(); mac != randMAC || src != macCurrent {
		t.Errorf("got %q %v", mac, src)
	}
	if !strings.Contains(logs.String(), "identity file: invalid wlan_mac") {
		t.Errorf("no warning:\n%s", logs.String())
	}
	// Unreadable (a directory): warned about and ignored.
	logs.Reset()
	if mac, src := newMACResolver(f.host(), t.TempDir()).resolve(); mac != randMAC || src != macCurrent {
		t.Errorf("directory: got %q %v", mac, src)
	}
	if !strings.Contains(logs.String(), "ignoring the identity file") {
		t.Errorf("no warning:\n%s", logs.String())
	}
}

func TestMACResolverSaveFails(t *testing.T) {
	logs := captureLogs(t)
	f := newFakeNet(t)
	f.setPerm(permMAC)
	path := filepath.Join(t.TempDir(), "missing-dir", "identity-file-example.txt")
	r := newMACResolver(f.host(), path)
	if mac, src := r.resolve(); mac != permMAC || src != macPermanent {
		t.Fatalf("got %q %v", mac, src)
	}
	if !strings.Contains(logs.String(), "ERR") || !strings.Contains(logs.String(), "cannot save the wlan0 MAC address") {
		t.Errorf("no error logged:\n%s", logs.String())
	}
}

func TestAnnounce(t *testing.T) {
	logs := captureLogs(t)
	for src, want := range map[macSource]string{
		macSaved:   "using the saved " + savedMAC,
		macCurrent: "may not be its permanent one",
		macEth:     "using eth0's " + savedMAC,
	} {
		logs.Reset()
		announce(savedMAC, src)
		if !strings.Contains(logs.String(), want) {
			t.Errorf("%v: %q", src, logs.String())
		}
	}
	logs.Reset()
	announce(permMAC, macPermanent)
	if logs.String() != "" {
		t.Errorf("permanent: %q", logs.String())
	}
}

func TestMACWatch(t *testing.T) {
	logs := captureLogs(t)
	f := newFakeNet(t)
	f.iface("wlan0", randMAC, "3")
	path := filepath.Join(t.TempDir(), "identity-file-example.txt")
	r := newMACResolver(f.host(), path)
	mac, src := r.resolve()
	if mac != randMAC || src != macCurrent {
		t.Fatalf("got %q %v", mac, src)
	}
	done := make(chan struct{})
	go func() { defer close(done); r.watch(context.Background(), mac, 5*time.Millisecond) }()
	time.Sleep(30 * time.Millisecond)
	if readIdentity(t, path) != "" {
		t.Fatal("saved a non-permanent MAC")
	}
	f.setPerm(permMAC)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("watch did not return")
	}
	if got := readIdentity(t, path); got != identityContent(permMAC) {
		t.Errorf("identity file %q", got)
	}
	if out := logs.String(); !strings.Contains(out, "keeps "+randMAC+" until the next restart") || strings.Count(out, "until the next restart") != 1 {
		t.Errorf("log:\n%s", out)
	}

	// Same MAC as in use (the saved one): saved already, no restart warning.
	logs.Reset()
	r2 := newMACResolver(f.host(), path)
	r2.load()
	go func() { r2.watch(context.Background(), permMAC, 5*time.Millisecond) }()
	waitFor(t, func() bool { return strings.Contains(logs.String(), "confirmed") })
	if strings.Contains(logs.String(), "next restart") || strings.Contains(logs.String(), "saved the wlan0") {
		t.Errorf("log:\n%s", logs.String())
	}

	// Cancelled before a permanent MAC appears.
	f.setPerm("")
	ctx, cancel := context.WithCancel(context.Background())
	done = make(chan struct{})
	go func() { defer close(done); newMACResolver(f.host(), path).watch(ctx, randMAC, time.Hour) }()
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("watch ignored cancellation")
	}
}

func TestRefuseConns(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	stop := refuseConns(ln)
	for range 3 {
		expectRefused(t, ln.Addr().String())
	}
	stop()
	// The listener is usable again, with no deadline left behind.
	accepted := make(chan error, 1)
	go func() {
		c, err := ln.Accept()
		if err == nil {
			c.Close()
		}
		accepted <- err
	}()
	time.Sleep(20 * time.Millisecond)
	c, err := net.Dial("tcp4", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
	if err := <-accepted; err != nil {
		t.Errorf("Accept after stop: %v", err)
	}
	// A closed listener ends it too.
	stop = refuseConns(ln)
	ln.Close()
	stop()
}

// expectRefused dials addr and expects the connection closed at once (EOF or reset).
func expectRefused(t *testing.T, addr string) {
	t.Helper()
	c, err := net.Dial("tcp4", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	var b [1]byte
	_, err = c.Read(b[:])
	var ne net.Error
	if err == nil || (errors.As(err, &ne) && ne.Timeout()) {
		t.Fatalf("connection not closed: %v", err)
	}
}

// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Picardas/ev-zero/internal/config"
	"github.com/Picardas/ev-zero/internal/ctrl"
	"github.com/Picardas/ev-zero/internal/logx"
	"github.com/Picardas/ev-zero/internal/model"
	"github.com/Picardas/ev-zero/internal/state"
	"github.com/Picardas/ev-zero/internal/sysinfo"
)

func runCLI(t *testing.T, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var o, e bytes.Buffer
	code = run(context.Background(), args, &o, &e)
	return code, o.String(), e.String()
}

func TestUsageExitCodes(t *testing.T) {
	w := "2030-01-01T00:00:00Z/2030-01-01T01:00:00Z"
	for _, args := range [][]string{
		{},
		{"bogus"},
		{"daemon", "--port", "x"},
		{"daemon", "--port", "0"},
		{"daemon", "--port", "65536"},
		{"daemon", "--nope"},
		{"daemon", "extra"},
		{"daemon", "--pin", "17"},
		{"daemon", "--pin", "20"},
		{"daemon", "--pin", "22"},
		{"daemon", "--spi", "/dev/spidev0.1"},
		{"probe", "--pin", "abc"},
		{"stop-charge", "--mock"},
		{"keygen", "extra"},
		{"version", "x"},
		{"status", "--sock", ""},
		{"dispatch", w, w, w, w, w, w},
		{"daemon", "--mock-fresh-boot"},
	} {
		if code, _, stderr := runCLI(t, args...); code != exitUsage || !strings.Contains(stderr, "Usage:") {
			t.Errorf("%v: code %d, stderr %q", args, code, stderr)
		}
	}
	if code, _, stderr := runCLI(t, "daemon", "--port", "x"); !strings.HasPrefix(stderr, "ev-zero: invalid --port\n") {
		t.Errorf("invalid port: %d %q", code, stderr)
	}
	if code, _, stderr := runCLI(t, "dispatch", w, w, w, w, w, w); code != exitUsage ||
		!strings.HasPrefix(stderr, "ev-zero: request too long (260 bytes, at most 254)\n") {
		t.Errorf("long dispatch: %d %q", code, stderr)
	}
	if code, _, stderr := runCLI(t, append([]string{"confirm"}, strings.Split(strings.Repeat("2030-01-01T00:00:00Z ", 13), " ")[:13]...)...); code != exitUsage ||
		!strings.Contains(stderr, "request too long") {
		t.Errorf("long confirm: %d %q", code, stderr)
	}
	if code, stdout, _ := runCLI(t, "--help"); code != exitOK || !strings.Contains(stdout, "ev-zero stop-charge") {
		t.Errorf("--help: %d", code)
	}
}

func TestVersionAndKeygen(t *testing.T) {
	if code, out, _ := runCLI(t, "version"); code != 0 || !strings.HasPrefix(out, "ev-zero ") {
		t.Errorf("version: %d %q", code, out)
	}
	code, out, _ := runCLI(t, "keygen")
	k, err := base64.StdEncoding.DecodeString(strings.TrimSpace(out))
	if code != 0 || err != nil || len(k) != 32 || !strings.HasSuffix(out, "=\n") {
		t.Errorf("keygen: %d %q %v", code, out, err)
	}
}

func writeKey(t *testing.T, dir, name, content string, mode os.FileMode) string {
	t.Helper()
	p := filepath.Join(dir, name)
	os.Remove(p)
	if err := os.WriteFile(p, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
	return p
}

func captureLogs(t *testing.T) *syncBuffer {
	t.Helper()
	buf := &syncBuffer{}
	logx.SetOutput(buf)
	t.Cleanup(func() { logx.SetOutput(os.Stderr) })
	return buf
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func (s *syncBuffer) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.b.Reset()
}

func TestLoadKey(t *testing.T) {
	dir := t.TempDir()
	good := make([]byte, 32)
	for i := range good {
		good[i] = byte(i) // the documented test key, bytes 0..31
	}
	goodB64 := base64.StdEncoding.EncodeToString(good)
	t.Setenv("CREDENTIALS_DIRECTORY", "")

	p := writeKey(t, dir, "k1", "  "+goodB64+"\r\n", 0o600)
	psk, used, err := loadKey(p)
	if err != nil || used != p || !bytes.Equal(psk[:], good) {
		t.Fatalf("good key: %v %q", err, used)
	}

	for name, content := range map[string]string{
		"short":   base64.StdEncoding.EncodeToString(good[:31]),
		"long":    base64.StdEncoding.EncodeToString(append(good, 1)),
		"zero":    base64.StdEncoding.EncodeToString(make([]byte, 32)),
		"notb64":  strings.Repeat("!", 44),
		"huge":    goodB64 + strings.Repeat(" ", 100), // 144 bytes: over the 127-byte limit
		"empty":   "",
		"rawurl":  base64.RawURLEncoding.EncodeToString(good),
		"twokeys": goodB64 + "\n" + goodB64,
	} {
		p := writeKey(t, dir, name, content, 0o600)
		_, _, err := loadKey(p)
		want := "invalid Noise PSK in " + p + " (expected 32-byte Base64 key)"
		if err == nil || err.Error() != want {
			t.Errorf("%s: err = %v", name, err)
		}
		if err != nil && strings.Contains(err.Error(), goodB64) {
			t.Errorf("%s: error leaks the key", name)
		}
	}
	if _, _, err := loadKey(filepath.Join(dir, "missing")); err == nil {
		t.Error("missing file accepted")
	}

	// Permission warning: group-writable or any other-bits.
	logs := captureLogs(t)
	for mode, warn := range map[os.FileMode]bool{0o600: false, 0o440: false, 0o400: false, 0o620: true, 0o604: true, 0o644: true} {
		logs.Reset()
		p := writeKey(t, dir, "perm", goodB64+"\n", mode)
		if _, _, err := loadKey(p); err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(logs.String(), "overly permissive mode"); got != warn {
			t.Errorf("mode %04o: warned=%v, want %v (%q)", mode, got, warn, logs.String())
		}
	}

	// $CREDENTIALS_DIRECTORY/noise_key takes priority over --key.
	cred := t.TempDir()
	other := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))
	cp := writeKey(t, cred, "noise_key", other+"\n", 0o400)
	t.Setenv("CREDENTIALS_DIRECTORY", cred)
	psk, used, err = loadKey(p)
	if err != nil || used != cp || psk[0] != 7 {
		t.Errorf("credential priority: %v %q", err, used)
	}
	// ... but only if it exists.
	t.Setenv("CREDENTIALS_DIRECTORY", t.TempDir())
	if _, used, _ = loadKey(p); used != p {
		t.Errorf("fallback: used %q", used)
	}
}

func TestProbeMock(t *testing.T) {
	code, out, stderr := runCLI(t, "probe", "--mock")
	if code != 0 {
		t.Fatalf("probe: %d %s", code, stderr)
	}
	for _, want := range []string{
		"board_addr:             0000ABCD\n",
		"record_len:             76\n",
		"firmware_version:       0x53 (83)\n",
		"current_switch_setting: 0xF (15)\n",
		"charger_state:          0x06 (6: idle)\n",
		"charge_duty:            0x3E8 (100.0 % pilot PWM)\n",
		"hub_duty_limit:         0x000 (~0.0 A)\n",
		"mains_frequency:        50 Hz\n",
		"max_current_raw:        0x215 (533, ~32.0 A)\n",
		"watchdog_time_raw:      0xA60 (2656)\n",
		"persistent_id:          0x12345678\n",
		"phase_currents:         p1=0.0 A  p2=0.0 A  p3=0.0 A\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("probe output missing %q:\n%s", want, out)
		}
	}
	if !strings.Contains(out, "live_voltage_raw:       0x36") || !strings.Contains(out, "V @ 77.8%)\n") {
		t.Errorf("voltage line:\n%s", out)
	}
}

// fakeController backs the client exit-code test.
type fakeController struct{}

func (fakeController) Do(context.Context, model.Command) error { return nil }
func (fakeController) Latest() model.Snapshot {
	return model.Snapshot{Settings: model.DefaultSettings()}
}
func (fakeController) Subscribe() (<-chan model.Snapshot, func()) { return nil, func() {} }

func TestClientExitCodes(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "c.sock")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go ctrl.Serve(ctx, ctrl.Options{Path: sock, Controller: fakeController{}, Version: "test"})
	waitFor(t, func() bool { _, err := os.Stat(sock); return err == nil })

	for _, c := range []struct {
		args []string
		code int
		out  string
	}{
		{[]string{"on", "--sock", sock}, 0, "OK mode=On\n"},
		{[]string{"timer", "--sock=" + sock}, 0, "OK mode=Timer\n"},
		{[]string{"smart", "--sock", sock}, 0, "OK mode=Smart\n"},
		{[]string{"t1", "on", "00:30", "05:30", "--sock", sock}, 0, "OK timer updated\n"},
		{[]string{"t1", "--sock", sock, "on", "24:00", "05:30"}, 1, "ERR invalid HH:MM\n"},
		{[]string{"t2", "maybe", "--sock", sock}, 1, "ERR usage: t1|t2 on|off [HH:MM HH:MM]\n"},
		{[]string{"on", "extra", "--sock", sock}, 1, "ERR unknown command (try: status, off, on, timer, reset, t1, t2)\n"},
		{[]string{"delay", "off", "--sock", sock}, 0, "OK start delay off\n"},
		{[]string{"mock", "plug", "--sock", sock}, 1, "ERR unknown command (try: status, off, on, timer, reset, t1, t2)\n"},
	} {
		code, out, _ := runCLI(t, c.args...)
		if code != c.code || out != c.out {
			t.Errorf("%v: code %d out %q, want %d %q", c.args, code, out, c.code, c.out)
		}
	}
	if code, out, _ := runCLI(t, "status", "--sock", sock); code != 0 || !strings.HasPrefix(out, "version:            test\n") {
		t.Errorf("status: %d %q", code, out)
	}
	code, _, stderr := runCLI(t, "status", "--sock", filepath.Join(t.TempDir(), "none.sock"))
	if code != 1 || !strings.Contains(stderr, "(is ev-zero daemon running?)") {
		t.Errorf("no daemon: %d %q", code, stderr)
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestDaemonMock starts the daemon in-process with the mock board, drives it over the control
// socket and stops it as SIGTERM would, checking the final duty-0 poll (SPEC §8.7, §13.3).
func TestDaemonMock(t *testing.T) {
	logs := captureLogs(t)
	dir := t.TempDir()
	key := writeKey(t, dir, "key", base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32))+"\n", 0o600)
	t.Setenv("CREDENTIALS_DIRECTORY", "")
	t.Setenv("NOTIFY_SOCKET", "")
	sock := filepath.Join(dir, "c.sock")
	o := daemonOptions{
		hwOptions: hwOptions{mock: true},
		listen:    "127.0.0.1:0",
		keyPath:   key,
		statePath: filepath.Join(dir, "state"),
		sockPath:  sock,
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int, 1)
	go func() { done <- runDaemon(ctx, o) }()
	waitFor(t, func() bool { return strings.Contains(logs.String(), "EV-Zero daemon started (mode=Off, mock=yes)") })
	waitFor(t, func() bool { _, err := os.Stat(sock); return err == nil })

	for _, req := range []string{"mock charge", "on", "delay off"} {
		if reply, isErr, err := ctrl.Request(sock, req); err != nil || isErr {
			t.Fatalf("%s: %q %v", req, reply, err)
		}
	}
	if reply, _, _ := ctrl.Request(sock, "mock bogus"); !strings.HasPrefix(reply, "ERR unknown mock scenario") {
		t.Errorf("mock bogus: %q", reply)
	}
	reply, _, _ := ctrl.Request(sock, "status")
	if !strings.Contains(reply, "mode:               On\n") || !strings.Contains(reply, "controller:         connected (addr=0000ABCD, len=76)\n") {
		t.Errorf("status:\n%s", reply)
	}

	cancel() // what SIGTERM does via signal.NotifyContext
	select {
	case code := <-done:
		if code != 0 {
			t.Errorf("exit code %d", code)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("daemon did not stop")
	}
	out := logs.String()
	for _, want := range []string{"shutting down cleanly", "charge stopped (board confirmed duty 0)", "mock board: final duty 0x000"} {
		if !strings.Contains(out, want) {
			t.Errorf("log missing %q:\n%s", want, out)
		}
	}
	if strings.Count(out, "shutting down cleanly") != 1 {
		t.Errorf("shutdown logged more than once:\n%s", out)
	}
	if _, err := os.Stat(sock); !os.IsNotExist(err) {
		t.Errorf("ctrl socket not removed: %v", err)
	}
	st, err := os.ReadFile(o.statePath)
	if err != nil || !strings.Contains(string(st), "mode=On\n") || !strings.Contains(string(st), "random_start_delay=0\n") {
		t.Errorf("state file: %v\n%s", err, st)
	}
	if !strings.Contains(out, "(mac="+config.MockMAC+")") {
		t.Errorf("mock MAC not used:\n%s", out)
	}
	// --mock never reads or writes the identity file.
	if _, err := os.Stat(filepath.Join(dir, config.IdentityFileName)); !os.IsNotExist(err) {
		t.Errorf("identity file under --mock: %v", err)
	}
}

// waitStatus polls "status" until it contains want, or fails after d.
func waitStatus(t *testing.T, sock, want string, d time.Duration) string {
	t.Helper()
	var out string
	for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		out, _, _ = ctrl.Request(sock, "status")
		if strings.Contains(out, want) {
			return out
		}
	}
	t.Fatalf("status never contained %q; last:\n%s", want, out)
	return ""
}

// testClock is the real clock plus a skew that a test moves forward, so that a daemon test can
// pass a 15 s hold-off without waiting for it. It is given to daemonOptions.now.
type testClock struct{ skew atomic.Int64 }

func (c *testClock) now() time.Time          { return time.Now().Add(time.Duration(c.skew.Load())) }
func (c *testClock) advance(d time.Duration) { c.skew.Add(int64(d)) }

// TestF1_26_DaemonMockSmart drives Smart mode, the safety overrides and Boost through a mock
// daemon with a simulated clock (SPEC §13.3).
func TestF1_26_DaemonMockSmart(t *testing.T) {
	logs := captureLogs(t)
	dir := t.TempDir()
	key := writeKey(t, dir, "key", base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32))+"\n", 0o600)
	t.Setenv("CREDENTIALS_DIRECTORY", "")
	t.Setenv("NOTIFY_SOCKET", "")
	sock := filepath.Join(dir, "c.sock")
	clk := &testClock{}
	o := daemonOptions{
		hwOptions:     hwOptions{mock: true},
		listen:        "127.0.0.1:0",
		keyPath:       key,
		statePath:     filepath.Join(dir, "state"),
		sockPath:      sock,
		mockFreshBoot: true,
		now:           clk.now,
		tick:          100 * time.Millisecond,
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int, 1)
	go func() { done <- runDaemon(ctx, o) }()
	waitFor(t, func() bool { return strings.Contains(logs.String(), "EV-Zero daemon started (mode=Off, mock=yes)") })
	waitFor(t, func() bool { _, err := os.Stat(sock); return err == nil })
	const lim = 5 * time.Second
	ok := func(req string) {
		t.Helper()
		if reply, isErr, err := ctrl.Request(sock, req); err != nil || isErr || !strings.HasPrefix(reply, "OK") {
			t.Fatalf("%s: %q %v", req, reply, err)
		}
	}

	// (1), (2)
	waitStatus(t, sock, "clock_synced:       no", lim)
	if reply, isErr, _ := ctrl.Request(sock, "mock clock=nonsense"); !isErr || !strings.HasPrefix(reply, "ERR bad mock clock") {
		t.Errorf("mock clock=nonsense: %q", reply)
	}
	// (3)
	for _, req := range []string{"mock sync", "mock clock=2030-01-01T12:00:00Z", "smart",
		"dispatch 2030-01-01T11:00:00Z/2030-01-01T13:00:00Z", "mock charge"} {
		ok(req)
	}
	for _, want := range []string{"clock_synced:       yes", "mode:               Smart", "smart_plan:         dispatch list",
		"desired_charging:   yes", "dispatch_1:         2030-01-01T11:00:00Z/2030-01-01T13:00:00Z"} {
		waitStatus(t, sock, want, lim)
	}
	// (4)
	clk.advance(16 * time.Second)
	waitStatus(t, sock, "applied_charging:   yes", lim)
	// (5)
	ok("mock fault")
	waitStatus(t, sock, "applied_charging:   no", lim)
	ok("mock clear")
	clk.advance(16 * time.Second)
	waitStatus(t, sock, "applied_charging:   yes", lim)
	ok("mock offline")
	waitStatus(t, sock, "controller:         disconnected", 10*time.Second)
	waitStatus(t, sock, "applied_charging:   no", lim)
	ok("mock online")
	waitStatus(t, sock, "controller:         connected", 10*time.Second)
	// (6)
	ok("mock clock=2030-01-01T14:00:00Z")
	for _, want := range []string{"dispatches:         0", "smart_plan:         timer fallback", "desired_charging:   no"} {
		waitStatus(t, sock, want, lim)
	}
	// (7)
	ok("boost on")
	waitStatus(t, sock, "boost:              on", lim)
	waitStatus(t, sock, "desired_charging:   yes", lim)
	ok("mock unplug")
	waitStatus(t, sock, "boost:              off", lim)
	// (8)
	ok("mock charge")
	ok("boost on")
	waitStatus(t, sock, "boost:              on", lim)
	ok("timer")
	waitStatus(t, sock, "boost:              off", lim)

	// (9)
	cancel()
	select {
	case code := <-done:
		if code != 0 {
			t.Errorf("exit code %d", code)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("daemon did not stop")
	}
	if n := strings.Count(logs.String(), "shutting down cleanly"); n != 1 {
		t.Errorf("shutdown logged %d times:\n%s", n, logs.String())
	}
}

// TestF2_9_DaemonMockHalfHourLog charges across a half-hour boundary in a mock daemon and checks
// the half-hour log and the state file (SPEC §8.10.4).
func TestF2_9_DaemonMockHalfHourLog(t *testing.T) {
	logs := captureLogs(t)
	dir := t.TempDir()
	key := writeKey(t, dir, "key", base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32))+"\n", 0o600)
	t.Setenv("CREDENTIALS_DIRECTORY", "")
	t.Setenv("NOTIFY_SOCKET", "")
	sock := filepath.Join(dir, "c.sock")
	clk := &testClock{}
	o := daemonOptions{
		hwOptions: hwOptions{mock: true},
		listen:    "127.0.0.1:0",
		keyPath:   key,
		statePath: filepath.Join(dir, "state"),
		sockPath:  sock,
		now:       clk.now,
		tick:      100 * time.Millisecond,
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int, 1)
	go func() { done <- runDaemon(ctx, o) }()
	waitFor(t, func() bool { return strings.Contains(logs.String(), "EV-Zero daemon started (mode=Off, mock=yes)") })
	waitFor(t, func() bool { _, err := os.Stat(sock); return err == nil })
	const lim = 5 * time.Second
	ok := func(req string) {
		t.Helper()
		if reply, isErr, err := ctrl.Request(sock, req); err != nil || isErr || !strings.HasPrefix(reply, "OK") {
			t.Fatalf("%s: %q %v", req, reply, err)
		}
	}
	energy := func() string {
		out, _, _ := ctrl.Request(sock, "status")
		for _, l := range strings.Split(out, "\n") {
			if strings.HasPrefix(l, "energy_total:") {
				return l
			}
		}
		return ""
	}
	pollEnergy := func(changed func(string) bool) {
		t.Helper()
		for end := time.Now().Add(lim); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
			if changed(energy()) {
				return
			}
		}
		t.Fatalf("energy_total never changed; last %q", energy())
	}

	// (1), (2)
	for _, req := range []string{"mock sync", "mock clock=2030-01-01T10:20:00Z", "smart",
		"dispatch 2030-01-01T10:00:00Z/2030-01-01T12:00:00Z", "mock charge"} {
		ok(req)
	}
	clk.advance(16 * time.Second)
	waitStatus(t, sock, "applied_charging:   yes", lim)
	// (3)
	pollEnergy(func(l string) bool { return l != "" && !strings.Contains(l, "0.000 kWh") })
	// (4)
	ok("mock clock=2030-01-01T10:30:10Z")
	// (5)
	logPath := filepath.Join(dir, config.BlockLogFileName)
	var lines []string
	for end := time.Now().Add(lim); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		b, err := os.ReadFile(logPath)
		if err == nil {
			lines = strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
			if len(lines) == 2 {
				break
			}
		}
	}
	line := regexp.MustCompile(`^2030-01-01T10:00:00Z [0-9]+\.[0-9]{6} off-peak - - s?d -$`)
	if len(lines) != 2 || lines[0] != "# ev-zero half-hour log v1: start kwh band rate cost flags confirmed" || !line.MatchString(lines[1]) {
		t.Fatalf("half-hour log: %q", lines)
	}
	// (5a)
	before := energy()
	clk.advance(10 * time.Second)
	pollEnergy(func(l string) bool { return l != "" && l != before })
	// (6)
	cancel()
	select {
	case code := <-done:
		if code != 0 {
			t.Errorf("exit code %d", code)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("daemon did not stop")
	}
	if !strings.Contains(logs.String(), "charge stopped (board confirmed duty 0)") {
		t.Errorf("log missing the charge stop:\n%s", logs.String())
	}
	// (7)
	st, err := os.ReadFile(o.statePath)
	if err != nil || !strings.Contains(string(st), "\ncost_last_block=1893492000\n") ||
		!strings.Contains(string(st), "\nblock_start=1893493800\n") || strings.Contains(string(st), "unlogged=") {
		t.Errorf("state file: %v\n%s", err, st)
	}
}

// mockDaemon is a --mock daemon whose MAC comes from a fake host (the macHost hook).
type mockDaemon struct {
	t      *testing.T
	logs   *syncBuffer
	dir    string
	sock   string
	addrCh chan string
	addr   string
	cancel context.CancelFunc
	done   chan int
}

// startMockDaemon starts the daemon; saved, if not empty, is put in the identity file first.
func startMockDaemon(t *testing.T, host *sysinfo.Host, listen, saved string) *mockDaemon {
	t.Helper()
	logs := captureLogs(t)
	macHost, macRetry, macWatch = host, 20*time.Millisecond, 20*time.Millisecond
	t.Cleanup(func() { macHost, macRetry, macWatch = nil, config.MACRetry, config.MACWatch })
	dir := t.TempDir()
	key := writeKey(t, dir, "key", base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32))+"\n", 0o600)
	t.Setenv("CREDENTIALS_DIRECTORY", "")
	t.Setenv("NOTIFY_SOCKET", "")
	if saved != "" {
		writeIdentity(t, filepath.Join(dir, config.IdentityFileName), saved)
	}
	d := &mockDaemon{t: t, logs: logs, dir: dir, sock: filepath.Join(dir, "c.sock"), addrCh: make(chan string, 1), done: make(chan int, 1)}
	o := daemonOptions{
		hwOptions: hwOptions{mock: true},
		listen:    listen,
		keyPath:   key,
		statePath: filepath.Join(dir, "state"),
		sockPath:  d.sock,
		onListen:  func(a string) { d.addrCh <- a },
	}
	var ctx context.Context
	ctx, d.cancel = context.WithCancel(context.Background())
	go func() { d.done <- runDaemon(ctx, o) }()
	t.Cleanup(func() { d.stop() })
	return d
}

// apiAddr returns the API address the daemon reported through onListen.
func (d *mockDaemon) apiAddr() string {
	d.t.Helper()
	if d.addr == "" {
		select {
		case d.addr = <-d.addrCh:
		case <-time.After(5 * time.Second):
			d.t.Fatal("daemon did not listen")
		}
	}
	return d.addr
}

func (d *mockDaemon) identity() string {
	return readIdentity(d.t, filepath.Join(d.dir, config.IdentityFileName))
}

// stop cancels the daemon and returns its exit code (-1 if it had stopped already).
func (d *mockDaemon) stop() int {
	d.t.Helper()
	d.cancel()
	select {
	case code, ok := <-d.done:
		if !ok {
			return -1
		}
		close(d.done)
		return code
	case <-time.After(10 * time.Second):
		d.t.Fatal("daemon did not stop")
		return -1
	}
}

// expectServing dials the API and expects the connection to stay open (the server waits for the
// client's hello), unlike a refused one.
func expectServing(t *testing.T, addr string) {
	t.Helper()
	c, err := net.Dial("tcp4", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	var b [1]byte
	_, err = c.Read(b[:])
	if ne, ok := err.(net.Error); !ok || !ne.Timeout() {
		t.Fatalf("connection not held open: %v", err)
	}
}

// TestDaemonWaitsForMAC starts with no MAC address: charge control runs at once, the API refuses
// connections quickly, and starts serving once wlan0 comes up (SPEC §9.7).
func TestDaemonWaitsForMAC(t *testing.T) {
	f := newFakeNet(t)
	d := startMockDaemon(t, f.host(), "127.0.0.1:0", "")
	waitFor(t, func() bool { return strings.Contains(d.logs.String(), "EV-Zero daemon started (mode=Off, mock=yes)") })
	if !strings.Contains(d.logs.String(), "ESPHome API waits for a MAC address (wlan0 not up yet; charge control is running)") {
		t.Fatalf("no waiting message:\n%s", d.logs.String())
	}
	// Charge control and the control socket work meanwhile.
	if reply, isErr, err := ctrl.Request(d.sock, "on"); err != nil || isErr {
		t.Fatalf("on: %q %v", reply, err)
	}
	addr := d.apiAddr()
	for range 3 {
		expectRefused(t, addr)
	}
	if strings.Contains(d.logs.String(), "ESPHome Noise API listening") {
		t.Fatal("API serving without a MAC")
	}

	f.iface("wlan0", permMAC, "0")
	waitFor(t, func() bool { return strings.Contains(d.logs.String(), "(mac="+permMAC+")") })
	expectServing(t, addr)
	if got := d.identity(); got != identityContent(permMAC) {
		t.Errorf("identity file %q", got)
	}
	if code := d.stop(); code != 0 {
		t.Errorf("exit code %d", code)
	}
	out := d.logs.String()
	if strings.Count(out, "ESPHome API waits for a MAC address") != 1 || strings.Contains(out, "next restart") {
		t.Errorf("log:\n%s", out)
	}
}

// TestDaemonStopsWhileWaitingForMAC: a shutdown before any MAC appears is clean and frees the port.
func TestDaemonStopsWhileWaitingForMAC(t *testing.T) {
	d := startMockDaemon(t, newFakeNet(t).host(), "127.0.0.1:0", "")
	waitFor(t, func() bool { return strings.Contains(d.logs.String(), "ESPHome API waits for a MAC address") })
	addr := d.apiAddr()
	if code := d.stop(); code != 0 {
		t.Errorf("exit code %d", code)
	}
	if c, err := net.Dial("tcp4", addr); err == nil {
		c.Close()
		t.Error("API port still open after shutdown")
	}
	if !strings.Contains(d.logs.String(), "charge stopped (board confirmed duty 0)") {
		t.Errorf("log:\n%s", d.logs.String())
	}
	if d.identity() != "" {
		t.Error("identity file written")
	}
}

// TestDaemonSavedMACThenPermanent: with wlan0 randomised the saved MAC is used; once wlan0's
// permanent address shows up it is saved for the next start, and the running API keeps its MAC.
func TestDaemonSavedMACThenPermanent(t *testing.T) {
	f := newFakeNet(t)
	f.iface("wlan0", randMAC, "3")
	d := startMockDaemon(t, f.host(), "127.0.0.1:0", savedMAC)
	waitFor(t, func() bool { return strings.Contains(d.logs.String(), "(mac="+savedMAC+")") })
	if !strings.Contains(d.logs.String(), "using the saved "+savedMAC) || strings.Contains(d.logs.String(), "ESPHome API waits") {
		t.Fatalf("log:\n%s", d.logs.String())
	}
	f.setPerm(permMAC)
	waitFor(t, func() bool { return strings.Contains(d.logs.String(), "until the next restart") })
	out := d.logs.String()
	if !strings.Contains(out, "Home Assistant will see a new device") || !strings.Contains(out, "the ESPHome API keeps "+savedMAC) {
		t.Errorf("log:\n%s", out)
	}
	if got := d.identity(); got != identityContent(permMAC) {
		t.Errorf("identity file %q", got)
	}
	expectServing(t, d.apiAddr())
	if code := d.stop(); code != 0 {
		t.Errorf("exit code %d", code)
	}
}

func TestDaemonPortClash(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	d := startMockDaemon(t, newFakeNet(t).host(), ln.Addr().String(), "")
	if code := d.stop(); code != 1 {
		t.Errorf("exit code %d", code)
	}
	if out := d.logs.String(); !strings.Contains(out, "ESPHome API:") || strings.Contains(out, "EV-Zero daemon started") {
		t.Errorf("log:\n%s", out)
	}
}

func TestDaemonBadKeyExits1(t *testing.T) {
	captureLogs(t)
	dir := t.TempDir()
	t.Setenv("CREDENTIALS_DIRECTORY", "")
	o := daemonOptions{hwOptions: hwOptions{mock: true}, listen: "127.0.0.1:0", keyPath: writeKey(t, dir, "k", "nope", 0o600), statePath: filepath.Join(dir, "s")}
	if code := runDaemon(context.Background(), o); code != 1 {
		t.Errorf("code %d", code)
	}
}

// TestF3_DaemonMockBackfillAndConfirm exercises live half-hour block recording, backfill_pending
// reporting, CLI confirm, shutdown flush, and reload durability in mock daemon mode.
func TestF3_DaemonMockBackfillAndConfirm(t *testing.T) {
	logs := captureLogs(t)
	dir := t.TempDir()
	key := writeKey(t, dir, "key", base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32))+"\n", 0o600)
	t.Setenv("CREDENTIALS_DIRECTORY", "")
	t.Setenv("NOTIFY_SOCKET", "")
	sock := filepath.Join(dir, "c.sock")
	clk := &testClock{}
	o := daemonOptions{
		hwOptions:     hwOptions{mock: true},
		listen:        "127.0.0.1:0",
		keyPath:       key,
		statePath:     filepath.Join(dir, "state"),
		sockPath:      sock,
		mockFreshBoot: true,
		now:           clk.now,
		tick:          100 * time.Millisecond,
	}

	startOnce := func() (context.CancelFunc, <-chan int) {
		logs.Reset()
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan int, 1)
		go func() { done <- runDaemon(ctx, o) }()
		waitFor(t, func() bool { return strings.Contains(logs.String(), "EV-Zero daemon started (mode=") })
		waitFor(t, func() bool { _, err := os.Stat(sock); return err == nil })
		return cancel, done
	}

	cancel, done := startOnce()
	const lim = 5 * time.Second
	ok := func(req string) string {
		t.Helper()
		reply, isErr, err := ctrl.Request(sock, req)
		if err != nil || isErr {
			t.Fatalf("%s: err=%v reply=%q", req, err, reply)
		}
		return reply
	}

	// Charge across two half-hours (10:00 and 10:30). Always set mock clock before mock sync.
	for _, req := range []string{"mock clock=2030-01-01T10:20:00Z", "mock sync", "smart",
		"dispatch 2030-01-01T10:00:00Z/2030-01-01T12:00:00Z", "mock charge"} {
		ok(req)
	}
	clk.advance(16 * time.Second)
	waitStatus(t, sock, "applied_charging:   yes", lim)
	clk.advance(10 * time.Second)
	waitFor(t, func() bool {
		st, _, _ := ctrl.Request(sock, "status")
		return !strings.Contains(st, "energy_total:       0.000 kWh")
	})

	ok("mock clock=2030-01-01T10:30:10Z")
	waitStatus(t, sock, "backfill_pending:   1 (oldest 2030-01-01T10:00:00Z)", lim)
	before := ok("status")
	clk.advance(10 * time.Second)
	waitFor(t, func() bool {
		st, _, _ := ctrl.Request(sock, "status")
		return st != before && !strings.Contains(st, "block:              none")
	})
	ok("mock clock=2030-01-01T11:00:10Z")
	waitStatus(t, sock, "backfill_pending:   2 (oldest 2030-01-01T10:00:00Z)", lim)

	// Confirm the first block via CLI client command.
	code, out, stderr := runCLI(t, "confirm", "--sock", sock, "2030-01-01T10:00:00Z")
	if code != 0 || out != "OK confirmed (1 unconfirmed remaining)\n" {
		t.Fatalf("confirm 1: code=%d out=%q err=%q", code, out, stderr)
	}
	waitStatus(t, sock, "backfill_pending:   1 (oldest 2030-01-01T10:30:00Z)", lim)

	// Clean stop flushes pending confirmation to halfhour.log.
	cancel()
	if code := <-done; code != 0 {
		t.Fatalf("first daemon exit %d", code)
	}
	logPath := filepath.Join(dir, config.BlockLogFileName)
	entries, info, err := state.ReadBlockLog(logPath)
	if err != nil || len(entries) != 2 || info.Unconfirmed != 1 || entries[0].Confirmed == 0 || entries[1].Confirmed != 0 {
		t.Fatalf("disk after stop 1: info=%+v entries=%+v err=%v", info, entries, err)
	}

	// Restart daemon: only the 10:30 block remains unconfirmed.
	cancel, done = startOnce()
	ok("mock clock=2030-01-01T11:05:00Z")
	ok("mock sync")
	waitStatus(t, sock, "clock_synced:       yes", lim)
	waitStatus(t, sock, "backfill_pending:   1 (oldest 2030-01-01T10:30:00Z)", lim)
	if reply := ok("confirm 2030-01-01T10:30:00Z"); reply != "OK confirmed (0 unconfirmed remaining)\n" {
		t.Fatalf("confirm 2: %q", reply)
	}
	cancel()
	if code := <-done; code != 0 {
		t.Fatalf("second daemon exit %d", code)
	}
	entries, info, err = state.ReadBlockLog(logPath)
	if err != nil || info.Unconfirmed != 0 || entries[1].Confirmed == 0 {
		t.Fatalf("disk after stop 2: info=%+v entries=%+v err=%v", info, entries, err)
	}
}

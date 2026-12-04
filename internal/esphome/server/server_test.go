// SPDX-License-Identifier: MIT

package server

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/Picardas/ev-zero/internal/config"
	"github.com/Picardas/ev-zero/internal/esphome/apipb"
	"github.com/Picardas/ev-zero/internal/esphome/entities"
	"github.com/Picardas/ev-zero/internal/logx"
	"github.com/Picardas/ev-zero/internal/model"
)

// TestMain disables per-call-site rate limiting, so every test sees every warning.
func TestMain(m *testing.M) {
	limitedf = func(l logx.Level, format string, a ...any) {
		switch l {
		case logx.Error:
			logx.Errorf(format, a...)
		case logx.Warn:
			logx.Warnf(format, a...)
		case logx.Info:
			logx.Infof(format, a...)
		default:
			logx.Debugf(format, a...)
		}
	}
	logx.SetOutput(io.Discard)
	os.Exit(m.Run())
}

func TestHelloDeviceInfoListEntities(t *testing.T) {
	e := start(t, nil)
	c := e.connect(testPSK)
	if want := "\x01ev-zero\x00020000000001\x00"; string(c.hello) != want {
		t.Fatalf("server hello %q", c.hello)
	}
	e.logs.waitLog(t, "ev-zero[INF]: Home Assistant Noise session established")
	if e.srv.Sessions() != 1 {
		t.Fatalf("Sessions() = %d", e.srv.Sessions())
	}

	// HA 2026 sends Hello fields newer than api.proto 2025.7.5; they must be skipped.
	hello, _ := proto.Marshal(&apipb.HelloRequest{ClientInfo: "Home Assistant", ApiVersionMajor: 1, ApiVersionMinor: 14})
	hello = protowire.AppendTag(hello, 99, protowire.BytesType)
	hello = protowire.AppendString(hello, "future")
	hello = protowire.AppendTag(hello, 100, protowire.Fixed64Type)
	hello = protowire.AppendFixed64(hello, 7)
	for i := 0; i < 2; i++ { // repeated Hellos are answered too
		c.sendRaw(1, hello)
		hr := c.expect(&apipb.HelloResponse{}).(*apipb.HelloResponse)
		if hr.ApiVersionMajor != 1 || hr.ApiVersionMinor != 10 || hr.ServerInfo != "EV-Zero 0.0.0-test" || hr.Name != "ev-zero" {
			t.Fatalf("HelloResponse %v", hr)
		}
	}
	c.send(&apipb.ConnectRequest{Password: "ignored"})
	if cr := c.expect(&apipb.ConnectResponse{}).(*apipb.ConnectResponse); cr.InvalidPassword {
		t.Fatal("invalid_password set")
	}

	c.send(&apipb.DeviceInfoRequest{})
	di := c.expect(&apipb.DeviceInfoResponse{}).(*apipb.DeviceInfoResponse)
	want := &apipb.DeviceInfoResponse{
		Name: "ev-zero", MacAddress: "02:00:00:00:00:01", EsphomeVersion: "0.0.0-test",
		CompilationTime: "2026-11-28T00:00:00Z", Model: "EO Mini Pro 2", Manufacturer: "EV-Zero",
		FriendlyName: "EO Mini Pro 2", ApiEncryptionSupported: true,
	}
	if !proto.Equal(di, want) {
		t.Fatalf("DeviceInfo\n got %v\nwant %v", di, want)
	}

	c.send(&apipb.ListEntitiesRequest{})
	keys := map[uint32]bool{}
	actions := 0
	for {
		m := c.must(2 * time.Second)
		if _, ok := m.(*apipb.ListEntitiesDoneResponse); ok {
			break
		}
		if sv, ok := m.(*apipb.ListEntitiesServicesResponse); ok {
			if actions >= len(entities.Actions()) || !proto.Equal(sv, entities.Actions()[actions]) {
				t.Fatalf("bad action entry %v", sv)
			}
			actions++
			continue
		}
		r := m.ProtoReflect()
		fd := r.Descriptor().Fields()
		key := uint32(r.Get(fd.ByName("key")).Uint())
		ent := entities.ByKey(key)
		if ent == nil || !proto.Equal(m, ent.ListMessage("GBP")) || keys[key] {
			t.Fatalf("bad list entry %T %v", m, m)
		}
		keys[key] = true
	}
	if len(keys) != 54 {
		t.Fatalf("listed %d entities, want 54", len(keys))
	}
	if actions != 2 {
		t.Fatalf("listed %d actions, want 2", actions)
	}

	c.send(&apipb.PingRequest{})
	c.expect(&apipb.PingResponse{})
	c.send(&apipb.PingResponse{}) // counts as traffic, no reply
	c.silent(50 * time.Millisecond)

	c.send(&apipb.DisconnectRequest{})
	c.expect(&apipb.DisconnectResponse{})
	closedWithin(t, c.conn, 2*time.Second)
	waitFor(t, "session count 0", func() bool { return e.srv.Sessions() == 0 })
}

func TestUnknownAndMalformed(t *testing.T) {
	e := start(t, nil)
	c := e.connectHello()
	for _, typ := range []uint16{34, 36, 38, 41, 124, 125, 2, 999} {
		c.sendRaw(typ, nil)
		e.logs.waitLog(t, "ev-zero[DBG]: ignoring unknown ESPHome msg type "+strconv.Itoa(int(typ)))
	}
	// Truncated varint in a SelectCommand: ignored with its type and size, not its contents.
	c.sendRaw(54, []byte{0x12, 0x05, 'O', 'n'})
	e.logs.waitLog(t, "ev-zero[DBG]: ignoring malformed ESPHome msg type 54 (4 bytes)")
	c.silent(50 * time.Millisecond)
	c.send(&apipb.PingRequest{})
	c.expect(&apipb.PingResponse{})
	if len(e.ctl.commands()) != 0 {
		t.Fatal("malformed message reached the controller")
	}
}

func TestSubscribeAndCommands(t *testing.T) {
	e := start(t, nil)
	c := e.connectHello()
	other := e.connectHello()
	states := c.subscribe()
	other.subscribe()
	if len(states) != 52 {
		t.Fatalf("%d states, want 52", len(states))
	}
	if m := states[entities.KeyChargeMode].(*apipb.SelectStateResponse); m.State != "Off" || m.MissingState {
		t.Fatalf("charge mode %v", m)
	}
	if m := states[entities.KeyTimer1Start].(*apipb.TimeStateResponse); m.Hour != 0 || m.Minute != 30 {
		t.Fatalf("timer 1 start %v", m)
	}
	if _, ok := states[entities.KeyResetBridge]; ok {
		t.Fatal("button has a state")
	}

	type step struct {
		name string
		cmd  proto.Message
		want model.Command // nil: rejected before the controller
		push proto.Message
	}
	steps := []step{
		{"mode Timer", &apipb.SelectCommandRequest{Key: entities.KeyChargeMode, State: "Timer"}, model.SetMode{Mode: model.ModeTimer},
			&apipb.SelectStateResponse{Key: entities.KeyChargeMode, State: "Timer"}},
		{"mode lowercase", &apipb.SelectCommandRequest{Key: entities.KeyChargeMode, State: "on"}, nil,
			&apipb.SelectStateResponse{Key: entities.KeyChargeMode, State: "Timer"}},
		{"t1 enable", &apipb.SwitchCommandRequest{Key: entities.KeyTimer1Enabled, State: true}, model.SetTimerEnabled{Index: 0, Enabled: true},
			&apipb.SwitchStateResponse{Key: entities.KeyTimer1Enabled, State: true}},
		{"t2 start", &apipb.TimeCommandRequest{Key: entities.KeyTimer2Start, Hour: 23, Minute: 15, Second: 42}, model.SetTimerStart{Index: 1, Minute: 23*60 + 15},
			&apipb.TimeStateResponse{Key: entities.KeyTimer2Start, Hour: 23, Minute: 15}},
		{"t2 end bad", &apipb.TimeCommandRequest{Key: entities.KeyTimer2End, Hour: 24}, nil,
			&apipb.TimeStateResponse{Key: entities.KeyTimer2End}},
		{"voltage", &apipb.NumberCommandRequest{Key: entities.KeyVoltageCorrection, State: 101.5}, model.SetVoltageCorrection{Percent: 101.5},
			&apipb.NumberStateResponse{Key: entities.KeyVoltageCorrection, State: 101.5}},
		{"voltage NaN", &apipb.NumberCommandRequest{Key: entities.KeyVoltageCorrection, State: float32(math.NaN())}, nil,
			&apipb.NumberStateResponse{Key: entities.KeyVoltageCorrection, State: 101.5}},
		{"delay off", &apipb.SwitchCommandRequest{Key: entities.KeyRandomStartDelay}, model.SetRandomStartDelay{},
			&apipb.SwitchStateResponse{Key: entities.KeyRandomStartDelay}},
	}
	n := 0
	for _, s := range steps {
		c.send(s.cmd)
		for _, cl := range []*client{c, other} {
			got := cl.must(2 * time.Second)
			if !proto.Equal(got, s.push) {
				t.Fatalf("%s: push %T %v, want %v", s.name, got, got, s.push)
			}
		}
		if s.want != nil {
			n++
			cmds := e.ctl.commands()
			if len(cmds) != n || cmds[n-1] != s.want {
				t.Fatalf("%s: controller got %v", s.name, cmds)
			}
		}
	}
	// A command the controller rejects still pushes; the button has no state, so nothing comes.
	e.ctl.mu.Lock()
	e.ctl.reject = errors.New("busy")
	e.ctl.mu.Unlock()
	c.send(&apipb.SwitchCommandRequest{Key: entities.KeyTimer2Enabled, State: true})
	if got := c.expect(&apipb.SwitchStateResponse{}).(*apipb.SwitchStateResponse); got.State {
		t.Fatalf("rejected switch pushed %v", got)
	}
	e.logs.waitLog(t, "ev-zero[INF]: Home Assistant command rejected: busy")
	c.send(&apipb.ButtonCommandRequest{Key: entities.KeyResetBridge})
	c.send(&apipb.SwitchCommandRequest{Key: 0x9999, State: true})
	c.silent(100 * time.Millisecond)
	if cmds := e.ctl.commands(); cmds[len(cmds)-1] != (model.ResetBridge{}) {
		t.Fatalf("button: %v", cmds)
	}
	// Restart reaches the controller as Reboot, naming the authenticated client (SPEC §8.8), and
	// pushes nothing, rejected or not.
	e.ctl.mu.Lock()
	e.ctl.reject = nil
	e.ctl.mu.Unlock()
	c.send(&apipb.ButtonCommandRequest{Key: entities.KeyRestart})
	c.silent(100 * time.Millisecond)
	if cmds := e.ctl.commands(); cmds[len(cmds)-1] != (model.Reboot{From: "Home Assistant 127.0.0.1"}) {
		t.Fatalf("restart: %v", cmds)
	}
	// Subscribing again re-sends everything.
	if got := c.subscribe(); len(got) != 52 {
		t.Fatal("re-subscribe")
	}
}

func TestPushPolicy(t *testing.T) {
	e := start(t, nil)
	c := e.connectHello()
	c.subscribe()
	upd := func(fn func(*model.Snapshot)) { e.ctl.update(fn) }
	e.clock.add(config.SensorMinInterval) // the subscribe dump counts as a push

	// Below published precision (1 decimal): nothing.
	upd(func(s *model.Snapshot) { s.VoltageV = 241.04 })
	c.silent(100 * time.Millisecond)
	// At precision: pushed (first change, no recent push).
	upd(func(s *model.Snapshot) { s.VoltageV = 241.3 })
	if m := c.expect(&apipb.SensorStateResponse{}).(*apipb.SensorStateResponse); m.Key != entities.KeyMainsVoltage {
		t.Fatalf("got %v", m)
	}
	// Within 1 s: held back; after 1 s, the next snapshot carries it.
	upd(func(s *model.Snapshot) { s.VoltageV = 242 })
	c.silent(100 * time.Millisecond)
	e.clock.add(config.SensorMinInterval)
	upd(func(s *model.Snapshot) {})
	if m := c.expect(&apipb.SensorStateResponse{}).(*apipb.SensorStateResponse); m.Key != entities.KeyMainsVoltage || m.State != 242 {
		t.Fatalf("got %v", m)
	}
	// Booleans and text go at once, even within the sensor interval.
	upd(func(s *model.Snapshot) { s.ChargerState = 9; s.VoltageV = 243 })
	got := map[uint32]proto.Message{}
	for i := 0; i < 4; i++ { // charger_state, cable_connected, vehicle_connected, status
		m := c.must(time.Second)
		got[stateKey(t, m)] = m
	}
	if got[entities.KeyChargerState].(*apipb.TextSensorStateResponse).State != "car-connected-start" ||
		got[entities.KeyStatus].(*apipb.TextSensorStateResponse).State != "Plugged in · charging off" ||
		!got[entities.KeyCableConnected].(*apipb.BinarySensorStateResponse).State ||
		!got[entities.KeyVehicleConnected].(*apipb.BinarySensorStateResponse).State {
		t.Fatalf("got %v", got)
	}
	c.silent(100 * time.Millisecond) // voltage still rate-limited
	// Missing transitions are immediate, even for rate-limited sensors.
	upd(func(s *model.Snapshot) { s.ControllerConnected = false })
	missing := 0
	for i := 0; i < 16; i++ { // 14 board-derived entities, controller_connected and status
		m := c.must(time.Second)
		if f := m.ProtoReflect().Descriptor().Fields().ByName("missing_state"); f != nil && m.ProtoReflect().Get(f).Bool() {
			missing++
		}
	}
	if missing != 14 {
		t.Fatalf("%d missing pushes, want 14", missing)
	}
	c.silent(100 * time.Millisecond)
	// Slow sensors: 30 s.
	e.clock.add(5 * time.Second)
	upd(func(s *model.Snapshot) { s.CPUTempC = 30 })
	c.silent(100 * time.Millisecond)
	e.clock.add(config.SlowSensorInterval)
	upd(func(s *model.Snapshot) {})
	if m := c.expect(&apipb.SensorStateResponse{}).(*apipb.SensorStateResponse); m.Key != entities.KeyCPUTemperature || m.State != 30 {
		t.Fatalf("got %v", m)
	}
	// A stale snapshot (older At) is not pushed.
	upd(func(s *model.Snapshot) { s.At = s.At.Add(-time.Hour); s.ClockTrusted = false })
	c.silent(100 * time.Millisecond)
}

func TestPlaintextProbe(t *testing.T) {
	e := start(t, nil)
	for _, in := range []string{"00130a0f0a0e486f6d6520417373697374616e741001180a", "0002010a00", "00"} {
		conn := e.dial()
		b, _ := hex.DecodeString(in)
		conn.Write(b)
		conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		got, _ := io.ReadAll(conn)
		conn.Close()
		if hex.EncodeToString(got) != "01001401456e6372797074696f6e207265717569726564" {
			t.Fatalf("%s: reply %x", in, got)
		}
	}
	e.logs.waitLog(t, "ev-zero[INF]: plaintext probe received; signaling encryption required")
}

func TestBadFrames(t *testing.T) {
	e := start(t, nil)
	for _, c := range []struct{ in, log string }{
		{"020000", "rejecting invalid client frame (preamble=0x02 len=0)"},
		{"01ffff", "rejecting invalid client frame (preamble=0x01 len=65535)"},
		{"010801", "rejecting invalid client frame (preamble=0x01 len=2049)"},
	} {
		conn := e.dial()
		b, _ := hex.DecodeString(c.in)
		conn.Write(b)
		conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		if got, _ := io.ReadAll(conn); len(got) != 0 {
			t.Fatalf("%s: got %x", c.in, got)
		}
		e.logs.waitLog(t, "ev-zero[WRN]: "+c.log)
	}
	// After the handshake: an oversize frame and a frame that fails to decrypt both close.
	cl := e.connectHello()
	cl.conn.Write([]byte{1, 0x08, 0x01})
	closedWithin(t, cl.conn, 2*time.Second)
	e.logs.waitLog(t, "len=2049)")
	cl = e.connectHello()
	cl.conn.Write([]byte{1, 0, 20, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20})
	closedWithin(t, cl.conn, 2*time.Second)
	e.logs.waitLog(t, "ev-zero[WRN]: Noise frame decrypt/length failure")
}

func TestHandshakeRejects(t *testing.T) {
	e := start(t, nil)
	// Short and non-zero-first-byte handshake frames get "Invalid handshake frame" (SPEC §9.3).
	for _, in := range []string{"0100000100050061626364", "010000010031" + "01" + strings.Repeat("00", 48)} {
		conn := e.dial()
		b, _ := hex.DecodeString(in)
		conn.Write(b)
		conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		got, _ := io.ReadAll(conn)
		conn.Close()
		want := "0100160165762d7a65726f0030323030303030303030303100" + "01001801496e76616c69642068616e647368616b65206672616d65"
		if hex.EncodeToString(got) != want {
			t.Fatalf("%s:\n got %x", in, got)
		}
	}
}

func TestWrongKeyAndBackoff(t *testing.T) {
	e := start(t, nil)
	bad := testPSK
	bad[0] ^= 0xFF
	for i := 0; i < config.BackoffFailures; i++ {
		conn := e.dial()
		_, err := handshake(conn, bad)
		conn.Close() // as HA does after a reject; the server lingers until then
		if err == nil || !strings.Contains(err.Error(), `"\x01Handshake MAC failure"`) {
			t.Fatalf("attempt %d: %v", i, err)
		}
	}
	e.logs.waitLog(t, "ev-zero[WRN]: Noise handshake MAC failure")
	e.logs.waitLog(t, "after 3 handshake MAC failures")
	// Now refused outright, even with the right key: no server hello at all.
	conn := e.dial()
	conn.Write([]byte{1, 0, 0})
	conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if got, _ := io.ReadAll(conn); len(got) != 0 {
		t.Fatalf("blocked address got %x", got)
	}
	e.clock.add(config.BackoffDuration)
	e.connectHello()
}

func TestBackoffTable(t *testing.T) {
	var b backoffTable
	t0 := time.Unix(0, 0)
	ip := func(i int) netip.Addr { return netip.AddrFrom4([4]byte{192, 0, 2, byte(i)}) }
	// Failures spread over more than the window never block.
	for i := 0; i < 5; i++ {
		if b.fail(ip(1), t0.Add(time.Duration(i)*31*time.Second)) {
			t.Fatal("blocked on spread failures")
		}
	}
	if !b.fail(ip(1), t0.Add(4*31*time.Second+time.Second)) || !b.blocked(ip(1), t0.Add(5*31*time.Second)) {
		t.Fatal("not blocked after 3 failures in the window")
	}
	if b.blocked(ip(1), t0.Add(4*31*time.Second+time.Second+config.BackoffDuration)) {
		t.Fatal("still blocked after the backoff")
	}
	// The table never exceeds its size, and blocking entries survive eviction.
	for i := 2; i < 40; i++ {
		b.fail(ip(i), t0.Add(150*time.Second))
	}
	if len(b.entries) != config.BackoffTableSize {
		t.Fatalf("table size %d", len(b.entries))
	}
	if !b.blocked(ip(1), t0.Add(5*31*time.Second)) {
		t.Fatal("blocking entry evicted")
	}
}

func TestSessionAndHandshakeLimits(t *testing.T) {
	e := start(t, nil)
	// Two connections stuck in the handshake fill the handshake slots.
	h1, h2 := e.dial(), e.dial()
	waitFor(t, "2 handshakes", func() bool { e.srv.mu.Lock(); defer e.srv.mu.Unlock(); return e.srv.handshakes == 2 })
	_, err := handshake(e.dial(), testPSK)
	if err == nil {
		t.Fatal("third concurrent handshake accepted")
	}
	e.logs.waitLog(t, "ev-zero[WRN]: rejecting connection: 2 handshakes in progress")
	h1.Close()
	h2.Close()
	waitFor(t, "handshakes released", func() bool { e.srv.mu.Lock(); defer e.srv.mu.Unlock(); return len(e.srv.conns) == 0 })

	a, b, c := e.connectHello(), e.connectHello(), e.connectHello()
	if e.srv.Sessions() != 3 {
		t.Fatalf("Sessions() = %d", e.srv.Sessions())
	}
	if _, err := handshake(e.dial(), testPSK); err == nil {
		t.Fatal("4th session accepted")
	}
	e.logs.waitLog(t, "ev-zero[WRN]: rejecting connection: max 3 clients reached")
	for _, cl := range []*client{a, b, c} {
		cl.send(&apipb.PingRequest{})
		cl.expect(&apipb.PingResponse{})
	}
	a.conn.Close()
	waitFor(t, "slot freed", func() bool { return e.srv.Sessions() == 2 })
	e.connectHello()
}

func TestHandshakeTimeout(t *testing.T) {
	e := start(t, func(s *Server) { s.t.handshake = 150 * time.Millisecond })
	conn := e.dial()
	t0 := time.Now()
	closedWithin(t, conn, 2*time.Second)
	if d := time.Since(t0); d < 100*time.Millisecond {
		t.Fatalf("closed after %s", d)
	}
	e.logs.waitLog(t, "ev-zero[INF]: closing client: Noise handshake timeout")
	// A slow client hello also counts against the same deadline from accept.
	conn = e.dial()
	time.Sleep(50 * time.Millisecond)
	conn.Write([]byte{1, 0, 0})
	closedWithin(t, conn, 2*time.Second)
}

func TestKeepalive(t *testing.T) {
	e := start(t, func(s *Server) {
		s.t.pingAfter = 150 * time.Millisecond
		s.t.idleClose = 400 * time.Millisecond
	})
	// A silent client is pinged, then closed.
	c := e.connectHello()
	t0 := time.Now()
	c.expect(&apipb.PingRequest{})
	if d := time.Since(t0); d < 100*time.Millisecond {
		t.Fatalf("pinged after %s", d)
	}
	closedWithin(t, c.conn, 2*time.Second)
	if d := time.Since(t0); d < 350*time.Millisecond {
		t.Fatalf("closed after %s", d)
	}
	e.logs.waitLog(t, "ev-zero[INF]: closing idle Home Assistant client")

	// A client that answers stays open well past the idle limit.
	c = e.connectHello()
	end := time.Now().Add(time.Second)
	pings := 0
	for time.Now().Before(end) {
		m, err := c.recv(time.Second)
		if err != nil {
			t.Fatalf("closed while answering pings: %v", err)
		}
		if _, ok := m.(*apipb.PingRequest); ok {
			pings++
			c.send(&apipb.PingResponse{})
		}
	}
	if pings < 3 {
		t.Fatalf("%d pings in 1 s", pings)
	}
}

func TestSendQueueOverflow(t *testing.T) {
	e := start(t, nil)
	c := e.connectHello()
	c.send(&apipb.SubscribeLogsRequest{Level: apipb.LogLevel_LOG_LEVEL_VERY_VERBOSE})
	waitFor(t, "log subscriber", func() bool { e.srv.mu.Lock(); defer e.srv.mu.Unlock(); return e.srv.logSubs == 1 })
	// The client stops reading; flood logs until the queue overflows and the session closes.
	big := strings.Repeat("x", 1000)
	deadline := time.Now().Add(10 * time.Second)
	for e.srv.Sessions() == 1 && time.Now().Before(deadline) {
		for i := 0; i < 100; i++ {
			logx.Debugf("flood %s", big)
		}
		time.Sleep(time.Millisecond)
	}
	if e.srv.Sessions() != 0 {
		t.Fatal("session survived queue overflow")
	}
	e.logs.waitLog(t, "send queue full")
}

func TestShutdownSendsDisconnect(t *testing.T) {
	e := start(t, nil)
	c := e.connectHello()
	pending := e.dial() // still handshaking: just closed
	e.cancel()
	c.expect(&apipb.DisconnectRequest{})
	closedWithin(t, c.conn, 2*time.Second)
	closedWithin(t, pending, 2*time.Second)
	select {
	case err := <-e.done:
		if err != nil {
			t.Fatalf("Serve: %v", err)
		}
		e.done <- nil
	case <-time.After(3 * time.Second):
		t.Fatal("Serve did not return")
	}
	if e.ctl.subscribers() != 0 {
		t.Fatal("snapshot subscription leaked")
	}
}

// TestDeterministicVectorOverTCP runs the server itself against the vector (SPEC §9.3).
func TestDeterministicVectorOverTCP(t *testing.T) {
	var v struct {
		PSK, ServerPriv string
		Wire            []struct{ Hex string }
	}
	raw := readVector(t, "noise-handshake-deterministic.json")
	var j map[string]json.RawMessage
	json.Unmarshal(raw, &j)
	json.Unmarshal(j["psk_hex"], &v.PSK)
	json.Unmarshal(j["server_ephemeral_private_hex"], &v.ServerPriv)
	json.Unmarshal(j["wire"], &v.Wire)
	psk, _ := hex.DecodeString(v.PSK)
	priv, _ := hex.DecodeString(v.ServerPriv)
	var k [32]byte
	copy(k[:], psk)
	logx.SetOutput(io.Discard)
	ctl := newFake()
	srv := New(ctl, testID, k)
	srv.rng = func() io.Reader { return bytes.NewReader(priv) }
	ln, _ := net.Listen("tcp4", "127.0.0.1:0")
	done := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	go func() { srv.Serve(ctx, ln); close(done) }()
	defer func() { cancel(); <-done; logx.SetSink(nil) }()

	conn, err := net.Dial("tcp4", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	w := func(i int) []byte { b, _ := hex.DecodeString(v.Wire[i].Hex); return b }
	conn.Write(append(w(0), w(1)...))
	want := append(w(2), w(3)...)
	got := make([]byte, len(want))
	conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := io.ReadFull(conn, got); err != nil || !bytes.Equal(got, want) {
		t.Fatalf("handshake\n got %x\nwant %x (%v)", got, want, err)
	}
	conn.Write(w(4))
	got = make([]byte, len(w(5)))
	if _, err := io.ReadFull(conn, got); err != nil || !bytes.Equal(got, w(5)) {
		t.Fatalf("HelloResponse\n got %x\nwant %x (%v)", got, w(5), err)
	}
}

// readVector reads a test vector from docs/reference/test-vectors.
func readVector(t testing.TB, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", "reference", "test-vectors", name))
	if err != nil {
		t.Fatalf("read test vector: %v", err)
	}
	return b
}

func TestSetMAC(t *testing.T) {
	const mac = "02:00:00:00:00:05"
	e := start(t, func(s *Server) {
		if err := s.SetMAC(mac); err != nil {
			t.Errorf("SetMAC before Serve: %v", err)
		}
	})
	c := e.connect(testPSK)
	if want := "\x01ev-zero\x00020000000005\x00"; string(c.hello) != want {
		t.Fatalf("server hello %q", c.hello)
	}
	e.logs.waitLog(t, "(mac="+mac+")")
	c.send(&apipb.HelloRequest{ClientInfo: "test", ApiVersionMajor: 1, ApiVersionMinor: 10})
	c.expect(&apipb.HelloResponse{})
	c.send(&apipb.DeviceInfoRequest{})
	if di := c.expect(&apipb.DeviceInfoResponse{}).(*apipb.DeviceInfoResponse); di.MacAddress != mac {
		t.Errorf("DeviceInfo mac %q", di.GetMacAddress())
	}
	if err := e.srv.SetMAC(config.MockMAC); err == nil {
		t.Error("SetMAC after Serve succeeded")
	}
	if e.srv.id.MAC != mac {
		t.Errorf("MAC changed to %q", e.srv.id.MAC)
	}
}

func execute(key uint32, starts, ends []string) *apipb.ExecuteServiceRequest {
	return &apipb.ExecuteServiceRequest{Key: key, Args: []*apipb.ExecuteServiceArgument{
		{StringArray: starts}, {StringArray: ends}}}
}

func TestF1_7_SetDispatches(t *testing.T) {
	e := start(t, nil)
	c := e.connectHello()
	c.subscribe()
	starts := []string{"2026-12-03T13:00:00+01:00", "2026-12-02T23:30:00+00:00"}
	ends := []string{"2026-12-03T13:30:00+01:00", "2026-12-03T00:30:00Z"}
	e.clock.add(config.SensorMinInterval) // the sensor was pushed on subscribe; let the next push through
	c.send(execute(entities.KeySetDispatches, starts, ends))
	list, err := model.NewDispatchList([]model.Window{{Start: 1796299200, End: 1796301000}, {Start: 1796254200, End: 1796257800}})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "SetDispatches", func() bool { return len(e.ctl.commands()) == 1 })
	if cmd := e.ctl.commands()[0]; cmd != (model.SetDispatches{List: list}) {
		t.Fatalf("controller got %v", cmd)
	}
	pushes := func(want ...uint32) map[uint32]proto.Message {
		got := map[uint32]proto.Message{}
		for i := 0; i < 10; i++ {
			m := c.must(2 * time.Second)
			got[stateKey(t, m)] = m
			ok := true
			for _, k := range want {
				_, have := got[k]
				ok = ok && have
			}
			if ok {
				return got
			}
		}
		t.Fatalf("pushes %v do not include %v", got, want)
		return nil
	}
	got := pushes(entities.KeyNextDispatchStart, entities.KeyDispatchWindows)
	if m := got[entities.KeyNextDispatchStart].(*apipb.TextSensorStateResponse); m.State != "2026-12-02T23:30:00Z" || m.MissingState {
		t.Errorf("next dispatch start %v", m)
	}
	if m := got[entities.KeyDispatchWindows].(*apipb.SensorStateResponse); m.State != 2 {
		t.Errorf("dispatch windows %v", m)
	}
	// Two empty arrays clear the list.
	e.clock.add(config.SensorMinInterval)
	c.send(execute(entities.KeySetDispatches, nil, nil))
	waitFor(t, "second SetDispatches", func() bool { return len(e.ctl.commands()) == 2 })
	if cmd := e.ctl.commands()[1]; cmd != (model.SetDispatches{}) {
		t.Fatalf("controller got %v", cmd)
	}
	got = pushes(entities.KeyNextDispatchStart, entities.KeyDispatchWindows)
	if m := got[entities.KeyNextDispatchStart].(*apipb.TextSensorStateResponse); !m.MissingState {
		t.Errorf("next dispatch start after clearing %v", m)
	}
	if m := got[entities.KeyDispatchWindows].(*apipb.SensorStateResponse); m.State != 0 {
		t.Errorf("dispatch windows after clearing %v", m)
	}
}

func TestF1_9_SetDispatchesRejected(t *testing.T) {
	e := start(t, nil)
	c := e.connectHello()
	c.subscribe()
	var s, en []string
	for i := 0; i < 17; i++ {
		s = append(s, "2026-12-02T23:30:00Z")
		en = append(en, "2026-12-03T00:30:00Z")
	}
	c.send(execute(entities.KeySetDispatches, s, en))
	e.logs.waitLog(t, "ev-zero[WRN]: dispatch list rejected: 17 windows, at most 16 (the list held is kept)\n")
	c.silent(100 * time.Millisecond)
	c.send(&apipb.PingRequest{})
	c.expect(&apipb.PingResponse{})
	c.send(execute(0x5099, nil, nil))
	e.logs.waitLog(t, "ev-zero[DBG]: ignoring ESPHome action with unknown key 0x5099\n")
	c.silent(100 * time.Millisecond)
	if n := len(e.ctl.commands()); n != 0 {
		t.Fatalf("%d commands reached the controller", n)
	}
	if strings.Count(e.logs.String(), "dispatch list rejected") != 1 {
		t.Errorf("logs:\n%s", e.logs.String())
	}
}

func TestF1_16_BoostRefusedIsPushedBack(t *testing.T) {
	e := start(t, nil)
	c := e.connectHello()
	c.subscribe()
	c.send(&apipb.SwitchCommandRequest{Key: entities.KeyBoost, State: true})
	if m := c.expect(&apipb.SwitchStateResponse{}).(*apipb.SwitchStateResponse); m.Key != entities.KeyBoost || m.State {
		t.Fatalf("refused Boost pushed %v", m)
	}
	c.send(&apipb.SelectCommandRequest{Key: entities.KeyChargeMode, State: "Timer"})
	c.expect(&apipb.SelectStateResponse{})
	c.send(&apipb.SwitchCommandRequest{Key: entities.KeyBoost, State: true})
	for i := 0; ; i++ {
		m := c.must(2 * time.Second)
		if sw, ok := m.(*apipb.SwitchStateResponse); ok && sw.Key == entities.KeyBoost {
			if !sw.State {
				t.Fatalf("Boost in Timer pushed %v", sw)
			}
			break
		}
		if i > 10 {
			t.Fatal("no Boost push")
		}
	}
}

// stateFor reads messages until the state of entity key arrives.
func stateFor(t *testing.T, c *client, key uint32) proto.Message {
	t.Helper()
	for i := 0; i < 20; i++ {
		if m := c.must(2 * time.Second); stateKey(t, m) == key {
			return m
		}
	}
	t.Fatalf("no state for 0x%X", key)
	return nil
}

func TestF2_1_SettingsCommands(t *testing.T) {
	e := start(t, nil)
	c := e.connectHello()
	c.subscribe() // subscribed, but the entities are not listed: a currency change must not close it
	c.send(&apipb.NumberCommandRequest{Key: entities.KeyPeakRate, State: 0.3})
	if m := stateFor(t, c, entities.KeyPeakRate).(*apipb.NumberStateResponse); m.State != 0.3 || m.MissingState {
		t.Fatalf("peak rate pushed %v", m)
	}
	c.send(&apipb.NumberCommandRequest{Key: entities.KeyOffPeakRate, State: 0.07})
	if m := stateFor(t, c, entities.KeyOffPeakRate).(*apipb.NumberStateResponse); m.State != 0.07 || m.MissingState {
		t.Fatalf("off-peak rate pushed %v", m)
	}
	c.send(&apipb.TimeCommandRequest{Key: entities.KeyOffPeakStart, Hour: 23})
	if m := stateFor(t, c, entities.KeyOffPeakStart).(*apipb.TimeStateResponse); m.Hour != 23 || m.Minute != 0 {
		t.Fatalf("off-peak start pushed %v", m)
	}
	c.send(&apipb.TimeCommandRequest{Key: entities.KeyOffPeakEnd, Hour: 5})
	if m := stateFor(t, c, entities.KeyOffPeakEnd).(*apipb.TimeStateResponse); m.Hour != 5 || m.Minute != 0 {
		t.Fatalf("off-peak end pushed %v", m)
	}
	c.send(&apipb.SwitchCommandRequest{Key: entities.KeySixHourRule, State: true})
	if m := stateFor(t, c, entities.KeySixHourRule).(*apipb.SwitchStateResponse); !m.State {
		t.Fatalf("six-hour rule pushed %v", m)
	}
	c.send(&apipb.SelectCommandRequest{Key: entities.KeyCurrency, State: "EUR"})
	if m := stateFor(t, c, entities.KeyCurrency).(*apipb.SelectStateResponse); m.State != "EUR" {
		t.Fatalf("currency pushed %v", m)
	}
	n := len(e.ctl.commands())
	// Rejected values never reach the controller; the old state is pushed back.
	c.send(&apipb.NumberCommandRequest{Key: entities.KeyPeakRate, State: 11})
	if m := stateFor(t, c, entities.KeyPeakRate).(*apipb.NumberStateResponse); m.State != 0.3 {
		t.Fatalf("rate 11: pushed %v", m)
	}
	c.send(&apipb.SelectCommandRequest{Key: entities.KeyCurrency, State: "XXX"})
	if m := stateFor(t, c, entities.KeyCurrency).(*apipb.SelectStateResponse); m.State != "EUR" {
		t.Fatalf("currency XXX: pushed %v", m)
	}
	if got := len(e.ctl.commands()); got != n {
		t.Errorf("%d commands reached the controller, want %d", got, n)
	}
}

// listedUnit lists the entities on c and returns the unit of the entity with key.
func listedUnit(t *testing.T, c *client, key uint32) string {
	t.Helper()
	c.send(&apipb.ListEntitiesRequest{})
	unit := ""
	for {
		m := c.must(2 * time.Second)
		if _, ok := m.(*apipb.ListEntitiesDoneResponse); ok {
			return unit
		}
		if n, ok := m.(*apipb.ListEntitiesNumberResponse); ok && n.Key == key {
			unit = n.UnitOfMeasurement
		}
	}
}

func TestF2_1_CurrencyChangeClosesSession(t *testing.T) {
	e := start(t, nil)
	listed := e.connectHello()
	if u := listedUnit(t, listed, entities.KeyPeakRate); u != "GBP/kWh" {
		t.Fatalf("unit %q", u)
	}
	listed.subscribe()
	unlisted := e.connectHello()
	unlisted.subscribe()
	e.ctl.update(func(s *model.Snapshot) { s.Settings.Tariff.Currency = "EUR" })
	closedWithin(t, listed.conn, 2*time.Second)
	e.logs.waitLog(t, "the currency changed; the entities must be listed again")
	if n := strings.Count(e.logs.String(), "the currency changed"); n != 1 {
		t.Errorf("%d close lines, want 1:\n%s", n, e.logs.String())
	}
	// The session that never listed is still open and gets the new currency.
	if m := stateFor(t, unlisted, entities.KeyCurrency).(*apipb.SelectStateResponse); m.State != "EUR" {
		t.Fatalf("currency pushed %v", m)
	}
	fresh := e.connectHello()
	if u := listedUnit(t, fresh, entities.KeyPeakRate); u != "EUR/kWh" {
		t.Fatalf("unit after the change %q", u)
	}
}

func TestF3_2_ConfirmBlocksAction(t *testing.T) {
	e := start(t, nil)
	startTs := time.Date(2026, 12, 2, 23, 30, 0, 0, time.UTC).Unix()
	e.ctl.update(func(s *model.Snapshot) {
		s.UnconfirmedBlocks = 1
		s.HasNextBackfill = true
		s.NextBackfill = model.BackfillBlock{
			Entry:      model.LogEntry{Start: startTs, KWh: 1.5, OffPeak: true, Priced: true, Rate: 0.07, Cost: 0.105},
			OffPeakKWh: 1.5, OffPeakCost: 0.105,
		}
	})
	c := e.connectHello()
	states := c.subscribe()
	if m := states[entities.KeyUnconfirmedBlocks].(*apipb.SensorStateResponse); m.State != 1 || m.MissingState {
		t.Fatalf("initial UnconfirmedBlocks = %v", m)
	}
	if m := states[entities.KeyNextBackfillBlock].(*apipb.TextSensorStateResponse); m.MissingState || !strings.HasPrefix(m.State, "v1 2026-12-02T23:30:00Z ") {
		t.Fatalf("initial NextBackfillBlock = %v", m)
	}

	// Valid confirm_blocks action drains the block and pushes updated states.
	e.clock.add(config.SensorMinInterval)
	c.send(&apipb.ExecuteServiceRequest{
		Key:  entities.KeyConfirmBlocks,
		Args: []*apipb.ExecuteServiceArgument{{StringArray: []string{"2026-12-02T23:30:00Z"}}},
	})
	waitFor(t, "ConfirmBlocks command", func() bool { return len(e.ctl.commands()) == 1 })
	cmd, ok := e.ctl.commands()[0].(model.ConfirmBlocks)
	if !ok || !slices.Equal(cmd.Starts, []int64{startTs}) {
		t.Fatalf("cmd = %#v", e.ctl.commands()[0])
	}
	if m := stateFor(t, c, entities.KeyUnconfirmedBlocks).(*apipb.SensorStateResponse); m.State != 0 || m.MissingState {
		t.Fatalf("updated UnconfirmedBlocks = %v", m)
	}
	if m := stateFor(t, c, entities.KeyNextBackfillBlock).(*apipb.TextSensorStateResponse); !m.MissingState {
		t.Fatalf("updated NextBackfillBlock = %v, want missing", m)
	}

	// Malformed payload logs specific backfill rejection without touching controller.
	c.send(&apipb.ExecuteServiceRequest{
		Key:  entities.KeyConfirmBlocks,
		Args: []*apipb.ExecuteServiceArgument{{StringArray: []string{"2026-12-02T23:15:00Z"}}},
	})
	e.logs.waitLog(t, "ev-zero[WRN]: backfill confirmation rejected: block 1: not a half-hour\n")
	if len(e.ctl.commands()) != 1 {
		t.Fatalf("malformed confirm reached controller: %v", e.ctl.commands())
	}

	// Controller error (e.g. untrusted clock) logs Info cleanly without disconnecting client.
	e.ctl.update(func(s *model.Snapshot) { s.ClockTrusted = false })
	c.send(&apipb.ExecuteServiceRequest{
		Key:  entities.KeyConfirmBlocks,
		Args: []*apipb.ExecuteServiceArgument{{StringArray: []string{"2026-12-03T00:00:00Z"}}},
	})
	e.logs.waitLog(t, "ev-zero[INF]: Home Assistant command rejected: clock is not trusted\n")
}

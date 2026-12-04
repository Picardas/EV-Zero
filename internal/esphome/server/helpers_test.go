// SPDX-License-Identifier: MIT

package server

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	fnoise "github.com/flynn/noise"
	"google.golang.org/protobuf/proto"

	"github.com/Picardas/ev-zero/internal/config"
	"github.com/Picardas/ev-zero/internal/esphome/apipb"
	"github.com/Picardas/ev-zero/internal/logx"
	"github.com/Picardas/ev-zero/internal/model"
)

var testPSK = [32]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20, 21, 22, 23, 24, 25, 26, 27, 28, 29, 30, 31, 32}

var testID = Identity{
	Name: config.NodeName, FriendlyName: config.FriendlyName, MAC: config.MockMAC, Version: "0.0.0-test",
	BuildTime: "2026-11-28T00:00:00Z", Manufacturer: config.Manufacturer, Model: config.Model,
}

// fakeController is a model.Controller whose Do applies settings commands directly.
type fakeController struct {
	mu     sync.Mutex
	snap   model.Snapshot
	cmds   []model.Command
	reject error
	subs   map[chan model.Snapshot]struct{}
}

func newFake() *fakeController {
	s := model.Snapshot{
		At: time.Unix(1000, 0), Settings: model.DefaultSettings(), ControllerConnected: true, RecordLen: 76,
		HasExtended: true, HasPhases: true, FirmwareVersion: 0x53, ChargerState: 6, FrequencyHz: 50,
		VoltageV: 241.0, MaxCurrentRaw: 0x215, WatchdogTime: 0xA60, CPUTempC: 23.4, CPUTempOK: true,
		RSSIdBm: -70, RSSIOK: true, ClockTrusted: true,
	}
	return &fakeController{snap: s, subs: map[chan model.Snapshot]struct{}{}}
}

func (f *fakeController) Do(ctx context.Context, cmd model.Command) error {
	f.mu.Lock()
	f.cmds = append(f.cmds, cmd)
	if f.reject != nil {
		err := f.reject
		f.mu.Unlock()
		return err
	}
	st := &f.snap.Settings
	switch c := cmd.(type) {
	case model.SetMode:
		st.Mode = c.Mode
	case model.SetTimerEnabled:
		st.Timers[c.Index].Enabled = c.Enabled
	case model.SetTimerStart:
		st.Timers[c.Index].Start = c.Minute
	case model.SetTimerEnd:
		st.Timers[c.Index].End = c.Minute
	case model.SetVoltageCorrection:
		st.VoltageCorrection = c.Percent
	case model.SetRandomStartDelay:
		st.RandomStartDelay = c.On
	case model.SetBoost:
		if c.On && st.Mode != model.ModeTimer && st.Mode != model.ModeSmart {
			f.mu.Unlock()
			return errors.New("invalid command: Boost needs mode Timer or Smart")
		}
		f.snap.Boost = c.On
	case model.SetDispatches:
		st.Dispatches = c.List
		f.snap.DispatchesReceived = 1
	case model.SetRate:
		if c.Peak {
			st.Tariff.PeakRate, st.Tariff.PeakSet = c.Value, true
		} else {
			st.Tariff.OffPeakRate, st.Tariff.OffPeakSet = c.Value, true
		}
	case model.SetOffPeakStart:
		st.Tariff.OffPeakStart = c.Minute
	case model.SetOffPeakEnd:
		st.Tariff.OffPeakEnd = c.Minute
	case model.SetCurrency:
		st.Tariff.Currency = c.Code
	case model.SetSixHourRule:
		st.Tariff.SixHourRule = c.On
	case model.ConfirmBlocks:
		if !f.snap.ClockTrusted {
			f.mu.Unlock()
			return errors.New("clock is not trusted")
		}
		for _, u := range c.Starts {
			if f.snap.HasNextBackfill && f.snap.NextBackfill.Entry.Start == u {
				f.snap.UnconfirmedBlocks = max(0, f.snap.UnconfirmedBlocks-1)
				f.snap.HasNextBackfill = false
				f.snap.NextBackfill = model.BackfillBlock{}
			}
		}
	case model.ResetBridge:
		f.mu.Unlock()
		return errors.New("bridge reset debounced")
	}
	f.mu.Unlock()
	f.update(func(*model.Snapshot) {})
	return nil
}

func (f *fakeController) Latest() model.Snapshot {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.snap
}

func (f *fakeController) Subscribe() (<-chan model.Snapshot, func()) {
	ch := make(chan model.Snapshot, 1)
	f.mu.Lock()
	f.subs[ch] = struct{}{}
	f.mu.Unlock()
	return ch, func() {
		f.mu.Lock()
		delete(f.subs, ch)
		f.mu.Unlock()
	}
}

func (f *fakeController) subscribers() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.subs)
}

// update changes the snapshot and publishes it latest-value, as the Runner does.
func (f *fakeController) update(fn func(*model.Snapshot)) {
	f.mu.Lock()
	fn(&f.snap)
	f.snap.At = f.snap.At.Add(time.Second)
	s := f.snap
	for ch := range f.subs {
		select {
		case <-ch:
		default:
		}
		ch <- s
	}
	f.mu.Unlock()
}

func (f *fakeController) commands() []model.Command {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]model.Command(nil), f.cmds...)
}

// logCapture collects stderr output from logx.
type logCapture struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logCapture) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *logCapture) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// waitLog waits until the captured output contains want.
func (l *logCapture) waitLog(t *testing.T, want string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(l.String(), want) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("log line %q not found in:\n%s", want, l.String())
}

// fakeClock is a settable clock for rate limits and backoff.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *fakeClock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type env struct {
	t      *testing.T
	srv    *Server
	ctl    *fakeController
	addr   string
	logs   *logCapture
	clock  *fakeClock
	cancel context.CancelFunc
	done   chan error
}

// start runs a Server on 127.0.0.1:0 with a fake controller. tweak may adjust it before Serve.
func start(t *testing.T, tweak func(*Server)) *env {
	t.Helper()
	logs := &logCapture{}
	logx.SetOutput(logs)
	logx.SetLevel(logx.Debug)
	ctl := newFake()
	srv := New(ctl, testID, testPSK)
	clock := &fakeClock{t: time.Unix(1_000_000, 0)}
	srv.now = clock.now
	if tweak != nil {
		tweak(srv)
	}
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	e := &env{t: t, srv: srv, ctl: ctl, addr: ln.Addr().String(), logs: logs, clock: clock, cancel: cancel, done: make(chan error, 1)}
	go func() { e.done <- srv.Serve(ctx, ln) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-e.done:
		case <-time.After(5 * time.Second):
			t.Error("Serve did not return")
		}
		logx.SetSink(nil)
		logx.SetOutput(io.Discard)
		logx.SetLevel(logx.Info)
	})
	return e
}

// client is an ESPHome Noise API client (flynn/noise initiator).
type client struct {
	t      *testing.T
	conn   net.Conn
	tx, rx *fnoise.CipherState
	hello  []byte
}

func (e *env) dial() net.Conn {
	e.t.Helper()
	c, err := net.Dial("tcp4", e.addr)
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { c.Close() })
	return c
}

// connect dials and completes the handshake with psk.
func (e *env) connect(psk [32]byte) *client {
	e.t.Helper()
	c, err := handshake(e.dial(), psk)
	if err != nil {
		e.t.Fatal(err)
	}
	c.t = e.t
	return c
}

// connectHello connects, says Hello and Connect, as HA does.
func (e *env) connectHello() *client {
	c := e.connect(testPSK)
	c.send(&apipb.HelloRequest{ClientInfo: "test", ApiVersionMajor: 1, ApiVersionMinor: 10})
	c.expect(&apipb.HelloResponse{})
	return c
}

func readFrame(c net.Conn) ([]byte, error) {
	h := make([]byte, 3)
	if _, err := io.ReadFull(c, h); err != nil {
		return nil, err
	}
	if h[0] != 1 {
		return nil, fmt.Errorf("bad preamble %x", h)
	}
	p := make([]byte, binary.BigEndian.Uint16(h[1:]))
	_, err := io.ReadFull(c, p)
	return p, err
}

func handshake(conn net.Conn, psk [32]byte) (*client, error) {
	hs, err := fnoise.NewHandshakeState(fnoise.Config{
		CipherSuite: fnoise.NewCipherSuite(fnoise.DH25519, fnoise.CipherChaChaPoly, fnoise.HashSHA256),
		Pattern:     fnoise.HandshakeNN, Initiator: true, Prologue: []byte(config.NoisePrologue),
		PresharedKey: psk[:], PresharedKeyPlacement: 0,
	})
	if err != nil {
		return nil, err
	}
	m1, _, _, err := hs.WriteMessage([]byte{0}, nil)
	if err != nil {
		return nil, err
	}
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	defer conn.SetDeadline(time.Time{})
	out := []byte{1, 0, 0, 1, byte(len(m1) >> 8), byte(len(m1))}
	if _, err := conn.Write(append(out, m1...)); err != nil {
		return nil, err
	}
	hello, err := readFrame(conn)
	if err != nil {
		return nil, fmt.Errorf("server hello: %w", err)
	}
	p, err := readFrame(conn)
	if err != nil {
		return nil, fmt.Errorf("msg2: %w", err)
	}
	if len(p) == 0 || p[0] != 0 {
		return nil, fmt.Errorf("handshake rejected: %q", p)
	}
	_, c1, c2, err := hs.ReadMessage(nil, p[1:])
	if err != nil {
		return nil, err
	}
	return &client{conn: conn, tx: c1, rx: c2, hello: hello}, nil
}

func (c *client) sendRaw(typ uint16, body []byte) {
	c.t.Helper()
	pt := binary.BigEndian.AppendUint16(nil, typ)
	pt = binary.BigEndian.AppendUint16(pt, uint16(len(body)))
	ct, err := c.tx.Encrypt(nil, nil, append(pt, body...))
	if err != nil {
		c.t.Fatal(err)
	}
	f := append([]byte{1, byte(len(ct) >> 8), byte(len(ct))}, ct...)
	if _, err := c.conn.Write(f); err != nil {
		c.t.Fatal(err)
	}
}

func (c *client) send(m proto.Message) {
	c.t.Helper()
	b, err := proto.Marshal(m)
	if err != nil {
		c.t.Fatal(err)
	}
	c.sendRaw(apipb.ID(m), b)
}

// recv reads one message, or returns an error on timeout or close.
func (c *client) recv(timeout time.Duration) (proto.Message, error) {
	c.conn.SetReadDeadline(time.Now().Add(timeout))
	p, err := readFrame(c.conn)
	if err != nil {
		return nil, err
	}
	pt, err := c.rx.Decrypt(nil, nil, p)
	if err != nil {
		return nil, err
	}
	typ := binary.BigEndian.Uint16(pt)
	if int(binary.BigEndian.Uint16(pt[2:])) != len(pt)-4 {
		return nil, errors.New("inner length mismatch")
	}
	m := apipb.New(typ)
	if m == nil {
		return nil, fmt.Errorf("unknown type %d", typ)
	}
	return m, proto.Unmarshal(pt[4:], m)
}

func (c *client) must(timeout time.Duration) proto.Message {
	c.t.Helper()
	m, err := c.recv(timeout)
	if err != nil {
		c.t.Fatalf("recv: %v", err)
	}
	return m
}

// expect reads one message and checks its type, returning it.
func (c *client) expect(want proto.Message) proto.Message {
	c.t.Helper()
	m := c.must(2 * time.Second)
	if apipb.ID(m) != apipb.ID(want) {
		c.t.Fatalf("got %T %v, want %T", m, m, want)
	}
	return m
}

// silent asserts nothing arrives for d.
func (c *client) silent(d time.Duration) {
	c.t.Helper()
	if m, err := c.recv(d); err == nil {
		c.t.Fatalf("unexpected message %T %v", m, m)
	}
}

// subscribe sends SubscribeStates and returns the initial states by key.
func (c *client) subscribe() map[uint32]proto.Message {
	c.t.Helper()
	c.send(&apipb.SubscribeStatesRequest{})
	got := map[uint32]proto.Message{}
	for len(got) < 52 {
		m := c.must(2 * time.Second)
		got[stateKey(c.t, m)] = m
	}
	return got
}

func stateKey(t *testing.T, m proto.Message) uint32 {
	t.Helper()
	f := m.ProtoReflect().Descriptor().Fields().ByName("key")
	if f == nil {
		t.Fatalf("%T has no key", m)
	}
	return uint32(m.ProtoReflect().Get(f).Uint())
}

// closedWithin asserts the server closes the connection within d.
func closedWithin(t *testing.T, conn net.Conn, d time.Duration) {
	t.Helper()
	conn.SetReadDeadline(time.Now().Add(d))
	b := make([]byte, 256)
	for {
		_, err := conn.Read(b)
		if err == nil {
			continue
		}
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			t.Fatalf("connection still open after %s", d)
		}
		return
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

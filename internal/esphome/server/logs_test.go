// SPDX-License-Identifier: MIT

package server

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Picardas/ev-zero/internal/config"
	"github.com/Picardas/ev-zero/internal/esphome/apipb"
	"github.com/Picardas/ev-zero/internal/logx"
)

// readLogs reads SubscribeLogsResponses until one contains marker, returning them all.
func (c *client) readLogs(marker string) []*apipb.SubscribeLogsResponse {
	c.t.Helper()
	var out []*apipb.SubscribeLogsResponse
	for {
		m := c.must(2 * time.Second)
		l, ok := m.(*apipb.SubscribeLogsResponse)
		if !ok {
			c.t.Fatalf("unexpected %T %v", m, m)
		}
		out = append(out, l)
		if strings.Contains(string(l.Message), marker) {
			return out
		}
	}
}

func texts(ls []*apipb.SubscribeLogsResponse) []string {
	var s []string
	for _, l := range ls {
		s = append(s, string(l.Message))
	}
	return s
}

func TestLogLevelsAndLive(t *testing.T) {
	e := start(t, nil)
	warn := e.connectHello()
	debug := e.connectHello()
	quiet := e.connectHello() // authenticated but not subscribed: gets nothing
	warn.send(&apipb.SubscribeLogsRequest{Level: apipb.LogLevel_LOG_LEVEL_WARN})
	debug.send(&apipb.SubscribeLogsRequest{Level: apipb.LogLevel_LOG_LEVEL_VERY_VERBOSE})
	waitFor(t, "2 log subscribers", func() bool { e.srv.mu.Lock(); defer e.srv.mu.Unlock(); return e.srv.logSubs == 2 })
	// The startup lines were buffered and went to whichever subscribed first; drain both.
	logx.Errorf("sync marker")
	warn.readLogs("sync marker")
	debug.readLogs("sync marker")

	logx.Debugf("dbg line")
	logx.Infof("info line")
	logx.Warnf("warn line")
	logx.Errorf("err line")
	got := warn.readLogs("err line")
	if want := []string{"warn line", "err line"}; strings.Join(texts(got), "|") != strings.Join(want, "|") ||
		got[0].Level != apipb.LogLevel_LOG_LEVEL_WARN || got[1].Level != apipb.LogLevel_LOG_LEVEL_ERROR {
		t.Fatalf("WARN subscriber got %v", got)
	}
	got = debug.readLogs("err line")
	if want := "dbg line|info line|warn line|err line"; strings.Join(texts(got), "|") != want ||
		got[0].Level != apipb.LogLevel_LOG_LEVEL_DEBUG || got[1].Level != apipb.LogLevel_LOG_LEVEL_INFO {
		t.Fatalf("DEBUG subscriber got %v", got)
	}
	quiet.silent(100 * time.Millisecond)
	// With a subscriber present, nothing is buffered.
	e.srv.mu.Lock()
	n := len(e.srv.missed.lines)
	e.srv.mu.Unlock()
	if n != 0 {
		t.Fatalf("%d lines buffered while subscribed", n)
	}
	// Long lines are capped.
	logx.Errorf("%s", strings.Repeat("y", 3000))
	if l := debug.must(time.Second).(*apipb.SubscribeLogsResponse); len(l.Message) != config.LogLineMax {
		t.Fatalf("forwarded %d bytes", len(l.Message))
	}
}

// TestMissedLineReplay covers SPEC §11.1: lines logged with no subscriber are replayed once,
// oldest first, with their time; lines delivered live are never replayed.
func TestMissedLineReplay(t *testing.T) {
	e := start(t, nil)
	c := e.connectHello()
	logx.Infof("event A")
	logx.Debugf("debug B") // not kept: DBG would crowd out events
	c.send(&apipb.SubscribeLogsRequest{Level: apipb.LogLevel_LOG_LEVEL_DEBUG})
	got := texts(c.readLogs("event A"))
	want := []string{"ESPHome Noise API listening on TCP", "Home Assistant Noise session established", "event A"}
	if len(got) != len(want) {
		t.Fatalf("replay %q", got)
	}
	for i, g := range got {
		if !strings.HasPrefix(g, "[replayed ") || g[18:20] != "] " || !strings.HasPrefix(g[20:], want[i]) {
			t.Fatalf("replay line %d = %q, want [replayed HH:MM:SS] %s", i, g, want[i])
		}
		if _, err := time.Parse("15:04:05", g[10:18]); err != nil {
			t.Fatalf("replay time in %q: %v", g, err)
		}
	}
	logx.Infof("live 1")
	if got := texts(c.readLogs("live 1")); len(got) != 1 || got[0] != "live 1" {
		t.Fatalf("live %q", got)
	}

	c.conn.Close()
	waitFor(t, "unsubscribed", func() bool { e.srv.mu.Lock(); defer e.srv.mu.Unlock(); return e.srv.logSubs == 0 })
	logx.Warnf("missed 1")
	logx.Infof("missed 2")

	c2 := e.connectHello()
	c2.send(&apipb.SubscribeLogsRequest{Level: apipb.LogLevel_LOG_LEVEL_INFO})
	got = texts(c2.readLogs("session established"))
	joined := strings.Join(got, "\n")
	if strings.Contains(joined, "live 1") || strings.Contains(joined, "event A") || strings.Contains(joined, "debug B") {
		t.Fatalf("duplicate or DBG line replayed: %q", got)
	}
	if len(got) != 3 || !strings.HasSuffix(got[0], "] missed 1") || !strings.HasSuffix(got[1], "] missed 2") ||
		!strings.HasSuffix(got[2], "] Home Assistant Noise session established") {
		t.Fatalf("second replay %q", got)
	}
	// The buffer was cleared: a third session replays only its own connect line.
	c2.conn.Close()
	waitFor(t, "unsubscribed", func() bool { e.srv.mu.Lock(); defer e.srv.mu.Unlock(); return e.srv.logSubs == 0 })
	c3 := e.connectHello()
	c3.send(&apipb.SubscribeLogsRequest{Level: apipb.LogLevel_LOG_LEVEL_INFO})
	waitFor(t, "subscribed", func() bool { e.srv.mu.Lock(); defer e.srv.mu.Unlock(); return e.srv.logSubs == 1 })
	logx.Errorf("end")
	got = texts(c3.readLogs("end"))
	if len(got) != 2 || !strings.HasSuffix(got[0], "Home Assistant Noise session established") || got[1] != "end" {
		t.Fatalf("third session %q", got)
	}
}

func TestReplayLevelFilter(t *testing.T) {
	e := start(t, nil)
	c := e.connectHello()
	logx.Infof("info x")
	logx.Warnf("warn x")
	c.send(&apipb.SubscribeLogsRequest{Level: apipb.LogLevel_LOG_LEVEL_WARN})
	got := c.readLogs("warn x")
	if len(got) != 1 || got[0].Level != apipb.LogLevel_LOG_LEVEL_WARN {
		t.Fatalf("replay %v", texts(got))
	}
}

func TestLogBufferCaps(t *testing.T) {
	at := time.Date(2026, 11, 28, 0, 31, 5, 0, time.Local)
	var b logBuffer
	for i := 0; i < 300; i++ {
		b.add(logLine{at: at, level: apipb.LogLevel_LOG_LEVEL_INFO, msg: fmt.Sprintf("line %d", i)})
	}
	if len(b.lines) != config.LogReplayLines || b.dropped != 300-config.LogReplayLines {
		t.Fatalf("lines %d dropped %d", len(b.lines), b.dropped)
	}
	out := b.drain(apipb.LogLevel_LOG_LEVEL_DEBUG)
	if len(out) != 257 {
		t.Fatalf("drained %d", len(out))
	}
	first := out[0].(*apipb.SubscribeLogsResponse)
	if string(first.Message) != "[replayed] 44 older lines dropped" {
		t.Fatalf("summary %q", first.Message)
	}
	if m := string(out[1].(*apipb.SubscribeLogsResponse).Message); m != "[replayed 00:31:05] line 44" {
		t.Fatalf("oldest kept %q", m)
	}
	if m := string(out[256].(*apipb.SubscribeLogsResponse).Message); m != "[replayed 00:31:05] line 299" {
		t.Fatalf("newest %q", m)
	}
	if len(b.lines) != 0 || b.bytes != 0 || b.dropped != 0 || len(b.drain(apipb.LogLevel_LOG_LEVEL_DEBUG)) != 0 {
		t.Fatal("drain did not clear")
	}
	// Byte cap: 1000-byte lines, 64 KiB holds 65 of them.
	for i := 0; i < 100; i++ {
		b.add(logLine{at: at, msg: strings.Repeat("z", 1000)})
	}
	if len(b.lines) != 65 || b.dropped != 35 || b.bytes > config.LogReplayBytes {
		t.Fatalf("byte cap: lines %d dropped %d bytes %d", len(b.lines), b.dropped, b.bytes)
	}
}

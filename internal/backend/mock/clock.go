// SPDX-License-Identifier: MIT

package mock

import (
	"crypto/rand"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/Picardas/ev-zero/internal/logx"
	"github.com/Picardas/ev-zero/internal/sysinfo"
)

// Clock is the simulated host clock of --mock (SPEC §13.3). Without controls it passes everything
// through to the host it wraps, so a mock daemon behaves as before.
type Clock struct {
	host sysinfo.Info
	now  func() time.Time // time.Now, or a test's clock

	mu     sync.Mutex
	fresh  bool          // started with --mock-fresh-boot
	start  time.Time     // now() at construction: the simulated boot
	bootID string        // fresh boot only
	synced int8          // 1 synced, -1 unsynced, 0 as the host (fresh boot: unsynced)
	offset time.Duration // added to the tick time by Wall
}

var _ sysinfo.Info = (*Clock)(nil)

// NewClock wraps host. now is the clock the Runner ticks with (controller.Options.Now); nil: time.Now.
func NewClock(host sysinfo.Info, freshBoot bool, now func() time.Time) *Clock {
	if now == nil {
		now = time.Now
	}
	c := &Clock{host: host, now: now, fresh: freshBoot, start: now()}
	if freshBoot {
		var b [16]byte
		_, _ = rand.Read(b[:]) // never fails on Linux
		c.bootID = fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
	}
	return c
}

// ClockSynced reports the simulated adjtimex state: 1 true, -1 false, 0 the host (fresh boot: false).
func (c *Clock) ClockSynced() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case c.synced > 0:
		return true
	case c.synced < 0:
		return false
	case c.fresh:
		return false
	}
	return c.host.ClockSynced()
}

// Boottime is the time since NewClock on a fresh boot, else the host's.
func (c *Clock) Boottime() (time.Duration, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.fresh {
		return c.now().Sub(c.start), true
	}
	return c.host.Boottime()
}

// BootID is a random boot id made in NewClock on a fresh boot, else the host's.
func (c *Clock) BootID() (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.fresh {
		return c.bootID, true
	}
	return c.host.BootID()
}

// CPUTemp is the host's.
func (c *Clock) CPUTemp() (float64, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.host.CPUTemp()
}

// RSSI is the host's.
func (c *Clock) RSSI() (float64, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.host.RSSI()
}

// Wall maps the tick time to the simulated wall clock.
func (c *Clock) Wall(now time.Time) time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return now.Add(c.offset)
}

// Control handles "sync", "unsync", "clock=<RFC 3339>" and "clock=real". handled is false for
// anything else, which the caller passes to Board.Scenario.
func (c *Clock) Control(arg string) (handled bool, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case arg == "sync":
		c.synced = 1
	case arg == "unsync":
		c.synced = -1
	case arg == "clock=real":
		c.offset = 0
	case strings.HasPrefix(arg, "clock="):
		t, perr := time.Parse(time.RFC3339, strings.TrimPrefix(arg, "clock="))
		if perr != nil {
			return true, fmt.Errorf("bad mock clock %q (want an RFC 3339 time or \"real\")", strings.TrimPrefix(arg, "clock="))
		}
		c.offset = t.Sub(c.now())
	default:
		return false, nil
	}
	logx.Infof("mock clock: %s", arg)
	return true, nil
}

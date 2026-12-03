// SPDX-License-Identifier: MIT

package mock

import (
	"testing"
	"time"

	"github.com/Picardas/ev-zero/internal/model"
)

type fakeHost struct{}

const hostBootID = "6f1c9a3e-2b4d-4e8f-9a1b-0c2d3e4f5a6b"

func (fakeHost) ClockSynced() bool               { return true }
func (fakeHost) Boottime() (time.Duration, bool) { return 42 * time.Second, true }
func (fakeHost) BootID() (string, bool)          { return hostBootID, true }
func (fakeHost) CPUTemp() (float64, bool)        { return 51.5, true }
func (fakeHost) RSSI() (float64, bool)           { return -61, true }

// testNow is a settable clock.
type testNow struct{ t time.Time }

func (n *testNow) now() time.Time { return n.t }

var clockT0 = time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)

func TestMockClockPassthrough(t *testing.T) {
	n := &testNow{t: clockT0}
	c := NewClock(fakeHost{}, false, n.now)
	if !c.ClockSynced() {
		t.Error("ClockSynced")
	}
	if bt, ok := c.Boottime(); bt != 42*time.Second || !ok {
		t.Errorf("Boottime %v %v", bt, ok)
	}
	if id, ok := c.BootID(); id != hostBootID || !ok {
		t.Errorf("BootID %q %v", id, ok)
	}
	if v, ok := c.CPUTemp(); v != 51.5 || !ok {
		t.Errorf("CPUTemp %v %v", v, ok)
	}
	if v, ok := c.RSSI(); v != -61 || !ok {
		t.Errorf("RSSI %v %v", v, ok)
	}
	if got := c.Wall(clockT0); !got.Equal(clockT0) {
		t.Errorf("Wall %v", got)
	}
}

func TestMockClockSync(t *testing.T) {
	c := NewClock(fakeHost{}, false, (&testNow{t: clockT0}).now)
	if h, err := c.Control("unsync"); !h || err != nil || c.ClockSynced() {
		t.Errorf("unsync: %v %v %v", h, err, c.ClockSynced())
	}
	if h, err := c.Control("sync"); !h || err != nil || !c.ClockSynced() {
		t.Errorf("sync: %v %v %v", h, err, c.ClockSynced())
	}
}

func TestMockClockFreshBoot(t *testing.T) {
	n := &testNow{t: clockT0}
	c := NewClock(fakeHost{}, true, n.now)
	id, ok := c.BootID()
	if !ok || !model.ValidBootID(id) || id == hostBootID {
		t.Errorf("boot id %q %v", id, ok)
	}
	if bt, ok := c.Boottime(); bt != 0 || !ok {
		t.Errorf("Boottime at start %v %v", bt, ok)
	}
	n.t = n.t.Add(90 * time.Second)
	if bt, _ := c.Boottime(); bt != 90*time.Second {
		t.Errorf("Boottime after 90 s: %v", bt)
	}
	if c.ClockSynced() {
		t.Error("synced before mock sync")
	}
	c.Control("sync")
	if !c.ClockSynced() {
		t.Error("not synced after mock sync")
	}
}

func TestMockClockWall(t *testing.T) {
	n := &testNow{t: clockT0}
	c := NewClock(fakeHost{}, false, n.now)
	if h, err := c.Control("clock=2030-01-01T12:00:00Z"); !h || err != nil {
		t.Fatalf("%v %v", h, err)
	}
	want := time.Date(2030, 1, 1, 12, 0, 0, 0, time.UTC)
	if got := c.Wall(n.t); !got.Equal(want) {
		t.Errorf("Wall(now) = %v", got)
	}
	if got := c.Wall(n.t.Add(90 * time.Second)); !got.Equal(want.Add(90 * time.Second)) {
		t.Errorf("Wall(now+90s) = %v", got)
	}
	if h, err := c.Control("clock=real"); !h || err != nil {
		t.Fatalf("%v %v", h, err)
	}
	if got := c.Wall(n.t); !got.Equal(n.t) {
		t.Errorf("after real: %v", got)
	}
}

func TestMockClockBadControl(t *testing.T) {
	c := NewClock(fakeHost{}, false, (&testNow{t: clockT0}).now)
	for arg, want := range map[string]string{
		"clock=nonsense": `bad mock clock "nonsense" (want an RFC 3339 time or "real")`,
		"clock=":         `bad mock clock "" (want an RFC 3339 time or "real")`,
	} {
		if h, err := c.Control(arg); !h || err == nil || err.Error() != want {
			t.Errorf("%q: %v %v", arg, h, err)
		}
	}
	for _, arg := range []string{"plug", ""} {
		if h, err := c.Control(arg); h || err != nil {
			t.Errorf("%q: %v %v", arg, h, err)
		}
	}
}

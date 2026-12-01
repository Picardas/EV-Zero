// SPDX-License-Identifier: MIT

// Package mock is a simulated EO controller board implementing backend.Transport, for --mock
// runs, development and the integration tests (SPEC §10, §13.3). It speaks the real ASCII
// protocol through eoproto and replies with full 76-character records.
package mock

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"

	"github.com/Picardas/ev-zero/internal/backend"
	"github.com/Picardas/ev-zero/internal/config"
	"github.com/Picardas/ev-zero/internal/eoproto"
	"github.com/Picardas/ev-zero/internal/logx"
)

// Simulated board identity and fixed readings. Addr is the documented placeholder (SPEC §15.3).
const (
	Addr            = "0000ABCD"
	firmwareVersion = 0x53
	switchSetting   = 0xF
	maxCurrentRaw   = config.MaxDuty // 32 A
	watchdogTime    = 0xA60
	persistentID    = 0x12345678
	voltageRaw      = 876 // about 241 V at the default 77.8 % correction
	frequencyHz     = 50
	staticPilot     = eoproto.MaxPWMDuty // static +12 V, no PWM
	currentDeficit  = 2                  // tenths of an amp a real car draws below the offer
)

// Scenarios lists the accepted Scenario names (SPEC §10).
var Scenarios = []string{"plug", "unplug", "charge", "full", "fault", "clear", "offline", "online"}

// Board is a simulated EO controller board. Its methods may be called concurrently.
type Board struct {
	mu sync.Mutex

	cable   bool // plug present in the socket
	vehicle bool // vehicle connected and asking for charge
	full    bool // vehicle battery full: it stops drawing current
	fault   bool // mains fault
	offline bool // board does not answer

	state        uint8
	duty         uint16
	dutyKnown    bool
	polls        uint32
	chargePolls  uint32
	errors       uint64
	lastScenario string
}

var _ backend.Transport = (*Board)(nil)

// New returns an idle, online board with nothing plugged in.
func New() *Board { return &Board{state: 6} }

// Scenario drives the simulation; it backs the ctrl "mock <scenario>" command:
//
//	plug     a cable is plugged into the charger (plug-present)
//	charge   a vehicle is connected and wants charge (car-connected, then charging once the
//	         offered duty is at least 0x064)
//	full     the vehicle's battery is full (charge-complete, no current)
//	unplug   cable and vehicle removed (idle)
//	fault    mains fault (states 3/4); clear removes it
//	offline  the board stops answering; online restores it
func (b *Board) Scenario(name string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch name {
	case "plug":
		b.cable = true
	case "unplug":
		b.cable, b.vehicle, b.full = false, false, false
	case "charge":
		b.cable, b.vehicle, b.full = true, true, false
	case "full":
		b.full = true
	case "fault":
		b.fault = true
	case "clear":
		b.fault = false
	case "offline":
		b.offline = true
	case "online":
		b.offline = false
	default:
		return fmt.Errorf("unknown mock scenario %q (try: %s)", name, strings.Join(Scenarios, ", "))
	}
	b.lastScenario = name
	logx.Infof("mock board: scenario %s", name)
	return nil
}

// State returns the current charger_state.
func (b *Board) State() uint8 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.state
}

// LastDuty returns the duty of the last accepted poll, and whether any poll has been seen.
func (b *Board) LastDuty() (uint16, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.duty, b.dutyKnown
}

// Exchange implements backend.Transport. An offline board, a wrong address or a malformed
// request time out, like the real link, but without the real 250 ms waits.
func (b *Board) Exchange(ctx context.Context, op string, req []byte, accept func(line []byte) error) ([]byte, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var reply []byte
	if !b.offline {
		reply = b.respond(req)
	}
	if reply == nil {
		b.errors += config.Attempts
		logx.Limitedf(logx.Warn, "RS-485 %s failed: reply timeout after %d attempts (LSR=0x60)", op, config.Attempts)
		return nil, fmt.Errorf("RS-485 %s failed after %d attempts: %w", op, config.Attempts, backend.ErrTimeout)
	}
	var err error
	for range config.Attempts {
		if err = accept(reply); err == nil {
			return reply, nil
		}
		b.errors++
	}
	logx.Limitedf(logx.Warn, "RS-485 %s failed: bad/checksum reply (len=%d): %q", op, len(reply), reply)
	return nil, fmt.Errorf("RS-485 %s failed after %d attempts: %w: %w", op, config.Attempts, backend.ErrBadReply, err)
}

// respond returns the reply line for req (CR stripped), or nil for no answer.
func (b *Board) respond(req []byte) []byte {
	if bytes.Equal(req, eoproto.Discover()) {
		return eoproto.EncodeDiscoverReply(Addr)
	}
	addr, duty, ok := parsePoll(req)
	if !ok || addr != Addr {
		return nil
	}
	if !b.dutyKnown || duty != b.duty {
		logx.Debugf("mock board: duty 0x%03X", duty)
	}
	b.duty, b.dutyKnown = duty, true
	b.polls++
	b.step()
	line, err := eoproto.EncodeRecord(b.record())
	if err != nil {
		logx.Errorf("mock board: %v", err) // a bug in the simulation; the controller sees a timeout
		return nil
	}
	return line
}

// parsePoll splits "+0<addr><duty 3 hex><CK>\r" and checks it by re-encoding with eoproto.
func parsePoll(req []byte) (addr string, duty uint16, ok bool) {
	const fixed = len("+0") + 3 + 2 + len("\r")
	if len(req) <= fixed || req[0] != eoproto.RequestStart || req[1] != '0' {
		return "", 0, false
	}
	n := len(req)
	d, err := strconv.ParseUint(string(req[n-6:n-3]), 16, 16)
	if err != nil {
		return "", 0, false
	}
	addr, duty = string(req[2:n-6]), uint16(d)
	want, err := eoproto.Poll(addr, duty)
	if err != nil || !bytes.Equal(want, req) {
		return "", 0, false
	}
	return addr, duty, true
}

// offered is the duty the board applies: the request capped at the hardware maximum.
func (b *Board) offered() uint16 { return min(b.duty, maxCurrentRaw) }

// target is the state the simulation is heading for.
func (b *Board) target() uint8 {
	switch {
	case b.fault:
		return 4 // mains-fault
	case !b.cable:
		return 6 // idle
	case !b.vehicle:
		return 8 // plug-present
	case b.full:
		return 14 // charge-complete
	case b.offered() >= config.MinChargeDuty:
		return 12 // charging
	default:
		return 10 // car-connected
	}
}

// step moves one state per poll, through each target's "-start" state, as the board does. A
// charging vehicle whose offer is withdrawn drops straight back to car-connected.
func (b *Board) step() {
	t := b.target()
	switch {
	case b.state == t:
	case b.state == t-1, t == 10 && eoproto.VehicleConnected(b.state):
		b.state = t
	default:
		b.state = t - 1
	}
}

// record renders the current simulated reading as a full 76-character record.
func (b *Board) record() eoproto.Record {
	r := eoproto.Record{
		Len:                 eoproto.PhasesLen,
		FirmwareVersion:     firmwareVersion,
		SwitchSetting:       switchSetting,
		ControlPilotVoltage: 0x200,
		ChargeDuty:          staticPilot,
		PlugPresentVoltage:  0x100,
		LiveVoltageRaw:      uint16(voltageRaw + int(b.polls%3) - 1), // a little mains wobble
		NeutralVoltage:      5,
		FrequencyHz:         frequencyHz,
		ChargerState:        b.state,
		RelayState:          1,
		HubDutyLimit:        b.offered(),
		StationUptime:       uint16(b.polls),
		ChargeTime:          uint16(b.chargePolls),
		CPLineState:         1,
		StationID:           1,
		RandomValue:         0xA5,
		MaxCurrentRaw:       maxCurrentRaw,
		PersistentID:        persistentID,
		WatchdogTime:        watchdogTime,
	}
	if b.cable {
		r.PlugState = 1
	}
	if b.fault {
		r.StateOfMains = 1
	}
	if eoproto.VehicleConnected(b.state) && b.offered() >= config.MinChargeDuty {
		r.ChargeDuty = b.offered()
	}
	if b.state == 12 {
		b.chargePolls++
		r.P1x10 = uint16(math.Round(eoproto.DutyToAmps(b.offered())*10)) - currentDeficit
	}
	return r
}

// Reset implements backend.Transport. The simulated bridge always resets.
func (b *Board) Reset(ctx context.Context) error {
	logx.Debugf("mock board: bridge reset")
	return nil
}

// ErrorCount implements backend.Transport.
func (b *Board) ErrorCount() uint64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.errors
}

// Close implements backend.Transport. It logs the final duty so that tests and developers can
// see the shutdown duty-0 (SPEC §8.7).
func (b *Board) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.dutyKnown {
		logx.Infof("mock board: final duty 0x%03X", b.duty)
	} else {
		logx.Infof("mock board: final duty none (never polled)")
	}
	return nil
}

// SPDX-License-Identifier: MIT

// Package model defines the types shared between the controller, the ESPHome API and the control
// socket: persisted settings, the immutable state Snapshot, and the Commands that change state.
package model

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/Picardas/ev-zero/internal/config"
)

// Mode is the charge mode (SPEC §8.1).
type Mode uint8

// Charge modes.
const (
	ModeOff Mode = iota
	ModeOn
	ModeTimer
)

var modeNames = [...]string{"Off", "On", "Timer"}

// String returns the mode's display name: Off, On or Timer.
func (m Mode) String() string {
	if int(m) < len(modeNames) {
		return modeNames[m]
	}
	return fmt.Sprintf("Mode(%d)", m)
}

// ParseMode parses an exact mode name. If lenient is true it also accepts any letter case
// (hand-edited state files); the ESPHome select and ctrl socket are always exact.
func ParseMode(s string, lenient bool) (Mode, error) {
	for i, n := range modeNames {
		if s == n || (lenient && strings.EqualFold(s, n)) {
			return Mode(i), nil
		}
	}
	return 0, fmt.Errorf("invalid mode %q", s)
}

// Timer is one daily charging window in minutes since local midnight (SPEC §8.2).
type Timer struct {
	Enabled    bool
	Start, End uint16 // 0..1439
}

// Settings is the persisted configuration (SPEC §8.6).
type Settings struct {
	Mode              Mode
	Timers            [2]Timer
	VoltageCorrection float64 // percent, 50..150
	EnergyTotalKWh    float64
	RandomStartDelay  bool
}

// DefaultSettings returns the fresh-install defaults (SPEC §8.2).
func DefaultSettings() Settings {
	return Settings{
		Mode:              ModeOff,
		Timers:            [2]Timer{{Start: 30, End: 270}, {}},
		VoltageCorrection: config.VoltageCorrDefault,
		RandomStartDelay:  true,
	}
}

// ClockSync is the last adjtimex sync observed on one boot (SPEC §8.1.1). It is persisted in
// the state file so a daemon restart keeps clock trust.
type ClockSync struct {
	BootID   string        // kernel boot_id of that boot; "" means no record
	Boottime time.Duration // CLOCK_BOOTTIME at that sync
}

// ValidBootID reports whether s has the form of the kernel boot_id: a lower-case UUID.
func ValidBootID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
				return false
			}
		}
	}
	return true
}

// Snapshot is an immutable view of the daemon's state, published after every tick and command.
// Fields documented "valid if X" must be treated as missing (ESPHome missing_state) otherwise.
type Snapshot struct {
	At       time.Time
	Settings Settings

	Desired, Applied    bool
	ClockTrusted        bool          // the clock is trusted (SPEC §8.1.1); shown as "Clock Synced"
	Minute              int           // local minute of day, 0..1439; valid if ClockTrusted
	ClockSyncAge        time.Duration // time since the last sync observed on this boot; valid if ClockSyncKnown
	ClockSyncKnown      bool
	StartDelayPending   bool
	StartDelayRemaining time.Duration

	ControllerConnected bool   // board answering; most fields below are valid only if true
	BoardAddr           string // valid if ControllerConnected
	RecordLen           int    // payload length of the last poll reply

	FirmwareVersion uint8
	SwitchSetting   uint8
	ChargerState    uint8
	PilotDuty       uint16 // per-mille; 1000 = static +12 V
	HubDutyLimit    uint16 // duty echo
	RelayState      uint8
	PlugState       uint8
	FrequencyHz     uint16
	VoltageV        float64

	HasExtended     bool // RecordLen >= 66: the four fields below are valid
	MaxCurrentRaw   uint16
	WatchdogCurrent uint16
	WatchdogTime    uint16
	PersistentID    uint32

	HasPhases bool // RecordLen >= 76: CurrentA and PowerW are valid
	CurrentA  float64
	PowerW    float64

	SessionKWh  float64
	TotalKWh    float64
	RS485Errors uint64

	CPUTempC  float64
	CPUTempOK bool
	RSSIdBm   float64
	RSSIOK    bool
}

// Command is a request to change state. Concrete types are listed below.
type Command interface{ isCommand() }

// SetMode changes the charge mode.
type SetMode struct{ Mode Mode }

// SetTimerEnabled enables or disables timer Index (0 or 1).
type SetTimerEnabled struct {
	Index   int
	Enabled bool
}

// SetTimerStart sets timer Index's start, in minutes since midnight.
type SetTimerStart struct {
	Index  int
	Minute uint16
}

// SetTimerEnd sets timer Index's end, in minutes since midnight.
type SetTimerEnd struct {
	Index  int
	Minute uint16
}

// SetTimerWindow sets start and end and enables timer Index in one step (ctrl "t1 on HH:MM HH:MM").
type SetTimerWindow struct {
	Index      int
	Start, End uint16
}

// SetVoltageCorrection sets the mains voltage correction in percent (50..150).
type SetVoltageCorrection struct{ Percent float64 }

// SetRandomStartDelay turns the randomised start delay on or off.
type SetRandomStartDelay struct{ On bool }

// ResetBridge resets the SC16IS7xx RS-485 bridge (debounced to once per 5 s).
type ResetBridge struct{}

// Reboot asks for a reboot of the host (SPEC §8.8). From names the requester for the log, for
// example "Home Assistant 192.0.2.10". Only the ESPHome API creates it, after the Noise handshake.
type Reboot struct{ From string }

func (SetMode) isCommand()              {}
func (SetTimerEnabled) isCommand()      {}
func (SetTimerStart) isCommand()        {}
func (SetTimerEnd) isCommand()          {}
func (SetTimerWindow) isCommand()       {}
func (SetVoltageCorrection) isCommand() {}
func (SetRandomStartDelay) isCommand()  {}
func (ResetBridge) isCommand()          {}
func (Reboot) isCommand()               {}

// Controller is implemented by the controller Runner and consumed by the API and ctrl servers.
type Controller interface {
	// Do applies cmd, waits until it has taken effect (including the immediate tick) and
	// returns nil, or an error describing why it was rejected.
	Do(ctx context.Context, cmd Command) error
	// Latest returns the most recent Snapshot.
	Latest() Snapshot
	// Subscribe returns a channel carrying each new Snapshot. Delivery is latest-value: a slow
	// reader skips intermediate snapshots and never blocks the controller. Call cancel to stop.
	Subscribe() (ch <-chan Snapshot, cancel func())
}

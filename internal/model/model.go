// SPDX-License-Identifier: MIT

// Package model defines the types shared between the controller, the ESPHome API and the control
// socket: persisted settings, the immutable state Snapshot, and the Commands that change state.
package model

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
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
	ModeSmart
)

var modeNames = [...]string{"Off", "On", "Timer", "Smart"}

// String returns the mode's display name: Off, On, Timer or Smart.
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
	Dispatches        DispatchList // FEAT 1 (SPEC §8.9.1)
	Tariff            Tariff       // FEAT 2 (SPEC §8.10.1)
}

// DefaultSettings returns the fresh-install defaults (SPEC §8.2).
func DefaultSettings() Settings {
	return Settings{
		Mode:              ModeOff,
		Timers:            [2]Timer{{Start: 30, End: 270}, {}},
		VoltageCorrection: config.VoltageCorrDefault,
		RandomStartDelay:  true,
		Tariff: Tariff{
			OffPeakStart: config.OffPeakStartDefault,
			OffPeakEnd:   config.OffPeakEndDefault,
			Currency:     config.CurrencyDefault,
		},
	}
}

// Tariff is the persisted price data (SPEC §8.10.1).
type Tariff struct {
	PeakRate, OffPeakRate    float64 // per kWh including VAT, 4 decimals; valid if the Set flag is true
	PeakSet, OffPeakSet      bool
	RatesSetAt               int64  // Unix time of the last accepted rate command; 0 unknown
	OffPeakStart, OffPeakEnd uint16 // standard off-peak window, minutes since local midnight
	Currency                 string // one of config.Currencies
	SixHourRule              bool
}

// Priced reports whether both rates are set.
func (t Tariff) Priced() bool { return t.PeakSet && t.OffPeakSet }

// RoundRate rounds a rate to the 4 decimals held and stored; -0 becomes 0.
func RoundRate(v float64) float64 {
	r := math.Round(v*1e4) / 1e4
	if r == 0 {
		return 0
	}
	return r
}

// Band is the price band of a half-hour block (SPEC §8.10.3).
type Band uint8

// Price bands.
const (
	BandUnknown Band = iota
	BandOffPeak
	BandPeak
)

func (b Band) String() string {
	switch b {
	case BandOffPeak:
		return "off-peak"
	case BandPeak:
		return "peak"
	}
	return ""
}

// MaxTime is 9999-12-31T23:59:59Z, the last time FormatTime can print and ParseTime accepts.
const MaxTime int64 = 253402300799

// Window is one dispatch window in Unix seconds UTC (SPEC §8.9.1). It is valid if Start >= 1,
// End > Start, End-Start <= config.MaxDispatchLength and End <= MaxTime.
type Window struct{ Start, End int64 }

// DispatchList is the held dispatch list: N windows in W[:N], sorted by Start then End; W[N:] is
// zero. It is an array, not a slice, so that Settings stays comparable with == (SPEC §8.9.1).
type DispatchList struct {
	N uint8
	W [config.MaxDispatchWindows]Window
}

// checkWindow applies the per-window rules; i is the window number counted from 1.
func checkWindow(i int, w Window) error {
	switch {
	case w.Start < 1:
		return fmt.Errorf("window %d: bad start time", i)
	case w.End <= w.Start:
		return fmt.Errorf("window %d: end is not after start", i)
	case w.End-w.Start > int64(config.MaxDispatchLength/time.Second):
		return fmt.Errorf("window %d: longer than 24 h", i)
	case w.End > MaxTime:
		return fmt.Errorf("window %d: bad end time", i)
	}
	return nil
}

func compareWindows(a, b Window) int {
	switch {
	case a.Start != b.Start:
		if a.Start < b.Start {
			return -1
		}
		return 1
	case a.End != b.End:
		if a.End < b.End {
			return -1
		}
		return 1
	}
	return 0
}

// NewDispatchList validates ws, copies it and sorts it by Start then End (SPEC §8.9.1).
func NewDispatchList(ws []Window) (DispatchList, error) {
	var d DispatchList
	if len(ws) > config.MaxDispatchWindows {
		return d, fmt.Errorf("%d windows, at most %d", len(ws), config.MaxDispatchWindows)
	}
	for i, w := range ws {
		if err := checkWindow(i+1, w); err != nil {
			return DispatchList{}, err
		}
	}
	d.N = uint8(len(ws))
	copy(d.W[:], ws)
	slices.SortFunc(d.W[:d.N], compareWindows)
	return d, nil
}

// Windows returns a copy of W[:N].
func (d DispatchList) Windows() []Window {
	if int(d.N) > len(d.W) {
		return nil
	}
	return slices.Clone(d.W[:d.N])
}

// Valid reports whether N <= 16, each window is valid, the windows are sorted and W[N:] is zero.
func (d DispatchList) Valid() bool {
	if int(d.N) > len(d.W) {
		return false
	}
	for i := 0; i < int(d.N); i++ {
		if checkWindow(i+1, d.W[i]) != nil {
			return false
		}
		if i > 0 && compareWindows(d.W[i-1], d.W[i]) > 0 {
			return false
		}
	}
	for i := int(d.N); i < len(d.W); i++ {
		if d.W[i] != (Window{}) {
			return false
		}
	}
	return true
}

// Prune drops windows with End <= now (SPEC §8.9.1). The kept windows move to the front in order and
// every other element is zero, so two equal lists compare equal with ==.
func (d DispatchList) Prune(now int64) DispatchList {
	var out DispatchList
	if int(d.N) > len(d.W) {
		return out
	}
	for _, w := range d.W[:d.N] {
		if w.End > now {
			out.W[out.N] = w
			out.N++
		}
	}
	if out.N == d.N {
		return d
	}
	return out
}

// Active reports whether some window has Start <= now < End.
func (d DispatchList) Active(now int64) bool {
	if int(d.N) > len(d.W) {
		return false
	}
	for _, w := range d.W[:d.N] {
		if w.Start <= now && now < w.End {
			return true
		}
	}
	return false
}

// FormatTime formats Unix seconds as "2006-01-02T15:04:05Z", always UTC.
func FormatTime(unix int64) string {
	return time.Unix(unix, 0).UTC().Format("2006-01-02T15:04:05Z")
}

// ParseTime parses an RFC 3339 timestamp with an offset, at most config.TimestampMaxLen bytes. The
// result is in 1..MaxTime. Callers add context to the error.
func ParseTime(s string) (int64, error) {
	if len(s) > config.TimestampMaxLen {
		return 0, errors.New("bad time")
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return 0, errors.New("bad time")
	}
	u := t.Unix()
	if u < 1 || u > MaxTime {
		return 0, errors.New("bad time")
	}
	return u, nil
}

// ParseHalfHour parses an RFC 3339 timestamp that lands on an exact UTC half-hour (:00 or :30).
func ParseHalfHour(s string) (int64, error) {
	u, err := ParseTime(s)
	if err != nil {
		return 0, err
	}
	if u%int64(config.BlockLength/time.Second) != 0 {
		return 0, errors.New("not a half-hour")
	}
	return u, nil
}

// String returns FormatTime(Start) + "/" + FormatTime(End).
func (w Window) String() string { return FormatTime(w.Start) + "/" + FormatTime(w.End) }

// ParseWindow parses "START/END". It does not check End > Start.
func ParseWindow(s string) (Window, error) {
	a, b, ok := strings.Cut(s, "/")
	if !ok {
		return Window{}, errors.New("bad window")
	}
	st, err := ParseTime(a)
	if err != nil {
		return Window{}, err
	}
	en, err := ParseTime(b)
	if err != nil {
		return Window{}, err
	}
	return Window{Start: st, End: en}, nil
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

	Boost              bool
	SmartFallback      bool  // mode Smart, clock trusted, no window held (SPEC §8.9.2)
	NextDispatchMinute int   // local minute of day of the earliest held window's start; -1 if none or the clock is not trusted
	DispatchesReceived int64 // Unix time a valid list last arrived; 0 unknown

	// Charging cost (SPEC §8.10).
	Cost             CostState
	SessionCost      float64 // valid if SessionCostKnown
	SessionCostKnown bool
	PriceBand        Band
	Unlogged         int // closed blocks not yet written to the half-hour log
	LogEntries       int // entries in the half-hour log

	// History backfill (SPEC §8.10.6).
	UnconfirmedBlocks int
	HasNextBackfill   bool
	NextBackfill      BackfillBlock
}

// Block is the open half-hour block (SPEC §8.10.2). Start 0 means there is none.
type Block struct {
	Start    int64   // Unix seconds UTC, a multiple of 1800
	KWh      float64 // energy so far
	ChargeS  float64 // seconds of ticks in which energy accrued (counted up to 1800 when the block closes)
	CapS     float64 // the six-hour counter when the block opened
	Dispatch bool    // a dispatch window touched it (SPEC §8.10.3)
	Untimed  bool    // holds energy recorded without a trusted clock: priced at peak
}

// CostState is the persisted cost accounting (SPEC §8.10).
type CostState struct {
	OffPeakKWh, PeakKWh   float64 // energy of closed blocks
	OffPeakCost, PeakCost float64 // cost of closed, priced blocks
	UntimedKWh            float64 // energy recorded without a trusted clock, not yet in a block
	LastStart             int64   // start of the newest closed block; 0 none
	CapDay                int32   // counting day, yyyymmdd of the local date on which its noon falls; 0 none
	CapSeconds            float64 // six-hour counter for CapDay
	Open                  Block
}

// LogEntry is one closed block: one line of the half-hour log (SPEC §8.10.4).
type LogEntry struct {
	Start                                int64
	KWh                                  float64
	OffPeak                              bool
	Priced                               bool    // Rate and Cost are valid
	Rate, Cost                           float64 // per kWh; cost rounded to 4 decimals
	Standard, Dispatch, OverCap, Untimed bool    // flags s, d, c, u
	Confirmed                            int64   // UTC Unix seconds when HA confirmed it; 0 unconfirmed
}

// BackfillBlock is one unconfirmed half-hour log entry together with the cumulative lifetime
// totals immediately after that block closed (SPEC §8.10.6).
type BackfillBlock struct {
	Entry                 LogEntry
	OffPeakKWh, PeakKWh   float64
	OffPeakCost, PeakCost float64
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

// SetDispatches replaces the held dispatch list (SPEC §8.9.1).
type SetDispatches struct{ List DispatchList }

// SetBoost turns Boost on or off (SPEC §8.9.3).
type SetBoost struct{ On bool }

// SetRate sets the peak or off-peak rate per kWh, 0..config.RateMax (SPEC §8.10.1).
type SetRate struct {
	Peak  bool    // true: the peak rate; false: the off-peak rate
	Value float64 // per kWh, 0..config.RateMax
}

// SetOffPeakStart sets the start of the standard off-peak window, in minutes since local midnight.
type SetOffPeakStart struct{ Minute uint16 }

// SetOffPeakEnd sets the end of the standard off-peak window, in minutes since local midnight.
type SetOffPeakEnd struct{ Minute uint16 }

// SetCurrency sets the currency code, one of config.Currencies.
type SetCurrency struct{ Code string }

// SetSixHourRule turns the six-hour rule on or off (SPEC §8.10.3).
type SetSixHourRule struct{ On bool }

// ResetBridge resets the SC16IS7xx RS-485 bridge (debounced to once per 5 s).
type ResetBridge struct{}

// Reboot asks for a reboot of the host (SPEC §8.8). From names the requester for the log, for
// example "Home Assistant 192.0.2.10". Only the ESPHome API creates it, after the Noise handshake.
type Reboot struct{ From string }

// ConfirmBlocks marks half-hour log entries (by UTC Start Unix seconds) as confirmed by Home
// Assistant (SPEC §8.10.6).
type ConfirmBlocks struct{ Starts []int64 }

func (SetMode) isCommand()              {}
func (SetDispatches) isCommand()        {}
func (SetBoost) isCommand()             {}
func (SetRate) isCommand()              {}
func (SetOffPeakStart) isCommand()      {}
func (SetOffPeakEnd) isCommand()        {}
func (SetCurrency) isCommand()          {}
func (SetSixHourRule) isCommand()       {}
func (SetTimerEnabled) isCommand()      {}
func (SetTimerStart) isCommand()        {}
func (SetTimerEnd) isCommand()          {}
func (SetTimerWindow) isCommand()       {}
func (SetVoltageCorrection) isCommand() {}
func (SetRandomStartDelay) isCommand()  {}
func (ResetBridge) isCommand()          {}
func (Reboot) isCommand()               {}
func (ConfirmBlocks) isCommand()        {}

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

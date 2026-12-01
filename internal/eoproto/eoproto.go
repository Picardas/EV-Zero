// SPDX-License-Identifier: MIT

// Package eoproto implements the EO controller-board ASCII protocol (SPEC §7). It is pure: no I/O.
package eoproto

import (
	"errors"
	"fmt"
	"math"

	"github.com/Picardas/ev-zero/internal/config"
)

// Frame bytes and limits. See SPEC §7.1 and §7.3.
const (
	RequestStart  = '+'
	StatusStart   = '!' // poll reply
	DiscoverStart = '?' // discover reply
	Terminator    = '\r'

	MaxAddrLen     = 16    // discover reply payload: 1–16 alphanumerics
	MinRecordLen   = 31    // shortest poll payload
	ExtendedLen    = 66    // payload length carrying max_current_raw .. watchdog_time
	PhasesLen      = 76    // payload length carrying p1..p3 and eco_7_switch
	MaxPayloadLen  = 127   // longest poll payload
	MaxPWMDuty     = 0x3E8 // 1000 per-mille: static +12 V
	VoltageScale   = 0.35355339
	minChargeAmps  = 6.0
	maxChargeAmps  = 32.0
	checksumDigits = 2
)

// Validation errors. Returned errors wrap one of these.
var (
	ErrNoStart  = errors.New("no start byte")
	ErrChecksum = errors.New("checksum mismatch")
	ErrLength   = errors.New("bad payload length")
	ErrChar     = errors.New("invalid payload character")
	ErrHex      = errors.New("invalid hex field")
	ErrAddr     = errors.New("invalid board address")
	ErrDuty     = errors.New("duty out of range")
)

// Record is a decoded poll reply (SPEC §7.4). Fields beyond Len are zero and must be treated as
// missing. Fields marked * are OpenEO names that EV-Zero does not use; they are decoded so the
// mock board can reproduce real replies exactly.
type Record struct {
	Len                 int // payload length (after the start byte, before the checksum)
	FirmwareVersion     uint8
	SwitchSetting       uint8
	ControlPilotVoltage uint16 // *
	ChargeDuty          uint16 // pilot PWM per-mille
	PlugPresentVoltage  uint16 // *
	LiveVoltageRaw      uint16
	NeutralVoltage      uint16 // *
	DaylightDetection   uint16 // *
	FrequencyHz         uint16
	ChargerState        uint8
	RelayState          uint8
	PlugState           uint8
	HubDutyLimit        uint16
	ChargeDutyTimer     uint16 // *
	StationUptime       uint16 // *
	ChargeTime          uint16 // *
	StateOfMains        uint8  // *
	CPLineState         uint8  // *
	StationID           uint8  // *
	RandomValue         uint8  // *
	// Valid if Len >= 66.
	MaxCurrentRaw   uint16
	PersistentID    uint32
	WatchdogCurrent uint16
	WatchdogTime    uint16
	// Valid if Len >= 76.
	P1x10, P2x10, P3x10 uint16
	Eco7Switch          uint8
}

// Extended reports whether the record carries the length-66 fields.
func (r Record) Extended() bool { return r.Len >= ExtendedLen }

// Phases reports whether the record carries the length-76 fields.
func (r Record) Phases() bool { return r.Len >= PhasesLen }

// field is one fixed-width hex field of the poll payload.
type field struct {
	off, width int
	get        func(*Record) uint32
	set        func(*Record, uint32)
}

func f8(off, width int, p func(*Record) *uint8) field {
	return field{off, width,
		func(r *Record) uint32 { return uint32(*p(r)) },
		func(r *Record, v uint32) { *p(r) = uint8(v) }}
}

func f16(off, width int, p func(*Record) *uint16) field {
	return field{off, width,
		func(r *Record) uint32 { return uint32(*p(r)) },
		func(r *Record, v uint32) { *p(r) = uint16(v) }}
}

// layout is the poll payload of SPEC §7.4, in offset order.
var layout = []field{
	f8(0, 2, func(r *Record) *uint8 { return &r.FirmwareVersion }),
	f8(2, 1, func(r *Record) *uint8 { return &r.SwitchSetting }),
	f16(3, 3, func(r *Record) *uint16 { return &r.ControlPilotVoltage }),
	f16(6, 3, func(r *Record) *uint16 { return &r.ChargeDuty }),
	f16(9, 3, func(r *Record) *uint16 { return &r.PlugPresentVoltage }),
	f16(12, 3, func(r *Record) *uint16 { return &r.LiveVoltageRaw }),
	f16(15, 3, func(r *Record) *uint16 { return &r.NeutralVoltage }),
	f16(18, 3, func(r *Record) *uint16 { return &r.DaylightDetection }),
	f16(21, 3, func(r *Record) *uint16 { return &r.FrequencyHz }),
	f8(24, 2, func(r *Record) *uint8 { return &r.ChargerState }),
	f8(26, 1, func(r *Record) *uint8 { return &r.RelayState }),
	f8(27, 1, func(r *Record) *uint8 { return &r.PlugState }),
	f16(28, 3, func(r *Record) *uint16 { return &r.HubDutyLimit }),
	f16(31, 4, func(r *Record) *uint16 { return &r.ChargeDutyTimer }),
	f16(35, 4, func(r *Record) *uint16 { return &r.StationUptime }),
	f16(39, 4, func(r *Record) *uint16 { return &r.ChargeTime }),
	f8(43, 2, func(r *Record) *uint8 { return &r.StateOfMains }),
	f8(45, 1, func(r *Record) *uint8 { return &r.CPLineState }),
	f8(46, 1, func(r *Record) *uint8 { return &r.StationID }),
	f8(47, 2, func(r *Record) *uint8 { return &r.RandomValue }),
	f16(49, 3, func(r *Record) *uint16 { return &r.MaxCurrentRaw }),
	{52, 8, func(r *Record) uint32 { return r.PersistentID }, func(r *Record, v uint32) { r.PersistentID = v }},
	f16(60, 3, func(r *Record) *uint16 { return &r.WatchdogCurrent }),
	f16(63, 3, func(r *Record) *uint16 { return &r.WatchdogTime }),
	f16(66, 3, func(r *Record) *uint16 { return &r.P1x10 }),
	f16(69, 3, func(r *Record) *uint16 { return &r.P2x10 }),
	f16(72, 3, func(r *Record) *uint16 { return &r.P3x10 }),
	f8(75, 1, func(r *Record) *uint8 { return &r.Eco7Switch }),
}

const hexDigits = "0123456789ABCDEF"

// Checksum returns the 8-bit sum of b.
func Checksum(b []byte) byte {
	var s byte
	for _, c := range b {
		s += c
	}
	return s
}

// appendFrame appends start, payload and the uppercase checksum of both (SPEC §7.1).
func appendFrame(dst []byte, start byte, payload string) []byte {
	dst = append(dst, start)
	dst = append(dst, payload...)
	ck := Checksum(dst)
	return append(dst, hexDigits[ck>>4], hexDigits[ck&0xF])
}

// Discover returns the discover request frame "+15C\r".
func Discover() []byte {
	return append(appendFrame(nil, RequestStart, "1"), Terminator)
}

// Poll returns the poll/set-limit frame for addr and duty (0..0x3E8).
func Poll(addr string, duty uint16) ([]byte, error) {
	if err := checkAddr(addr); err != nil {
		return nil, err
	}
	if duty > MaxPWMDuty {
		return nil, fmt.Errorf("%w: 0x%03X", ErrDuty, duty)
	}
	p := make([]byte, 0, 1+len(addr)+3)
	p = append(p, '0')
	p = append(p, addr...)
	p = append(p, hexDigits[duty>>8&0xF], hexDigits[duty>>4&0xF], hexDigits[duty&0xF])
	return append(appendFrame(nil, RequestStart, string(p)), Terminator), nil
}

func isAlnum(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z'
}

func isPrintable(c byte) bool { return c >= 0x21 && c <= 0x7E }

func checkAddr(addr string) error {
	if len(addr) < 1 || len(addr) > MaxAddrLen {
		return fmt.Errorf("%w: length %d", ErrAddr, len(addr))
	}
	for i := 0; i < len(addr); i++ {
		if !isAlnum(addr[i]) {
			return fmt.Errorf("%w: %q", ErrAddr, addr)
		}
	}
	return nil
}

// hexVal decodes one uppercase hex digit; lowercase is rejected (SPEC §7.3).
func hexVal(c byte) (uint32, bool) {
	switch {
	case c >= '0' && c <= '9':
		return uint32(c - '0'), true
	case c >= 'A' && c <= 'F':
		return uint32(c-'A') + 10, true
	}
	return 0, false
}

// Validate finds a well-formed reply in line (CR stripped), resyncing past leading garbage, and
// returns its start byte ('!' or '?') and payload (SPEC §7.3). Payload character and length rules
// depend on the start byte; hex fields are not checked here.
func Validate(line []byte) (start byte, payload []byte, err error) {
	return scan(line, 0)
}

// scan tries every start-byte candidate in line, earliest first, and returns the first that
// validates. want restricts the start byte (0 accepts both). The error is that of the earliest
// candidate. It runs in O(len(line)) by keeping a running checksum and the last index of a byte
// that would invalidate a payload.
func scan(line []byte, want byte) (byte, []byte, error) {
	n := len(line)
	if n < 1+1+checksumDigits {
		return 0, nil, fmt.Errorf("%w: line too short (len=%d)", ErrNoStart, n)
	}
	body := line[:n-checksumDigits]
	hi, okHi := hexVal(line[n-2])
	lo, okLo := hexVal(line[n-1])
	ck := byte(hi<<4 | lo)

	// Last index in body of a byte not allowed in each payload kind; a candidate at i is clean
	// iff i is after it.
	lastNonPrint, lastNonAlnum := -1, -1
	for i, c := range body {
		if !isPrintable(c) {
			lastNonPrint = i
		}
		if !isAlnum(c) {
			lastNonAlnum = i
		}
	}

	var firstErr error
	note := func(e error) {
		if firstErr == nil {
			firstErr = e
		}
	}
	total := Checksum(body)
	var prefix byte
	for i, c := range body {
		if c == StatusStart || c == DiscoverStart {
			if want == 0 || c == want {
				plen := len(body) - i - 1
				switch {
				case !okHi || !okLo:
					note(fmt.Errorf("%w: checksum digits %q not uppercase hex", ErrChecksum, line[n-2:]))
				case total-prefix != ck:
					note(fmt.Errorf("%w: got %02X, computed %02X", ErrChecksum, ck, total-prefix))
				case c == DiscoverStart && (plen < 1 || plen > MaxAddrLen):
					note(fmt.Errorf("%w: discover payload %d", ErrLength, plen))
				case c == DiscoverStart && lastNonAlnum > i:
					note(fmt.Errorf("%w: discover payload not alphanumeric", ErrChar))
				case c == StatusStart && (plen < MinRecordLen || plen > MaxPayloadLen):
					note(fmt.Errorf("%w: status payload %d", ErrLength, plen))
				case c == StatusStart && lastNonPrint > i:
					note(fmt.Errorf("%w: status payload not printable", ErrChar))
				default:
					return c, body[i+1:], nil
				}
			}
		}
		prefix += c
	}
	if firstErr == nil {
		firstErr = ErrNoStart
	}
	return 0, nil, firstErr
}

// ParseDiscover validates a discover reply line (CR stripped) and returns the board address.
func ParseDiscover(line []byte) (string, error) {
	_, p, err := scan(line, DiscoverStart)
	if err != nil {
		return "", fmt.Errorf("discover reply: %w", err)
	}
	return string(p), nil
}

// ParsePoll validates a poll reply line (CR stripped) and decodes it.
func ParsePoll(line []byte) (Record, error) {
	_, p, err := scan(line, StatusStart)
	if err != nil {
		return Record{}, fmt.Errorf("poll reply: %w", err)
	}
	return decode(p)
}

func decode(p []byte) (Record, error) {
	r := Record{Len: len(p)}
	for _, f := range layout {
		if f.off+f.width > len(p) {
			break // missing, not zero (SPEC §7.4)
		}
		var v uint32
		for _, c := range p[f.off : f.off+f.width] {
			d, ok := hexVal(c)
			if !ok {
				return Record{}, fmt.Errorf("poll reply: %w at offset %d: %q", ErrHex, f.off, p[f.off:f.off+f.width])
			}
			v = v<<4 | d
		}
		f.set(&r, v)
	}
	return r, nil
}

// EncodeRecord renders r as a full "!<payload><CK>" reply line (no CR), for the mock board and tests.
// Fields beyond r.Len are omitted; r.Len must be 31, 66 or 76.
func EncodeRecord(r Record) ([]byte, error) {
	if r.Len != MinRecordLen && r.Len != ExtendedLen && r.Len != PhasesLen {
		return nil, fmt.Errorf("%w: cannot encode length %d", ErrLength, r.Len)
	}
	p := make([]byte, 0, r.Len)
	for _, f := range layout {
		if f.off+f.width > r.Len {
			break
		}
		v := f.get(&r)
		if f.width < 8 && v>>(4*f.width) != 0 {
			return nil, fmt.Errorf("%w: value 0x%X does not fit %d digits at offset %d", ErrHex, v, f.width, f.off)
		}
		for s := f.width - 1; s >= 0; s-- {
			p = append(p, hexDigits[v>>(4*s)&0xF])
		}
	}
	return appendFrame(make([]byte, 0, 1+len(p)+checksumDigits), StatusStart, string(p)), nil
}

// EncodeDiscoverReply renders the "?<addr><CK>" reply line (no CR). The address is not validated,
// so tests can build malformed replies.
func EncodeDiscoverReply(addr string) []byte {
	return appendFrame(make([]byte, 0, 1+len(addr)+checksumDigits), DiscoverStart, addr)
}

// AmpsToDuty converts amps to duty: 0 below 6 A, else round(min(A,32)/0.06).
func AmpsToDuty(a float64) uint16 {
	if !(a >= minChargeAmps) { // also catches NaN
		return 0
	}
	return uint16(math.Round(math.Min(a, maxChargeAmps) / config.AmpsPerDutyStep))
}

// DutyToAmps converts duty to amps (×0.06).
func DutyToAmps(d uint16) float64 { return float64(d) * config.AmpsPerDutyStep }

// Voltage converts the raw live-voltage field using the correction percentage (SPEC §8.5).
func Voltage(raw uint16, corrPercent float64) float64 {
	return float64(raw) * VoltageScale * corrPercent / 100
}

// stateNames is the §7.5 table; 17 is a placeholder the firmware never names.
var stateNames = [...]string{
	"start", "settle-time", "test-incoming-mains", "mains-fault-start", "mains-fault",
	"idle-start", "idle", "plug-present-start", "plug-present", "car-connected-start",
	"car-connected", "charging-start", "charging", "charge-complete-start", "charge-complete",
	"charge-suspended-start", "charge-suspended", "unknown", "charge-paused",
}

// charger_state codes used by the predicates (SPEC §7.5).
const (
	StateMainsFaultStart     = 3
	StateMainsFault          = 4
	StatePlugPresent         = 7
	StateCarConnected        = 9
	StateChargingStart       = 11
	StateCharging            = 12
	StateChargeCompleteStart = 13
	StateChargeComplete      = 14
	StateChargeSuspended     = 16
	StateUnknown             = 17
	StateChargePaused        = 18
)

// StateName returns the charger_state name (SPEC §7.5); unknown codes give "unknown".
func StateName(s uint8) string {
	if int(s) < len(stateNames) {
		return stateNames[s]
	}
	return stateNames[StateUnknown]
}

// CableConnected reports states 7–16 and 18.
func CableConnected(s uint8) bool {
	return s >= StatePlugPresent && s <= StateChargeSuspended || s == StateChargePaused
}

// VehicleConnected reports states 9–16 and 18.
func VehicleConnected(s uint8) bool {
	return s >= StateCarConnected && s <= StateChargeSuspended || s == StateChargePaused
}

// Charging reports states 11–12 (charging_active).
func Charging(s uint8) bool { return s == StateChargingStart || s == StateCharging }

// ChargeComplete reports states 13–14: the car has finished charging.
func ChargeComplete(s uint8) bool { return s == StateChargeCompleteStart || s == StateChargeComplete }

// MainsFault reports states 3–4.
func MainsFault(s uint8) bool { return s == StateMainsFaultStart || s == StateMainsFault }

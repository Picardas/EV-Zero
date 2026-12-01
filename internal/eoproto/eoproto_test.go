// SPDX-License-Identifier: MIT

package eoproto

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type vectors struct {
	Requests []struct {
		Name  string  `json:"name"`
		Addr  string  `json:"addr"`
		Duty  uint16  `json:"duty"`
		Amps  float64 `json:"amps"`
		Wire  string  `json:"wire"`
		WireH string  `json:"wire_hex"`
	} `json:"requests"`
	Replies []struct {
		Name        string          `json:"name"`
		Wire        string          `json:"wire_without_cr"`
		Payload     string          `json:"payload"`
		RequestDuty uint16          `json:"request_duty"`
		LenWithCR   int             `json:"length_with_cr"`
		RawDecoded  json.RawMessage `json:"decoded"`
	} `json:"replies"`
	Negative []struct {
		Wire   string `json:"wire"`
		Expect string `json:"expect"`
	} `json:"negative"`
}

// loadVectors reads mcu-frames.json from docs/reference/test-vectors.
func loadVectors(t testing.TB) vectors {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "docs", "reference", "test-vectors", "mcu-frames.json"))
	if err != nil {
		t.Fatalf("read vectors: %v", err)
	}
	var v vectors
	if err := json.Unmarshal(data, &v); err != nil {
		t.Fatalf("parse vectors: %v", err)
	}
	return v
}

func TestRequestVectors(t *testing.T) {
	v := loadVectors(t)
	if len(v.Requests) == 0 {
		t.Fatal("no request vectors")
	}
	for _, q := range v.Requests {
		var got []byte
		switch q.Name {
		case "discover":
			got = Discover()
		case "poll":
			var err error
			if got, err = Poll(q.Addr, q.Duty); err != nil {
				t.Fatalf("Poll(%q, %d): %v", q.Addr, q.Duty, err)
			}
			if d := AmpsToDuty(q.Amps); q.Duty != 0 && d != q.Duty {
				t.Errorf("AmpsToDuty(%v) = %d, want %d", q.Amps, d, q.Duty)
			}
		default:
			t.Fatalf("unknown request %q", q.Name)
		}
		if string(got) != q.Wire {
			t.Errorf("%s %s/%d: got %q, want %q", q.Name, q.Addr, q.Duty, got, q.Wire)
		}
	}
}

// decodedFields maps the JSON field names to Record accessors.
var decodedFields = map[string]func(Record) uint32{
	"firmware_version":       func(r Record) uint32 { return uint32(r.FirmwareVersion) },
	"current_switch_setting": func(r Record) uint32 { return uint32(r.SwitchSetting) },
	"control_pilot_voltage*": func(r Record) uint32 { return uint32(r.ControlPilotVoltage) },
	"charge_duty":            func(r Record) uint32 { return uint32(r.ChargeDuty) },
	"plug_present_voltage*":  func(r Record) uint32 { return uint32(r.PlugPresentVoltage) },
	"live_voltage_raw":       func(r Record) uint32 { return uint32(r.LiveVoltageRaw) },
	"neutral_voltage*":       func(r Record) uint32 { return uint32(r.NeutralVoltage) },
	"daylight_detection*":    func(r Record) uint32 { return uint32(r.DaylightDetection) },
	"mains_frequency":        func(r Record) uint32 { return uint32(r.FrequencyHz) },
	"charger_state":          func(r Record) uint32 { return uint32(r.ChargerState) },
	"relay_state":            func(r Record) uint32 { return uint32(r.RelayState) },
	"plug_state":             func(r Record) uint32 { return uint32(r.PlugState) },
	"hub_duty_limit":         func(r Record) uint32 { return uint32(r.HubDutyLimit) },
	"charge_duty_timer*":     func(r Record) uint32 { return uint32(r.ChargeDutyTimer) },
	"station_uptime*":        func(r Record) uint32 { return uint32(r.StationUptime) },
	"charge_time*":           func(r Record) uint32 { return uint32(r.ChargeTime) },
	"state_of_mains*":        func(r Record) uint32 { return uint32(r.StateOfMains) },
	"cp_line_state*":         func(r Record) uint32 { return uint32(r.CPLineState) },
	"station_ID*":            func(r Record) uint32 { return uint32(r.StationID) },
	"random_value*":          func(r Record) uint32 { return uint32(r.RandomValue) },
	"max_current_raw":        func(r Record) uint32 { return uint32(r.MaxCurrentRaw) },
	"persistent_id":          func(r Record) uint32 { return r.PersistentID },
	"watchdog_current_raw":   func(r Record) uint32 { return uint32(r.WatchdogCurrent) },
	"watchdog_time_raw":      func(r Record) uint32 { return uint32(r.WatchdogTime) },
	"p1_current_x10":         func(r Record) uint32 { return uint32(r.P1x10) },
	"p2_current_x10":         func(r Record) uint32 { return uint32(r.P2x10) },
	"p3_current_x10":         func(r Record) uint32 { return uint32(r.P3x10) },
	"eco_7_switch":           func(r Record) uint32 { return uint32(r.Eco7Switch) },
}

func TestReplyVectors(t *testing.T) {
	v := loadVectors(t)
	var polls int
	for _, rep := range v.Replies {
		t.Run(rep.Name, func(t *testing.T) {
			if rep.Wire[0] == '?' {
				addr, err := ParseDiscover([]byte(rep.Wire))
				if err != nil || addr != rep.Payload {
					t.Fatalf("ParseDiscover = %q, %v; want %q", addr, err, rep.Payload)
				}
				if got := EncodeDiscoverReply(addr); string(got) != rep.Wire {
					t.Errorf("EncodeDiscoverReply = %q, want %q", got, rep.Wire)
				}
				return
			}
			polls++
			if rep.LenWithCR != len(rep.Wire)+1 {
				t.Fatalf("vector length mismatch")
			}
			rec, err := ParsePoll([]byte(rep.Wire))
			if err != nil {
				t.Fatalf("ParsePoll: %v", err)
			}
			if rec.Len != PhasesLen || !rec.Extended() || !rec.Phases() {
				t.Errorf("Len = %d", rec.Len)
			}
			var dec map[string]any
			if err := json.Unmarshal(rep.RawDecoded, &dec); err != nil {
				t.Fatal(err)
			}
			for name, want := range dec {
				if name == "_derived" {
					continue
				}
				get, ok := decodedFields[name]
				if !ok {
					t.Fatalf("no accessor for %q", name)
				}
				if got := get(rec); float64(got) != want.(float64) {
					t.Errorf("%s = %d, want %v", name, got, want)
				}
			}
			d := dec["_derived"].(map[string]any)
			volts := Voltage(rec.LiveVoltageRaw, 77.8)
			amps := float64(rec.P1x10) / 10
			checks := []struct {
				name string
				got  float64
			}{
				{"voltage_V", volts},
				{"current_A", amps},
				{"power_W", volts * amps},
				{"hub_duty_limit_A", DutyToAmps(rec.HubDutyLimit)},
				{"max_current_A", DutyToAmps(rec.MaxCurrentRaw)},
			}
			for _, c := range checks {
				if want := d[c.name].(float64); math.Abs(c.got-want) > 0.0006 {
					t.Errorf("%s = %v, want %v", c.name, c.got, want)
				}
			}
			enc, err := EncodeRecord(rec)
			if err != nil || string(enc) != rep.Wire {
				t.Errorf("EncodeRecord = %q, %v; want %q", enc, err, rep.Wire)
			}
		})
	}
	if polls != 4 {
		t.Errorf("expected 4 poll vectors, got %d", polls)
	}
}

func TestNegativeVectors(t *testing.T) {
	v := loadVectors(t)
	if len(v.Negative) != 3 {
		t.Fatalf("expected 3 negative vectors, got %d", len(v.Negative))
	}
	for _, n := range v.Negative {
		addr, err := ParseDiscover([]byte(n.Wire))
		accept := strings.HasPrefix(n.Expect, "accept")
		if accept != (err == nil) {
			t.Errorf("%q: err=%v, expect %s", n.Wire, err, n.Expect)
		}
		if accept && addr != "0000ABCD" {
			t.Errorf("%q: addr=%q", n.Wire, addr)
		}
		if !accept && !errors.Is(err, ErrChecksum) {
			t.Errorf("%q: want ErrChecksum, got %v", n.Wire, err)
		}
	}
}

func TestChecksum(t *testing.T) {
	cases := []struct {
		in   string
		want byte
	}{
		{"", 0}, {"+1", 0x5C}, {"?0000ABCD", 0x09}, {strings.Repeat("\xFF", 2), 0xFE},
	}
	for _, c := range cases {
		if got := Checksum([]byte(c.in)); got != c.want {
			t.Errorf("Checksum(%q) = %02X, want %02X", c.in, got, c.want)
		}
	}
}

func TestPollErrors(t *testing.T) {
	cases := []struct {
		addr string
		duty uint16
		want error
	}{
		{"", 0, ErrAddr},
		{strings.Repeat("A", 17), 0, ErrAddr},
		{"00-0ABCD", 0, ErrAddr},
		{"0000ABCD", 0x3E9, ErrDuty},
	}
	for _, c := range cases {
		if _, err := Poll(c.addr, c.duty); !errors.Is(err, c.want) {
			t.Errorf("Poll(%q, %#x) = %v, want %v", c.addr, c.duty, err, c.want)
		}
	}
	addr := strings.Repeat("Z", 16)
	want := string(appendFrame(nil, '+', "0"+addr+"3E8")) + "\r"
	if f, err := Poll(addr, 0x3E8); err != nil || string(f) != want {
		t.Errorf("Poll max = %q, %v; want %q", f, err, want)
	}
}

// sample is a valid record used to build synthetic replies.
func sample(n int) Record {
	return Record{
		Len: n, FirmwareVersion: 0x53, SwitchSetting: 0xF, ChargeDuty: 0x3E8, LiveVoltageRaw: 0x354,
		FrequencyHz: 50, ChargerState: 6, RelayState: 1, HubDutyLimit: 0, MaxCurrentRaw: 0x215,
		PersistentID: 0xDEADBEEF, WatchdogTime: 0xA60, P1x10: 123, P2x10: 4, P3x10: 5, Eco7Switch: 0xF,
	}
}

func mustEncode(t *testing.T, r Record) []byte {
	t.Helper()
	b, err := EncodeRecord(r)
	if err != nil {
		t.Fatalf("EncodeRecord: %v", err)
	}
	return b
}

func TestRecordLengths(t *testing.T) {
	for _, n := range []int{MinRecordLen, ExtendedLen, PhasesLen} {
		in := sample(n)
		line := mustEncode(t, in)
		if len(line) != n+3 {
			t.Fatalf("len %d: line length %d", n, len(line))
		}
		rec, err := ParsePoll(line)
		if err != nil {
			t.Fatalf("len %d: %v", n, err)
		}
		want := in
		if n < ExtendedLen {
			want.MaxCurrentRaw, want.PersistentID, want.WatchdogTime = 0, 0, 0
		}
		if n < PhasesLen {
			want.P1x10, want.P2x10, want.P3x10, want.Eco7Switch = 0, 0, 0, 0
		}
		if rec != want {
			t.Errorf("len %d: got %+v, want %+v", n, rec, want)
		}
		if rec.Extended() != (n >= 66) || rec.Phases() != (n >= 76) {
			t.Errorf("len %d: Extended=%v Phases=%v", n, rec.Extended(), rec.Phases())
		}
	}
}

// frameOf builds "!payload<CK>" without any validation.
func frameOf(payload string) []byte { return appendFrame(nil, StatusStart, payload) }

func TestParsePollCases(t *testing.T) {
	full := string(mustEncode(t, sample(PhasesLen)))
	payload := full[1 : len(full)-2]
	cases := []struct {
		name string
		line []byte
		want error // nil means accept
	}{
		{"valid", []byte(full), nil},
		{"garbage resync", append([]byte("\x00\xFF\r?!junk"), full...), nil},
		{"payload 30", frameOf(payload[:30]), ErrLength},
		{"payload 31", frameOf(payload[:31]), nil},
		{"payload 50 (between)", frameOf(payload[:50]), nil},
		{"payload 127", frameOf(payload + strings.Repeat("Z", 127-76)), nil},
		{"payload 128", frameOf(payload + strings.Repeat("Z", 128-76)), ErrLength},
		{"lowercase field", frameOf(payload[:6] + "3e8" + payload[9:]), ErrHex},
		{"non-hex field", frameOf(payload[:24] + "G6" + payload[26:]), ErrHex},
		{"non-hex extended field", frameOf(payload[:60] + "XYZ" + payload[63:]), ErrHex},
		{"space in payload", frameOf(payload[:40] + " " + payload[41:]), ErrChar},
		{"bad checksum", []byte(full[:len(full)-2] + "00"), ErrChecksum},
		{"trailing garbage", []byte(full + "X"), ErrChecksum},
		{"empty", nil, ErrNoStart},
		{"no start", []byte("0000000000"), ErrNoStart},
		{"discover reply", EncodeDiscoverReply("0000ABCD"), ErrNoStart},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := ParsePoll(c.line)
			if c.want == nil && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if c.want != nil && !errors.Is(err, c.want) {
				t.Fatalf("got %v, want %v", err, c.want)
			}
		})
	}
}

func TestLowercaseChecksumDigitsRejected(t *testing.T) {
	// "?0000ABCE" sums to 0x0A; "0a" must not be accepted.
	if _, err := ParseDiscover([]byte("?0000ABCE0a")); !errors.Is(err, ErrChecksum) {
		t.Fatalf("got %v", err)
	}
	if a, err := ParseDiscover([]byte("?0000ABCE0A")); err != nil || a != "0000ABCE" {
		t.Fatalf("got %q, %v", a, err)
	}
}

func TestParseDiscoverCases(t *testing.T) {
	cases := []struct {
		name string
		line []byte
		want error
	}{
		{"one char", EncodeDiscoverReply("A"), nil},
		{"sixteen", EncodeDiscoverReply(strings.Repeat("9", 16)), nil},
		{"lowercase address allowed", EncodeDiscoverReply("mock0001"), nil},
		{"seventeen", EncodeDiscoverReply(strings.Repeat("9", 17)), ErrLength},
		{"empty address", EncodeDiscoverReply(""), ErrNoStart},
		{"punctuation", EncodeDiscoverReply("00-0"), ErrChar},
		{"status reply", mustEncode(t, sample(31)), ErrNoStart},
		{"resync after bad candidate", append([]byte("?zz"), EncodeDiscoverReply("0000ABCD")...), nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := ParseDiscover(c.line)
			if c.want == nil && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if c.want != nil && !errors.Is(err, c.want) {
				t.Fatalf("got %v, want %v", err, c.want)
			}
		})
	}
}

func TestValidate(t *testing.T) {
	s, p, err := Validate([]byte("noise?0000ABCD09"))
	if err != nil || s != '?' || string(p) != "0000ABCD" {
		t.Fatalf("got %c %q %v", s, p, err)
	}
	line := mustEncode(t, sample(31))
	s, p, err = Validate(line)
	if err != nil || s != '!' || len(p) != 31 {
		t.Fatalf("got %c %q %v", s, p, err)
	}
}

func TestEncodeRecordErrors(t *testing.T) {
	for _, n := range []int{0, 30, 32, 65, 77, 127} {
		if _, err := EncodeRecord(Record{Len: n}); !errors.Is(err, ErrLength) {
			t.Errorf("Len %d: %v", n, err)
		}
	}
	over := []Record{
		{Len: 31, SwitchSetting: 0x10},
		{Len: 31, ChargeDuty: 0x1000},
		{Len: 31, FirmwareVersion: 0xFF, HubDutyLimit: 0x1000},
		{Len: 66, MaxCurrentRaw: 0x1000},
		{Len: 76, Eco7Switch: 0x10},
	}
	for _, r := range over {
		if _, err := EncodeRecord(r); !errors.Is(err, ErrHex) {
			t.Errorf("%+v: %v", r, err)
		}
	}
	// Overflow beyond Len is irrelevant.
	if _, err := EncodeRecord(Record{Len: 31, Eco7Switch: 0xFF}); err != nil {
		t.Errorf("unexpected: %v", err)
	}
}

func TestAmpsToDuty(t *testing.T) {
	for a := 0; a <= 40; a++ {
		got := AmpsToDuty(float64(a))
		var want uint16
		switch {
		case a < 6:
			want = 0
		case a >= 32:
			want = 0x215
		default:
			want = uint16(math.Round(float64(a) / 0.06))
		}
		if got != want {
			t.Errorf("AmpsToDuty(%d) = %#x, want %#x", a, got, want)
		}
		if a >= 6 && a <= 32 && math.Abs(DutyToAmps(got)-float64(a)) > 0.03 {
			t.Errorf("DutyToAmps(AmpsToDuty(%d)) = %v", a, DutyToAmps(got))
		}
	}
	fixed := map[float64]uint16{
		6: 0x064, 32: 0x215, 16: 0x10B, 5.99: 0, -1: 0, math.NaN(): 0, math.Inf(1): 0x215, math.Inf(-1): 0, 100: 0x215,
	}
	for a, want := range fixed {
		if got := AmpsToDuty(a); got != want {
			t.Errorf("AmpsToDuty(%v) = %#x, want %#x", a, got, want)
		}
	}
	if DutyToAmps(0x215) != 533*0.06 || DutyToAmps(0) != 0 {
		t.Error("DutyToAmps")
	}
}

func TestVoltage(t *testing.T) {
	if v := Voltage(852, 77.8); math.Abs(v-234.355) > 0.001 {
		t.Errorf("Voltage(852, 77.8) = %v", v)
	}
	if v := Voltage(852, 100); math.Abs(v-301.23) > 0.01 {
		t.Errorf("Voltage(852, 100) = %v", v)
	}
}

func TestStates(t *testing.T) {
	names := []string{
		"start", "settle-time", "test-incoming-mains", "mains-fault-start", "mains-fault", "idle-start",
		"idle", "plug-present-start", "plug-present", "car-connected-start", "car-connected",
		"charging-start", "charging", "charge-complete-start", "charge-complete", "charge-suspended-start",
		"charge-suspended", "unknown", "charge-paused",
	}
	for s := 0; s <= 255; s++ {
		code := uint8(s)
		want := "unknown"
		if s < len(names) {
			want = names[s]
		}
		if got := StateName(code); got != want {
			t.Errorf("StateName(%d) = %q, want %q", s, got, want)
		}
		cable := s >= 7 && s <= 16 || s == 18
		vehicle := s >= 9 && s <= 16 || s == 18
		if CableConnected(code) != cable || VehicleConnected(code) != vehicle ||
			Charging(code) != (s == 11 || s == 12) || MainsFault(code) != (s == 3 || s == 4) {
			t.Errorf("predicates wrong for state %d", s)
		}
	}
}

func FuzzReply(f *testing.F) {
	v := loadVectors(f)
	for _, r := range v.Replies {
		f.Add([]byte(r.Wire))
	}
	for _, n := range v.Negative {
		f.Add([]byte(n.Wire))
	}
	f.Add([]byte("!!!!??"))
	f.Add([]byte(""))
	f.Fuzz(func(t *testing.T, line []byte) {
		if s, p, err := Validate(line); err == nil {
			if s != '!' && s != '?' || len(p) == 0 || len(p) > MaxPayloadLen {
				t.Fatalf("Validate accepted %q -> %c %q", line, s, p)
			}
		}
		if addr, err := ParseDiscover(line); err == nil {
			if len(addr) < 1 || len(addr) > MaxAddrLen {
				t.Fatalf("bad addr %q", addr)
			}
			if _, err := Poll(addr, 0); err != nil {
				t.Fatalf("accepted address %q cannot be polled: %v", addr, err)
			}
		}
		rec, err := ParsePoll(line)
		if err != nil {
			return
		}
		if rec.Len < MinRecordLen || rec.Len > MaxPayloadLen {
			t.Fatalf("Len %d", rec.Len)
		}
		if rec.Len == MinRecordLen || rec.Len == ExtendedLen || rec.Len == PhasesLen {
			enc, err := EncodeRecord(rec)
			if err != nil {
				t.Fatalf("re-encode: %v", err)
			}
			back, err := ParsePoll(enc)
			if err != nil || back != rec {
				t.Fatalf("round trip: %+v vs %+v (%v)", back, rec, err)
			}
			if !bytes.HasSuffix(line, enc) {
				t.Fatalf("re-encoding %q is not a suffix of %q", enc, line)
			}
		}
	})
}

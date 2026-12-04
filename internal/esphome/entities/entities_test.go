// SPDX-License-Identifier: MIT

package entities

import (
	"bufio"
	"errors"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/Picardas/ev-zero/internal/config"
	"github.com/Picardas/ev-zero/internal/esphome/apipb"
	"github.com/Picardas/ev-zero/internal/model"
)

// snakeCase is ESPHome's str_sanitize(str_snake_case(name)): lower case, spaces to '_', and
// anything outside [a-z0-9_-] to '_'.
func snakeCase(name string) string {
	var b strings.Builder
	for _, c := range strings.ToLower(name) {
		switch {
		case c == ' ':
			b.WriteByte('_')
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '_', c == '-':
			b.WriteRune(c)
		default:
			b.WriteByte('_')
		}
	}
	return b.String()
}

type specRow struct {
	key                                                        uint32
	platform, name, objectID, icon, unit, devClass, stateClass string
	dec, ec, dis                                               string
}

// specTable parses the entity table in SPEC §9.6 straight from docs/SPEC.md.
func specTable(t *testing.T) []specRow {
	t.Helper()
	f, err := os.Open("../../../docs/SPEC.md")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var rows []specRow
	in := false
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		l := sc.Text()
		if strings.HasPrefix(l, "### 9.6 ") {
			in = true
			continue
		}
		if in && (strings.HasPrefix(l, "### ") || strings.HasPrefix(l, "#### ")) {
			break
		}
		if !in || !strings.HasPrefix(l, "| 0x") {
			continue
		}
		c := strings.Split(l, "|")
		for i := range c {
			c[i] = strings.TrimSpace(c[i])
		}
		k, err := strconv.ParseUint(c[1][2:], 16, 32)
		if err != nil {
			t.Fatal(err)
		}
		rows = append(rows, specRow{key: uint32(k), platform: c[2], name: c[3], objectID: c[4], icon: c[5],
			unit: c[6], devClass: c[7], stateClass: c[8], dec: c[9], ec: c[10], dis: c[11]})
	}
	return rows
}

var stateClassNames = map[apipb.SensorStateClass]string{
	SCNone: "", SCMeasurement: "measurement", SCTotalIncreasing: "total_increasing", SCTotal: "total",
}

// TestTableMatchesSpec checks every attribute against SPEC §9.6 (SPEC §13.1).
func TestTableMatchesSpec(t *testing.T) {
	rows := specTable(t)
	if len(rows) != 54 || len(All()) != 54 {
		t.Fatalf("spec rows %d, table %d; want 54", len(rows), len(All()))
	}
	seen := map[uint32]bool{}
	for i, r := range rows {
		e := &All()[i]
		if e.Key != r.key {
			t.Errorf("row %d: key 0x%X, spec 0x%X (order must follow §9.6)", i, e.Key, r.key)
			continue
		}
		if seen[e.Key] {
			t.Errorf("duplicate key 0x%X", e.Key)
		}
		seen[e.Key] = true
		if ByKey(e.Key) != e {
			t.Errorf("ByKey(0x%X) mismatch", e.Key)
		}
		ec := ""
		if e.Category != CatNone {
			ec = strconv.Itoa(int(e.Category))
		}
		dec := ""
		if e.Platform == Sensor {
			dec = strconv.Itoa(int(e.Decimals))
		}
		dis := ""
		if e.DisabledByDefault {
			dis = "yes"
		}
		got := specRow{key: e.Key, platform: e.Platform.String(), name: e.Name, objectID: e.ObjectID, icon: e.Icon,
			unit: e.Unit, devClass: e.DeviceClass, stateClass: stateClassNames[e.StateClass], dec: dec, ec: ec, dis: dis}
		if got != r {
			t.Errorf("0x%X:\n got %+v\nspec %+v", e.Key, got, r)
		}
		if e.ObjectID != snakeCase(e.Name) {
			t.Errorf("0x%X: object_id %q != snake_case(%q)", e.Key, e.ObjectID, e.Name)
		}
		if e.Platform != Sensor && (e.StateClass != SCNone || e.Decimals != 0) {
			t.Errorf("0x%X: sensor-only attributes on a %s", e.Key, e.Platform)
		}
	}
	n := ByKey(KeyVoltageCorrection)
	if n.Min != 50 || n.Max != 150 || n.Step != 0.1 || n.Mode != apipb.NumberMode_NUMBER_MODE_BOX {
		t.Errorf("number parameters %+v", n)
	}
	if o := ByKey(KeyChargeMode).Options; strings.Join(o, ",") != "Off,On,Timer,Smart" {
		t.Errorf("select options %q", o)
	}
}

func TestListMessages(t *testing.T) {
	ids := map[Platform]uint16{Select: 52, Switch: 17, Time: 103, Number: 49, Button: 61, TextSensor: 18, Sensor: 16, BinarySensor: 12}
	stateIDs := map[Platform]uint16{Select: 53, Switch: 26, Time: 104, Number: 50, TextSensor: 27, Sensor: 25, BinarySensor: 21}
	snap := model.Snapshot{}
	for i := range All() {
		e := &All()[i]
		m := e.ListMessage("GBP")
		if apipb.ID(m) != ids[e.Platform] {
			t.Errorf("0x%X: list message %T id %d", e.Key, m, apipb.ID(m))
		}
		// Every list message carries object_id, key and name in fields 1-3 and no unique_id.
		fd := m.ProtoReflect().Descriptor().Fields()
		r := m.ProtoReflect()
		if r.Get(fd.ByNumber(1)).String() != e.ObjectID || uint32(r.Get(fd.ByNumber(2)).Uint()) != e.Key ||
			r.Get(fd.ByNumber(3)).String() != e.Name || r.Get(fd.ByNumber(4)).String() != "" {
			t.Errorf("0x%X: list fields 1-4 wrong: %v", e.Key, m)
		}
		if dis := fd.ByName("disabled_by_default"); dis == nil {
			t.Errorf("0x%X: %T has no disabled_by_default", e.Key, m)
		} else if r.Get(dis).Bool() != e.DisabledByDefault {
			t.Errorf("0x%X: disabled_by_default %v, want %v", e.Key, r.Get(dis).Bool(), e.DisabledByDefault)
		}
		if _, err := proto.Marshal(m); err != nil {
			t.Error(err)
		}
		sm := e.StateMessage(e.State(&snap))
		if e.Stateful() != (sm != nil) || (sm != nil && apipb.ID(sm) != stateIDs[e.Platform]) {
			t.Errorf("0x%X: state message %T", e.Key, sm)
		}
	}
}

func TestListMessageUnit(t *testing.T) {
	for _, cur := range []string{"GBP", "EUR"} {
		m := ByKey(KeyPeakRate).ListMessage(cur).(*apipb.ListEntitiesNumberResponse)
		if m.UnitOfMeasurement != cur+"/kWh" {
			t.Errorf("%s: unit %q", cur, m.UnitOfMeasurement)
		}
	}
}

func connected() model.Snapshot {
	s := model.Snapshot{
		Settings: model.DefaultSettings(), ControllerConnected: true, RecordLen: 76, HasExtended: true, HasPhases: true,
		FirmwareVersion: 0x53, ChargerState: 12, HubDutyLimit: 0x215, FrequencyHz: 50, VoltageV: 241.04,
		MaxCurrentRaw: 0x215, WatchdogCurrent: 0, WatchdogTime: 0xA60, CurrentA: 31.9, PowerW: 7689.2,
		SessionKWh: 1.2345, TotalKWh: 10.5, RS485Errors: 3, CPUTempC: 23.4, CPUTempOK: true, RSSIdBm: -70, RSSIOK: true,
		ClockTrusted: true,
	}
	s.Settings.Mode = model.ModeTimer
	s.Settings.Timers[1] = model.Timer{Enabled: true, Start: 23*60 + 30, End: 5}
	return s
}

func TestStates(t *testing.T) {
	s := connected()
	want := map[uint32]State{
		KeyChargeMode: {Text: "Timer"}, KeyTimer1Enabled: {}, KeyTimer1Start: {Minute: 30}, KeyTimer1End: {Minute: 270},
		KeyTimer2Enabled: {Bool: true}, KeyTimer2Start: {Minute: 1410}, KeyTimer2End: {Minute: 5},
		KeyVoltageCorrection: {Num: 77.8}, KeyChargerState: {Text: "charging"}, KeyChargingCurrent: {Num: 31.9},
		KeyMainsVoltage: {Num: 241.04}, KeyChargingPower: {Num: 7689.2 / 1000}, KeyMainsFrequency: {Num: 50},
		KeySessionEnergy: {Num: 1.2345}, KeyTotalEnergy: {Num: 10.5}, KeyCableConnected: {Bool: true},
		KeyVehicleConnected: {Bool: true}, KeyChargingActive: {Bool: true}, KeyMainsFault: {},
		KeyControllerConnected: {Bool: true}, KeyClockSynced: {Bool: true}, KeyCPUTemperature: {Num: 23.4},
		KeyWiFiSignal: {Num: -70}, KeyRS485Errors: {Num: 3}, KeyFirmwareVersion: {Text: "0x53"},
		KeyPilotCurrentLimit: {Num: 0x215 * 0.06}, KeyWatchdogTimeout: {Num: 0xA60}, KeyWatchdogCurrent: {},
		KeyHardwareMaxCurrent: {Num: 0x215 * 0.06}, KeyRandomStartDelay: {Bool: true}, KeyStartDelayRemaining: {},
	}
	for k, w := range want {
		if got := ByKey(k).State(&s); got != w {
			t.Errorf("0x%X: %+v, want %+v", k, got, w)
		}
	}
	s.StartDelayPending, s.StartDelayRemaining = true, 311200*time.Millisecond
	if got := ByKey(KeyStartDelayRemaining).State(&s).Num; got != 312 {
		t.Errorf("start delay remaining %v", got)
	}
	tm := ByKey(KeyTimer2Start).StateMessage(ByKey(KeyTimer2Start).State(&s)).(*apipb.TimeStateResponse)
	if tm.Hour != 23 || tm.Minute != 30 || tm.Second != 0 || tm.MissingState {
		t.Errorf("time state %v", tm)
	}
	// The Smart mode entities (SPEC §9.6).
	s2 := connected()
	s2.Boost, s2.DispatchesReceived = true, 1796254200
	s2.Settings.Dispatches, _ = model.NewDispatchList([]model.Window{{Start: 1796297400, End: 1796319000}, {Start: 1796254200, End: 1796257800}})
	for k, w := range map[uint32]State{
		KeyBoost: {Bool: true}, KeyNextDispatchStart: {Text: "2026-12-02T23:30:00Z"},
		KeyNextDispatchEnd: {Text: "2026-12-03T00:30:00Z"}, KeyDispatchWindows: {Num: 2},
		KeyDispatchesLastReceived: {Text: "2026-12-02T23:30:00Z"},
	} {
		if got := ByKey(k).State(&s2); got != w {
			t.Errorf("0x%X: %+v, want %+v", k, got, w)
		}
	}
	// The cost settings (SPEC §8.10.1).
	set := time.Date(2026, 12, 2, 23, 30, 0, 0, time.UTC).Unix()
	s = connected()
	s.Settings.Tariff = model.Tariff{PeakRate: 0.3, PeakSet: true, OffPeakRate: 0.07, OffPeakSet: true,
		RatesSetAt: set, OffPeakStart: 1380, OffPeakEnd: 300, Currency: "EUR", SixHourRule: true}
	for k, w := range map[uint32]State{
		KeyPeakRate: {Num: 0.3}, KeyOffPeakRate: {Num: 0.07}, KeyOffPeakStart: {Minute: 1380},
		KeyOffPeakEnd: {Minute: 300}, KeyCurrency: {Text: "EUR"}, KeySixHourRule: {Bool: true},
		KeyRatesLastSet: {Text: "2026-12-02T23:30:00Z"},
	} {
		if got := ByKey(k).State(&s); got != w {
			t.Errorf("0x%X: %+v, want %+v", k, got, w)
		}
	}
	// The charging cost (SPEC §8.10.5).
	s = connected()
	s.Settings.Tariff = model.Tariff{PeakRate: 0.3, PeakSet: true, OffPeakRate: 0.07, OffPeakSet: true}
	s.Cost = model.CostState{OffPeakKWh: 12.5, PeakKWh: 3.25, OffPeakCost: 4.1234, PeakCost: 0.9876}
	s.SessionCost, s.SessionCostKnown, s.PriceBand = 0.26, true, model.BandOffPeak
	for k, w := range map[uint32]State{
		KeyOffPeakEnergy: {Num: 12.5}, KeyPeakEnergy: {Num: 3.25}, KeyOffPeakCost: {Num: 4.1234},
		KeyPeakCost: {Num: 0.9876}, KeySessionCost: {Num: 0.26}, KeyPriceBand: {Text: "off-peak"},
	} {
		if got := ByKey(k).State(&s); got != w {
			t.Errorf("cost 0x%X: %+v, want %+v", k, got, w)
		}
	}
	// With the default tariff: the window and currency defaults, the rule off.
	s = connected()
	for k, w := range map[uint32]State{
		KeyOffPeakStart: {Minute: 1410}, KeyOffPeakEnd: {Minute: 330}, KeyCurrency: {Text: "GBP"}, KeySixHourRule: {},
	} {
		if got := ByKey(k).State(&s); got != w {
			t.Errorf("default 0x%X: %+v, want %+v", k, got, w)
		}
	}
	// The §7.5 predicates: 7 is cable only, 9 adds vehicle, 3 is a mains fault.
	for _, c := range []struct {
		st                   uint8
		cable, veh, chg, flt bool
	}{{6, false, false, false, false}, {7, true, false, false, false}, {9, true, true, false, false},
		{11, true, true, true, false}, {17, false, false, false, false}, {18, true, true, false, false},
		{3, false, false, false, true}, {200, false, false, false, false}} {
		s.ChargerState = c.st
		got := [4]bool{ByKey(KeyCableConnected).State(&s).Bool, ByKey(KeyVehicleConnected).State(&s).Bool,
			ByKey(KeyChargingActive).State(&s).Bool, ByKey(KeyMainsFault).State(&s).Bool}
		if got != [4]bool{c.cable, c.veh, c.chg, c.flt} {
			t.Errorf("state %d: %v", c.st, got)
		}
	}
}

// TestMissing checks the SPEC §9.5 missing-state rules.
func TestMissing(t *testing.T) {
	unset := []uint32{KeyNextDispatchStart, KeyNextDispatchEnd, KeyDispatchesLastReceived, KeyPeakRate, KeyOffPeakRate, KeyRatesLastSet,
		KeyOffPeakCost, KeyPeakCost, KeySessionCost, KeyPriceBand, KeyNextBackfillBlock}
	disconnected := []uint32{KeyChargerState, KeyChargingCurrent, KeyMainsVoltage, KeyChargingPower, KeyMainsFrequency,
		KeyCableConnected, KeyVehicleConnected, KeyChargingActive, KeyMainsFault, KeyFirmwareVersion,
		KeyPilotCurrentLimit, KeyHardwareMaxCurrent, KeyWatchdogTimeout, KeyWatchdogCurrent}
	short66 := []uint32{KeyWatchdogTimeout, KeyWatchdogCurrent, KeyHardwareMaxCurrent, KeyChargingCurrent, KeyChargingPower}
	short76 := []uint32{KeyChargingCurrent, KeyChargingPower}
	check := func(name string, s model.Snapshot, miss []uint32) {
		set := map[uint32]bool{}
		for _, k := range append(slices.Clone(miss), unset...) {
			set[k] = true
		}
		for i := range All() {
			e := &All()[i]
			if !e.Stateful() {
				continue
			}
			if got := e.State(&s).Missing; got != set[e.Key] {
				t.Errorf("%s: 0x%X %s missing=%v, want %v", name, e.Key, e.ObjectID, got, set[e.Key])
			}
		}
	}
	check("connected", connected(), nil)
	s := connected()
	s.ControllerConnected = false
	check("disconnected", s, disconnected)
	s = connected()
	s.RecordLen, s.HasExtended, s.HasPhases = 31, false, false
	check("len31", s, short66)
	s = connected()
	s.RecordLen, s.HasPhases = 66, false
	check("len66", s, short76)
	s = connected()
	s.CPUTempOK, s.RSSIOK = false, false
	check("sysinfo", s, []uint32{KeyCPUTemperature, KeyWiFiSignal})
	// Switches have no missing_state on the wire.
	if m := ByKey(KeyTimer1Enabled).StateMessage(State{Missing: true}); m.ProtoReflect().Descriptor().Fields().ByName("missing_state") != nil {
		t.Error("SwitchState has missing_state")
	}
}

func TestEqual(t *testing.T) {
	v := ByKey(KeyMainsVoltage)  // 1 decimal
	p := ByKey(KeyChargingPower) // 2 decimals (kW)
	e := ByKey(KeySessionEnergy) // 3 decimals
	for _, c := range []struct {
		e    *Entity
		a, b State
		eq   bool
	}{
		{v, num(241.04), num(241.02), true},
		{v, num(241.04), num(241.06), false},
		{p, num(7.6892), num(7.6894), true},
		{p, num(7.684), num(7.686), false},
		{e, num(1.2341), num(1.2344), true},
		{e, num(1.2344), num(1.2346), false},
		{v, missing, num(0), false},
		{v, missing, missing, true},
		{ByKey(KeyChargeMode), text("On"), text("On"), true},
		{ByKey(KeyChargeMode), text("On"), text("Off"), false},
		{ByKey(KeyVoltageCorrection), num(77.8), num(77.80000001), true},
		{v, num(math.NaN()), num(1), false},
	} {
		if got := c.e.Equal(c.a, c.b); got != c.eq {
			t.Errorf("%s %+v vs %+v: %v", c.e.ObjectID, c.a, c.b, got)
		}
	}
}

func TestDecode(t *testing.T) {
	for _, c := range []struct {
		name string
		in   proto.Message
		cmd  model.Command
		key  uint32
		err  error
	}{
		{"t1 on", &apipb.SwitchCommandRequest{Key: KeyTimer1Enabled, State: true}, model.SetTimerEnabled{Index: 0, Enabled: true}, KeyTimer1Enabled, nil},
		{"t2 off", &apipb.SwitchCommandRequest{Key: KeyTimer2Enabled}, model.SetTimerEnabled{Index: 1}, KeyTimer2Enabled, nil},
		{"delay off", &apipb.SwitchCommandRequest{Key: KeyRandomStartDelay}, model.SetRandomStartDelay{}, KeyRandomStartDelay, nil},
		{"switch wrong key", &apipb.SwitchCommandRequest{Key: KeyChargeMode}, nil, 0, ErrUnknownEntity},
		{"switch no key", &apipb.SwitchCommandRequest{Key: 0x9999}, nil, 0, ErrUnknownEntity},
		{"number ok", &apipb.NumberCommandRequest{Key: KeyVoltageCorrection, State: 77.8}, model.SetVoltageCorrection{Percent: 77.8}, KeyVoltageCorrection, nil},
		{"number min", &apipb.NumberCommandRequest{Key: KeyVoltageCorrection, State: 50}, model.SetVoltageCorrection{Percent: 50}, KeyVoltageCorrection, nil},
		{"number max", &apipb.NumberCommandRequest{Key: KeyVoltageCorrection, State: 150}, model.SetVoltageCorrection{Percent: 150}, KeyVoltageCorrection, nil},
		{"number low", &apipb.NumberCommandRequest{Key: KeyVoltageCorrection, State: 49.9}, nil, KeyVoltageCorrection, ErrInvalidValue},
		{"number high", &apipb.NumberCommandRequest{Key: KeyVoltageCorrection, State: 150.1}, nil, KeyVoltageCorrection, ErrInvalidValue},
		{"number NaN", &apipb.NumberCommandRequest{Key: KeyVoltageCorrection, State: float32(math.NaN())}, nil, KeyVoltageCorrection, ErrInvalidValue},
		{"number Inf", &apipb.NumberCommandRequest{Key: KeyVoltageCorrection, State: float32(math.Inf(1))}, nil, KeyVoltageCorrection, ErrInvalidValue},
		{"select On", &apipb.SelectCommandRequest{Key: KeyChargeMode, State: "On"}, model.SetMode{Mode: model.ModeOn}, KeyChargeMode, nil},
		{"select Timer", &apipb.SelectCommandRequest{Key: KeyChargeMode, State: "Timer"}, model.SetMode{Mode: model.ModeTimer}, KeyChargeMode, nil},
		{"select lower", &apipb.SelectCommandRequest{Key: KeyChargeMode, State: "on"}, nil, KeyChargeMode, ErrInvalidValue},
		{"select junk", &apipb.SelectCommandRequest{Key: KeyChargeMode, State: "Off "}, nil, KeyChargeMode, ErrInvalidValue},
		{"boost on", &apipb.SwitchCommandRequest{Key: KeyBoost, State: true}, model.SetBoost{On: true}, KeyBoost, nil},
		{"button", &apipb.ButtonCommandRequest{Key: KeyResetBridge}, model.ResetBridge{}, KeyResetBridge, nil},
		{"restart", &apipb.ButtonCommandRequest{Key: KeyRestart}, model.Reboot{}, KeyRestart, nil},
		{"button wrong", &apipb.ButtonCommandRequest{Key: KeyTimer1Enabled}, nil, 0, ErrUnknownEntity},
		{"button no key", &apipb.ButtonCommandRequest{Key: 0x1041}, nil, 0, ErrUnknownEntity},
		{"time t1 start", &apipb.TimeCommandRequest{Key: KeyTimer1Start, Hour: 0, Minute: 30, Second: 59}, model.SetTimerStart{Index: 0, Minute: 30}, KeyTimer1Start, nil},
		{"time t1 end", &apipb.TimeCommandRequest{Key: KeyTimer1End, Hour: 5, Minute: 30}, model.SetTimerEnd{Index: 0, Minute: 330}, KeyTimer1End, nil},
		{"time t2 start", &apipb.TimeCommandRequest{Key: KeyTimer2Start, Hour: 23, Minute: 59}, model.SetTimerStart{Index: 1, Minute: 1439}, KeyTimer2Start, nil},
		{"time t2 end", &apipb.TimeCommandRequest{Key: KeyTimer2End}, model.SetTimerEnd{Index: 1}, KeyTimer2End, nil},
		{"time hour", &apipb.TimeCommandRequest{Key: KeyTimer2End, Hour: 24}, nil, KeyTimer2End, ErrInvalidValue},
		{"time minute", &apipb.TimeCommandRequest{Key: KeyTimer2End, Minute: 60}, nil, KeyTimer2End, ErrInvalidValue},
		{"time wrong key", &apipb.TimeCommandRequest{Key: KeyTotalEnergy}, nil, 0, ErrUnknownEntity},
		{"F2_1 peak rate", &apipb.NumberCommandRequest{Key: KeyPeakRate, State: 0.3}, model.SetRate{Peak: true, Value: 0.3}, KeyPeakRate, nil},
		{"F2_1 off-peak rate", &apipb.NumberCommandRequest{Key: KeyOffPeakRate, State: 0.07}, model.SetRate{Value: 0.07}, KeyOffPeakRate, nil},
		{"F2_1 rate zero", &apipb.NumberCommandRequest{Key: KeyPeakRate}, model.SetRate{Peak: true}, KeyPeakRate, nil},
		{"F2_1 rate max", &apipb.NumberCommandRequest{Key: KeyOffPeakRate, State: 10}, model.SetRate{Value: 10}, KeyOffPeakRate, nil},
		{"F2_1 rate negative", &apipb.NumberCommandRequest{Key: KeyPeakRate, State: -0.01}, nil, KeyPeakRate, ErrInvalidValue},
		{"F2_1 rate high", &apipb.NumberCommandRequest{Key: KeyPeakRate, State: 10.01}, nil, KeyPeakRate, ErrInvalidValue},
		{"F2_1 rate NaN", &apipb.NumberCommandRequest{Key: KeyOffPeakRate, State: float32(math.NaN())}, nil, KeyOffPeakRate, ErrInvalidValue},
		{"F2_1 rate Inf", &apipb.NumberCommandRequest{Key: KeyOffPeakRate, State: float32(math.Inf(1))}, nil, KeyOffPeakRate, ErrInvalidValue},
		{"F2_1 off-peak start", &apipb.TimeCommandRequest{Key: KeyOffPeakStart, Hour: 23, Minute: 30}, model.SetOffPeakStart{Minute: 1410}, KeyOffPeakStart, nil},
		{"F2_1 off-peak end", &apipb.TimeCommandRequest{Key: KeyOffPeakEnd, Hour: 5, Minute: 30}, model.SetOffPeakEnd{Minute: 330}, KeyOffPeakEnd, nil},
		{"F2_1 off-peak hour", &apipb.TimeCommandRequest{Key: KeyOffPeakEnd, Hour: 24}, nil, KeyOffPeakEnd, ErrInvalidValue},
		{"F2_1 currency", &apipb.SelectCommandRequest{Key: KeyCurrency, State: "EUR"}, model.SetCurrency{Code: "EUR"}, KeyCurrency, nil},
		{"F2_1 currency lower case", &apipb.SelectCommandRequest{Key: KeyCurrency, State: "eur"}, nil, KeyCurrency, ErrInvalidValue},
		{"F2_1 currency unknown", &apipb.SelectCommandRequest{Key: KeyCurrency, State: "XXX"}, nil, KeyCurrency, ErrInvalidValue},
		{"F2_1 a mode sent to Currency", &apipb.SelectCommandRequest{Key: KeyCurrency, State: "On"}, nil, KeyCurrency, ErrInvalidValue},
		{"F2_1 a currency sent to Charge Mode", &apipb.SelectCommandRequest{Key: KeyChargeMode, State: "EUR"}, nil, KeyChargeMode, ErrInvalidValue},
		{"F2_1 six-hour rule on", &apipb.SwitchCommandRequest{Key: KeySixHourRule, State: true}, model.SetSixHourRule{On: true}, KeySixHourRule, nil},
		{"F2_1 six-hour rule off", &apipb.SwitchCommandRequest{Key: KeySixHourRule}, model.SetSixHourRule{}, KeySixHourRule, nil},
	} {
		cmd, key, err := Decode(c.in)
		if cmd != c.cmd || key != c.key || (c.err == nil) != (err == nil) || (c.err != nil && !errors.Is(err, c.err)) {
			t.Errorf("%s: got (%#v, 0x%X, %v), want (%#v, 0x%X, %v)", c.name, cmd, key, err, c.cmd, c.key, c.err)
		}
	}
	if _, _, err := Decode(&apipb.PingRequest{}); err == nil {
		t.Error("PingRequest decoded as a command")
	}
	// Every controllable entity decodes.
	for i := range All() {
		e := &All()[i]
		var m proto.Message
		switch e.Platform {
		case Switch:
			m = &apipb.SwitchCommandRequest{Key: e.Key}
		case Time:
			m = &apipb.TimeCommandRequest{Key: e.Key}
		case Button:
			m = &apipb.ButtonCommandRequest{Key: e.Key}
		case Select:
			m = &apipb.SelectCommandRequest{Key: e.Key, State: e.Options[0]}
		case Number:
			m = &apipb.NumberCommandRequest{Key: e.Key, State: e.Min}
		default:
			continue
		}
		if _, _, err := Decode(m); err != nil {
			t.Errorf("0x%X: %v", e.Key, err)
		}
	}
}

func TestF1_17_NewEntities(t *testing.T) {
	want := map[uint32]Platform{
		KeyBoost: Switch, KeyNextDispatchStart: TextSensor, KeyNextDispatchEnd: TextSensor,
		KeyDispatchWindows: Sensor, KeyDispatchesLastReceived: TextSensor,
	}
	for k, p := range want {
		if e := ByKey(k); e == nil || e.Platform != p {
			t.Errorf("0x%X: %+v, want platform %v", k, e, p)
		}
	}
	dis := map[uint32]bool{KeyNextDispatchStart: true, KeyNextDispatchEnd: true, KeyDispatchWindows: true, KeyDispatchesLastReceived: true,
		// The cost settings (step 7.4) are disabled by default as well.
		KeyPeakRate: true, KeyOffPeakRate: true, KeyOffPeakStart: true, KeyOffPeakEnd: true, KeyCurrency: true,
		KeySixHourRule: true, KeyRatesLastSet: true, KeyOffPeakEnergy: true, KeyPeakEnergy: true,
		KeyOffPeakCost: true, KeyPeakCost: true, KeySessionCost: true, KeyPriceBand: true,
		KeyUnconfirmedBlocks: true, KeyNextBackfillBlock: true}
	seen := map[uint32]bool{}
	for i := range All() {
		e := &All()[i]
		if e.DisabledByDefault != dis[e.Key] {
			t.Errorf("0x%X: DisabledByDefault %v", e.Key, e.DisabledByDefault)
		}
		if seen[e.Key] {
			t.Errorf("key 0x%X used twice", e.Key)
		}
		seen[e.Key] = true
	}
	if ByKey(KeyBoost).DisabledByDefault || ByKey(KeyChargeMode).DisabledByDefault {
		t.Error("Boost or Charge Mode disabled by default")
	}
}

func TestF2_12_SettingsEntities(t *testing.T) {
	want := map[uint32]Platform{
		KeyPeakRate: Number, KeyOffPeakRate: Number, KeyOffPeakStart: Time, KeyOffPeakEnd: Time,
		KeyCurrency: Select, KeySixHourRule: Switch, KeyRatesLastSet: TextSensor,
	}
	for k, p := range want {
		e := ByKey(k)
		if e == nil || e.Platform != p || !e.DisabledByDefault {
			t.Errorf("0x%X: %+v, want platform %v, disabled by default", k, e, p)
		}
	}
	if o := ByKey(KeyCurrency).Options; len(o) != 11 || o[0] != "GBP" {
		t.Errorf("currency options %q", o)
	}
}

// TestF2_12_CostEntities checks the six cost entities of SPEC §9.6.
func TestF2_12_CostEntities(t *testing.T) {
	want := []struct {
		key             uint32
		platform        Platform
		devClass, class string
		unit            string
	}{
		{KeyOffPeakEnergy, Sensor, "energy", "total_increasing", "kWh"},
		{KeyPeakEnergy, Sensor, "energy", "total_increasing", "kWh"},
		{KeyOffPeakCost, Sensor, "monetary", "total", "GBP"},
		{KeyPeakCost, Sensor, "monetary", "total", "GBP"},
		{KeySessionCost, Sensor, "monetary", "", "GBP"},
		{KeyPriceBand, TextSensor, "", "", ""},
	}
	for _, w := range want {
		e := ByKey(w.key)
		if e == nil {
			t.Fatalf("0x%X missing", w.key)
		}
		if e.Platform != w.platform || e.DeviceClass != w.devClass || stateClassNames[e.StateClass] != w.class || !e.DisabledByDefault {
			t.Errorf("0x%X: %+v", w.key, e)
		}
		var unit string
		switch m := e.ListMessage("GBP").(type) {
		case *apipb.ListEntitiesSensorResponse:
			unit = m.UnitOfMeasurement
		case *apipb.ListEntitiesTextSensorResponse:
		default:
			t.Fatalf("0x%X: %T", w.key, m)
		}
		if unit != w.unit {
			t.Errorf("0x%X: unit %q, want %q", w.key, unit, w.unit)
		}
	}
}

// TestF2_8_CostUnknownUntilRates checks that cost is missing until both rates are set (SPEC §8.10.5).
func TestF2_8_CostUnknownUntilRates(t *testing.T) {
	costs := []uint32{KeyOffPeakCost, KeyPeakCost}
	energy := []uint32{KeyOffPeakEnergy, KeyPeakEnergy}
	for _, c := range []struct {
		peak, off bool
		costsOK   bool
	}{{false, false, false}, {true, false, false}, {false, true, false}, {true, true, true}} {
		s := connected()
		s.Settings.Tariff = model.Tariff{PeakSet: c.peak, OffPeakSet: c.off}
		for _, k := range costs {
			if got := ByKey(k).State(&s); got.Missing == c.costsOK || (c.costsOK && got.Num != 0) {
				t.Errorf("peak=%v off=%v 0x%X: %+v", c.peak, c.off, k, got)
			}
		}
		for _, k := range energy {
			if got := ByKey(k).State(&s); got.Missing {
				t.Errorf("peak=%v off=%v 0x%X energy missing", c.peak, c.off, k)
			}
		}
	}
}

func TestF3_BackfillEntities(t *testing.T) {
	b := model.BackfillBlock{
		Entry: model.LogEntry{
			Start:    time.Date(2026, 12, 2, 23, 30, 0, 0, time.UTC).Unix(),
			KWh:      3.5,
			OffPeak:  true,
			Priced:   true,
			Rate:     0.07,
			Cost:     0.245,
			Standard: true,
		},
		OffPeakKWh:  12.5,
		PeakKWh:     3.25,
		OffPeakCost: 0.875,
		PeakCost:    0.975,
	}
	s := connected()
	s.Settings.Tariff.Currency = ""
	s.UnconfirmedBlocks = 2
	s.HasNextBackfill = true
	s.NextBackfill = b

	if got := ByKey(KeyUnconfirmedBlocks).State(&s); got != num(2) {
		t.Errorf("unconfirmed blocks = %+v", got)
	}
	gotPayload := ByKey(KeyNextBackfillBlock).State(&s)
	wantPayload := "v1 2026-12-02T23:30:00Z 3.500000 off-peak 0.0700 0.2450 s 12.500000 3.250000 0.8750 0.9750 " + config.CurrencyDefault
	if gotPayload != text(wantPayload) {
		t.Errorf("payload = %+v, want %q", gotPayload, wantPayload)
	}
	// Missing when clock untrusted or queue empty, while count remains non-missing.
	s.ClockTrusted = false
	if !ByKey(KeyNextBackfillBlock).State(&s).Missing {
		t.Error("NextBackfillBlock must be missing when clock untrusted")
	}
	if ByKey(KeyUnconfirmedBlocks).State(&s) != num(2) {
		t.Error("UnconfirmedBlocks missing when clock untrusted")
	}
	s.ClockTrusted = true
	s.HasNextBackfill = false
	s.UnconfirmedBlocks = 0
	if !ByKey(KeyNextBackfillBlock).State(&s).Missing || ByKey(KeyUnconfirmedBlocks).State(&s) != num(0) {
		t.Error("empty backfill state wrong")
	}

	// Unpriced entry with all flags formats "-" for rate and cost.
	unpriced := model.BackfillBlock{
		Entry: model.LogEntry{
			Start:    time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC).Unix(),
			KWh:      999999.999999,
			OffPeak:  false,
			Standard: true, Dispatch: true, OverCap: true, Untimed: true,
		},
		OffPeakKWh:  999999999.123456,
		PeakKWh:     999999999.123456,
		OffPeakCost: 999999999.1234,
		PeakCost:    999999999.1234,
	}
	maxPayload := FormatBackfillPayload(model.BackfillBlock{
		Entry: model.LogEntry{
			Start: unpriced.Entry.Start, KWh: 99999.999999, OffPeak: false,
			Priced: true, Rate: 10, Cost: 999999.9999,
			Standard: true, Dispatch: true, OverCap: true, Untimed: true,
		},
		OffPeakKWh: 999999.999999, PeakKWh: 999999.999999, OffPeakCost: 9999999.9999, PeakCost: 9999999.9999,
	}, "EUR")
	if len(maxPayload) > 146 || len(maxPayload) > 255 {
		t.Errorf("maxPayload len = %d (%q)", len(maxPayload), maxPayload)
	}
	if got := FormatBackfillPayload(unpriced, "EUR"); !strings.Contains(got, " peak - - sdcu ") || !strings.HasSuffix(got, " EUR") {
		t.Errorf("unpriced payload = %q", got)
	}
}

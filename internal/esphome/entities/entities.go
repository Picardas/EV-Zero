// SPDX-License-Identifier: MIT

// Package entities holds EV-Zero's ESPHome entity table (SPEC §9.6) and maps Snapshots to state
// messages (SPEC §9.5) and entity commands to model.Commands (SPEC §9.4).
package entities

import (
	"fmt"
	"math"
	"strings"

	"google.golang.org/protobuf/proto"

	"github.com/Picardas/ev-zero/internal/esphome/apipb"
	"github.com/Picardas/ev-zero/internal/model"
)

// Platform is an ESPHome entity platform.
type Platform uint8

// Platforms used by EV-Zero.
const (
	Select Platform = iota + 1
	Switch
	Time
	Number
	Button
	TextSensor
	Sensor
	BinarySensor
)

var platformNames = map[Platform]string{
	Select: "select", Switch: "switch", Time: "time", Number: "number", Button: "button",
	TextSensor: "text_sensor", Sensor: "sensor", BinarySensor: "binary_sensor",
}

// String returns the ESPHome platform name, e.g. "binary_sensor".
func (p Platform) String() string {
	if n, ok := platformNames[p]; ok {
		return n
	}
	return fmt.Sprintf("Platform(%d)", p)
}

// Entity categories and sensor state classes, as in the pinned api.proto.
const (
	CatNone   = apipb.EntityCategory_ENTITY_CATEGORY_NONE
	CatConfig = apipb.EntityCategory_ENTITY_CATEGORY_CONFIG
	CatDiag   = apipb.EntityCategory_ENTITY_CATEGORY_DIAGNOSTIC

	SCNone            = apipb.SensorStateClass_STATE_CLASS_NONE
	SCMeasurement     = apipb.SensorStateClass_STATE_CLASS_MEASUREMENT
	SCTotalIncreasing = apipb.SensorStateClass_STATE_CLASS_TOTAL_INCREASING
	SCTotal           = apipb.SensorStateClass_STATE_CLASS_TOTAL
)

// State is one entity's value. Which field is meaningful depends on the platform.
type State struct {
	Missing bool    // ESPHome missing_state (shown as "unknown" in HA)
	Bool    bool    // switch, binary_sensor
	Num     float64 // sensor, number
	Text    string  // text_sensor, select
	Minute  uint16  // time: minutes since midnight
}

// Entity is one row of the §9.6 table.
type Entity struct {
	Key         uint32
	Platform    Platform
	Name        string
	ObjectID    string
	Icon        string
	Unit        string
	DeviceClass string
	StateClass  apipb.SensorStateClass
	Decimals    int32 // sensor accuracy_decimals
	Category    apipb.EntityCategory
	// DisabledByDefault: hidden in Home Assistant until the user enables it (SPEC §9.6, Dis column).
	DisabledByDefault bool

	Min, Max, Step float32          // number
	Mode           apipb.NumberMode // number
	Options        []string         // select

	// Slow marks the sensors pushed at most every config.SlowSensorInterval (SPEC §9.5).
	Slow bool

	get func(s *model.Snapshot) State
}

// Stateful reports whether the entity has a state (every platform but the button).
func (e *Entity) Stateful() bool { return e.Platform != Button }

// State returns the entity's state in s, applying the missing-state rules of SPEC §9.5.
func (e *Entity) State(s *model.Snapshot) State {
	if e.get == nil {
		return State{}
	}
	st := e.get(s)
	if st.Missing {
		return State{Missing: true}
	}
	return st
}

// Equal reports whether a and b would look the same in HA: sensors are compared at their
// published precision (SPEC §9.5), everything else exactly.
func (e *Entity) Equal(a, b State) bool {
	if a.Missing || b.Missing {
		return a.Missing == b.Missing
	}
	switch e.Platform {
	case Sensor:
		return quantize(a.Num, e.Decimals) == quantize(b.Num, e.Decimals)
	case Number:
		return float32(a.Num) == float32(b.Num)
	default:
		return a == b
	}
}

func quantize(v float64, dec int32) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return v
	}
	p := math.Pow10(int(dec))
	return math.Round(v*p) / p
}

// ListMessage returns the entity's ListEntities*Response. cur is the currency code that replaces
// {cur} in the unit (SPEC §9.6).
func (e *Entity) ListMessage(cur string) proto.Message {
	unit := strings.ReplaceAll(e.Unit, "{cur}", cur)
	switch e.Platform {
	case Select:
		return &apipb.ListEntitiesSelectResponse{ObjectId: e.ObjectID, Key: e.Key, Name: e.Name,
			Icon: e.Icon, Options: e.Options, EntityCategory: e.Category, DisabledByDefault: e.DisabledByDefault}
	case Switch:
		return &apipb.ListEntitiesSwitchResponse{ObjectId: e.ObjectID, Key: e.Key, Name: e.Name,
			Icon: e.Icon, EntityCategory: e.Category, DisabledByDefault: e.DisabledByDefault, DeviceClass: e.DeviceClass}
	case Time:
		return &apipb.ListEntitiesTimeResponse{ObjectId: e.ObjectID, Key: e.Key, Name: e.Name,
			Icon: e.Icon, EntityCategory: e.Category, DisabledByDefault: e.DisabledByDefault}
	case Number:
		return &apipb.ListEntitiesNumberResponse{ObjectId: e.ObjectID, Key: e.Key, Name: e.Name,
			Icon: e.Icon, MinValue: e.Min, MaxValue: e.Max, Step: e.Step, EntityCategory: e.Category, DisabledByDefault: e.DisabledByDefault,
			UnitOfMeasurement: unit, Mode: e.Mode, DeviceClass: e.DeviceClass}
	case Button:
		return &apipb.ListEntitiesButtonResponse{ObjectId: e.ObjectID, Key: e.Key, Name: e.Name,
			Icon: e.Icon, EntityCategory: e.Category, DisabledByDefault: e.DisabledByDefault, DeviceClass: e.DeviceClass}
	case TextSensor:
		return &apipb.ListEntitiesTextSensorResponse{ObjectId: e.ObjectID, Key: e.Key, Name: e.Name,
			Icon: e.Icon, EntityCategory: e.Category, DisabledByDefault: e.DisabledByDefault, DeviceClass: e.DeviceClass}
	case Sensor:
		return &apipb.ListEntitiesSensorResponse{ObjectId: e.ObjectID, Key: e.Key, Name: e.Name,
			Icon: e.Icon, UnitOfMeasurement: unit, AccuracyDecimals: e.Decimals,
			DeviceClass: e.DeviceClass, StateClass: e.StateClass, EntityCategory: e.Category, DisabledByDefault: e.DisabledByDefault}
	case BinarySensor:
		return &apipb.ListEntitiesBinarySensorResponse{ObjectId: e.ObjectID, Key: e.Key, Name: e.Name,
			DeviceClass: e.DeviceClass, Icon: e.Icon, EntityCategory: e.Category, DisabledByDefault: e.DisabledByDefault}
	}
	return nil
}

// StateMessage returns the *StateResponse for st, or nil for the button. SwitchState has no
// missing_state field (SPEC §9.5); switches always have a value.
func (e *Entity) StateMessage(st State) proto.Message {
	switch e.Platform {
	case Select:
		return &apipb.SelectStateResponse{Key: e.Key, State: st.Text, MissingState: st.Missing}
	case Switch:
		return &apipb.SwitchStateResponse{Key: e.Key, State: st.Bool}
	case Time:
		m := &apipb.TimeStateResponse{Key: e.Key, MissingState: st.Missing}
		if !st.Missing {
			m.Hour, m.Minute = uint32(st.Minute/60), uint32(st.Minute%60)
		}
		return m
	case Number:
		return &apipb.NumberStateResponse{Key: e.Key, State: float32(st.Num), MissingState: st.Missing}
	case TextSensor:
		return &apipb.TextSensorStateResponse{Key: e.Key, State: st.Text, MissingState: st.Missing}
	case Sensor:
		return &apipb.SensorStateResponse{Key: e.Key, State: float32(st.Num), MissingState: st.Missing}
	case BinarySensor:
		return &apipb.BinarySensorStateResponse{Key: e.Key, State: st.Bool, MissingState: st.Missing}
	}
	return nil
}

var byKey = func() map[uint32]*Entity {
	m := make(map[uint32]*Entity, len(table))
	for i := range table {
		m[table[i].Key] = &table[i]
	}
	return m
}()

// All returns the entity table in ListEntities order. Callers must not modify it.
func All() []Entity { return table }

// ByKey returns the entity with key k, or nil.
func ByKey(k uint32) *Entity { return byKey[k] }

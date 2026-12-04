// SPDX-License-Identifier: MIT

package entities

import (
	"fmt"
	"math"

	"github.com/Picardas/ev-zero/internal/config"
	"github.com/Picardas/ev-zero/internal/eoproto"
	"github.com/Picardas/ev-zero/internal/esphome/apipb"
	"github.com/Picardas/ev-zero/internal/model"
)

// Entity keys (SPEC §9.6): 0x1xxx config and control, 0x2xxx main sensors, 0x3xxx binary
// sensors, 0x4xxx diagnostics.
const (
	KeyChargeMode             = 0x1001
	KeyTimer1Enabled          = 0x1010
	KeyTimer1Start            = 0x1011
	KeyTimer1End              = 0x1012
	KeyTimer2Enabled          = 0x1020
	KeyTimer2Start            = 0x1021
	KeyTimer2End              = 0x1022
	KeyVoltageCorrection      = 0x1030
	KeyResetBridge            = 0x1040
	KeyRandomStartDelay       = 0x1050
	KeyRestart                = 0x1060
	KeyBoost                  = 0x1070
	KeyPeakRate               = 0x1080
	KeyOffPeakRate            = 0x1081
	KeyOffPeakStart           = 0x1082
	KeyOffPeakEnd             = 0x1083
	KeyCurrency               = 0x1084
	KeySixHourRule            = 0x1085
	KeyChargerState           = 0x2001
	KeyChargingCurrent        = 0x2002
	KeyMainsVoltage           = 0x2003
	KeyChargingPower          = 0x2004
	KeyMainsFrequency         = 0x2005
	KeySessionEnergy          = 0x2006
	KeyTotalEnergy            = 0x2007
	KeyStatus                 = 0x2008
	KeyNextDispatchStart      = 0x2010
	KeyNextDispatchEnd        = 0x2011
	KeyDispatchWindows        = 0x2012
	KeyDispatchesLastReceived = 0x2013
	KeyRatesLastSet           = 0x2026
	KeyOffPeakEnergy          = 0x2020
	KeyPeakEnergy             = 0x2021
	KeyOffPeakCost            = 0x2022
	KeyPeakCost               = 0x2023
	KeySessionCost            = 0x2024
	KeyPriceBand              = 0x2025
	KeyUnconfirmedBlocks      = 0x2027
	KeyNextBackfillBlock      = 0x2028
	KeyCableConnected         = 0x3001
	KeyVehicleConnected       = 0x3002
	KeyChargingActive         = 0x3003
	KeyMainsFault             = 0x3004
	KeyControllerConnected    = 0x3005
	KeyClockSynced            = 0x3006
	KeyCPUTemperature         = 0x4001
	KeyWiFiSignal             = 0x4002
	KeyRS485Errors            = 0x4003
	KeyFirmwareVersion        = 0x4004
	KeyPilotCurrentLimit      = 0x4005
	KeyWatchdogTimeout        = 0x4006
	KeyWatchdogCurrent        = 0x4007
	KeyHardwareMaxCurrent     = 0x4008
	KeyStartDelayRemaining    = 0x4009
)

// FormatBackfillPayload renders one unconfirmed block together with the cumulative lifetime
// totals immediately after that block closed as a v1 text payload (SPEC §8.10.6).
func FormatBackfillPayload(b model.BackfillBlock, currency string) string {
	if currency == "" {
		currency = config.CurrencyDefault
	}
	e := b.Entry
	band := "peak"
	if e.OffPeak {
		band = "off-peak"
	}
	rate, cost := "-", "-"
	if e.Priced {
		rate, cost = fmt.Sprintf("%.4f", e.Rate), fmt.Sprintf("%.4f", e.Cost)
	}
	flags := ""
	for _, f := range []struct {
		on bool
		c  byte
	}{{e.Standard, 's'}, {e.Dispatch, 'd'}, {e.OverCap, 'c'}, {e.Untimed, 'u'}} {
		if f.on {
			flags += string(f.c)
		}
	}
	if flags == "" {
		flags = "-"
	}
	return fmt.Sprintf("v1 %s %.6f %s %s %s %s %.6f %.6f %.4f %.4f %s",
		model.FormatTime(e.Start), e.KWh, band, rate, cost, flags,
		b.OffPeakKWh, b.PeakKWh, b.OffPeakCost, b.PeakCost, currency)
}

var missing = State{Missing: true}

func num(v float64) State  { return State{Num: v} }
func flag(b bool) State    { return State{Bool: b} }
func text(t string) State  { return State{Text: t} }
func clock(m uint16) State { return State{Minute: m} }

// stamp is the time as text, or missing if unix is 0 (SPEC §9.5).
func stamp(unix int64) State {
	if unix == 0 {
		return missing
	}
	return text(model.FormatTime(unix))
}

// rate is a tariff rate, missing until it has been set (SPEC §8.10.1).
func rate(peak bool) func(s *model.Snapshot) State {
	return func(s *model.Snapshot) State {
		t := s.Settings.Tariff
		switch {
		case peak && t.PeakSet:
			return num(t.PeakRate)
		case !peak && t.OffPeakSet:
			return num(t.OffPeakRate)
		}
		return missing
	}
}

// board gates a value on controller_connected (SPEC §9.5).
func board(f func(s *model.Snapshot) State) func(s *model.Snapshot) State {
	return func(s *model.Snapshot) State {
		if !s.ControllerConnected {
			return missing
		}
		return f(s)
	}
}

// extended gates on a record of at least 66 characters, phases on at least 76 (SPEC §9.5).
func extended(f func(s *model.Snapshot) float64) func(s *model.Snapshot) State {
	return board(func(s *model.Snapshot) State {
		if !s.HasExtended {
			return missing
		}
		return num(f(s))
	})
}

func phases(f func(s *model.Snapshot) float64) func(s *model.Snapshot) State {
	return board(func(s *model.Snapshot) State {
		if !s.HasPhases {
			return missing
		}
		return num(f(s))
	})
}

func boardNum(f func(s *model.Snapshot) float64) func(s *model.Snapshot) State {
	return board(func(s *model.Snapshot) State { return num(f(s)) })
}

func boardFlag(pred func(uint8) bool) func(s *model.Snapshot) State {
	return board(func(s *model.Snapshot) State { return flag(pred(s.ChargerState)) })
}

func timerEnabled(i int) func(s *model.Snapshot) State {
	return func(s *model.Snapshot) State { return flag(s.Settings.Timers[i].Enabled) }
}

func timerStart(i int) func(s *model.Snapshot) State {
	return func(s *model.Snapshot) State { return clock(s.Settings.Timers[i].Start) }
}

func timerEnd(i int) func(s *model.Snapshot) State {
	return func(s *model.Snapshot) State { return clock(s.Settings.Timers[i].End) }
}

// table is SPEC §9.6, in that order. Adding an entity takes one row plus a Snapshot field.
var table = []Entity{
	{Key: KeyChargeMode, Platform: Select, Name: "Charge Mode", ObjectID: "charge_mode", Icon: "mdi:ev-station",
		Options: []string{"Off", "On", "Timer", "Smart"},
		get:     func(s *model.Snapshot) State { return text(s.Settings.Mode.String()) }},
	{Key: KeyTimer1Enabled, Platform: Switch, Name: "Timer 1 Enabled", ObjectID: "timer_1_enabled", Icon: "mdi:clock-outline",
		Category: CatConfig, get: timerEnabled(0)},
	{Key: KeyTimer1Start, Platform: Time, Name: "Timer 1 Start", ObjectID: "timer_1_start", Icon: "mdi:clock-start",
		Category: CatConfig, get: timerStart(0)},
	{Key: KeyTimer1End, Platform: Time, Name: "Timer 1 End", ObjectID: "timer_1_end", Icon: "mdi:clock-end",
		Category: CatConfig, get: timerEnd(0)},
	{Key: KeyTimer2Enabled, Platform: Switch, Name: "Timer 2 Enabled", ObjectID: "timer_2_enabled", Icon: "mdi:clock-outline",
		Category: CatConfig, get: timerEnabled(1)},
	{Key: KeyTimer2Start, Platform: Time, Name: "Timer 2 Start", ObjectID: "timer_2_start", Icon: "mdi:clock-start",
		Category: CatConfig, get: timerStart(1)},
	{Key: KeyTimer2End, Platform: Time, Name: "Timer 2 End", ObjectID: "timer_2_end", Icon: "mdi:clock-end",
		Category: CatConfig, get: timerEnd(1)},
	{Key: KeyVoltageCorrection, Platform: Number, Name: "Mains Voltage Correction", ObjectID: "mains_voltage_correction",
		Icon: "mdi:sine-wave", Unit: "%", Category: CatConfig,
		Min: config.VoltageCorrMin, Max: config.VoltageCorrMax, Step: 0.1, Mode: apipb.NumberMode_NUMBER_MODE_BOX,
		get: func(s *model.Snapshot) State { return num(s.Settings.VoltageCorrection) }},
	{Key: KeyResetBridge, Platform: Button, Name: "Reset RS485 Bridge", ObjectID: "reset_rs485_bridge", Icon: "mdi:restart",
		DeviceClass: "restart", Category: CatDiag},
	{Key: KeyChargerState, Platform: TextSensor, Name: "Charger State", ObjectID: "charger_state", Icon: "mdi:ev-plug-type2",
		get: board(func(s *model.Snapshot) State { return text(eoproto.StateName(s.ChargerState)) })},
	{Key: KeyChargingCurrent, Platform: Sensor, Name: "Charging Current", ObjectID: "charging_current",
		Unit: "A", DeviceClass: "current", StateClass: SCMeasurement, Decimals: 1,
		get: phases(func(s *model.Snapshot) float64 { return s.CurrentA })},
	{Key: KeyMainsVoltage, Platform: Sensor, Name: "Mains Voltage", ObjectID: "mains_voltage",
		Unit: "V", DeviceClass: "voltage", StateClass: SCMeasurement, Decimals: 1,
		get: boardNum(func(s *model.Snapshot) float64 { return s.VoltageV })},
	{Key: KeyChargingPower, Platform: Sensor, Name: "Charging Power", ObjectID: "charging_power",
		Unit: "kW", DeviceClass: "power", StateClass: SCMeasurement, Decimals: 2,
		get: phases(func(s *model.Snapshot) float64 { return s.PowerW / 1000 })},
	{Key: KeyMainsFrequency, Platform: Sensor, Name: "Mains Frequency", ObjectID: "mains_frequency",
		Unit: "Hz", DeviceClass: "frequency", StateClass: SCMeasurement, Decimals: 0,
		get: boardNum(func(s *model.Snapshot) float64 { return float64(s.FrequencyHz) })},
	{Key: KeySessionEnergy, Platform: Sensor, Name: "Session Energy", ObjectID: "session_energy",
		Unit: "kWh", DeviceClass: "energy", StateClass: SCTotal, Decimals: 3,
		get: func(s *model.Snapshot) State { return num(s.SessionKWh) }},
	{Key: KeyTotalEnergy, Platform: Sensor, Name: "Total Energy", ObjectID: "total_energy",
		Unit: "kWh", DeviceClass: "energy", StateClass: SCTotalIncreasing, Decimals: 3,
		get: func(s *model.Snapshot) State { return num(s.TotalKWh) }},
	{Key: KeyCableConnected, Platform: BinarySensor, Name: "Cable Connected", ObjectID: "cable_connected",
		DeviceClass: "plug", get: boardFlag(eoproto.CableConnected)},
	{Key: KeyVehicleConnected, Platform: BinarySensor, Name: "Vehicle Connected", ObjectID: "vehicle_connected",
		Icon: "mdi:car-electric", DeviceClass: "connectivity", get: boardFlag(eoproto.VehicleConnected)},
	{Key: KeyChargingActive, Platform: BinarySensor, Name: "Charging Active", ObjectID: "charging_active",
		DeviceClass: "battery_charging", get: boardFlag(eoproto.Charging)},
	{Key: KeyMainsFault, Platform: BinarySensor, Name: "Mains Fault", ObjectID: "mains_fault",
		DeviceClass: "problem", get: boardFlag(eoproto.MainsFault)},
	{Key: KeyControllerConnected, Platform: BinarySensor, Name: "Controller Connected", ObjectID: "controller_connected",
		DeviceClass: "connectivity", Category: CatDiag,
		get: func(s *model.Snapshot) State { return flag(s.ControllerConnected) }},
	{Key: KeyClockSynced, Platform: BinarySensor, Name: "Clock Synced", ObjectID: "clock_synced", Icon: "mdi:clock-check",
		DeviceClass: "connectivity", Category: CatDiag,
		get: func(s *model.Snapshot) State { return flag(s.ClockTrusted) }}, // clock trust (SPEC §8.1.1)
	{Key: KeyCPUTemperature, Platform: Sensor, Name: "CPU Temperature", ObjectID: "cpu_temperature",
		Unit: "°C", DeviceClass: "temperature", StateClass: SCMeasurement, Decimals: 1, Category: CatDiag, Slow: true,
		get: func(s *model.Snapshot) State {
			if !s.CPUTempOK {
				return missing
			}
			return num(s.CPUTempC)
		}},
	{Key: KeyWiFiSignal, Platform: Sensor, Name: "WiFi Signal", ObjectID: "wifi_signal",
		Unit: "dBm", DeviceClass: "signal_strength", StateClass: SCMeasurement, Decimals: 0, Category: CatDiag, Slow: true,
		get: func(s *model.Snapshot) State {
			if !s.RSSIOK {
				return missing
			}
			return num(s.RSSIdBm)
		}},
	{Key: KeyRS485Errors, Platform: Sensor, Name: "RS485 Errors", ObjectID: "rs485_errors", Icon: "mdi:alert-circle-outline",
		StateClass: SCTotalIncreasing, Decimals: 0, Category: CatDiag,
		get: func(s *model.Snapshot) State { return num(float64(s.RS485Errors)) }},
	{Key: KeyFirmwareVersion, Platform: TextSensor, Name: "EO Firmware Version", ObjectID: "eo_firmware_version", Icon: "mdi:chip",
		Category: CatDiag,
		get:      board(func(s *model.Snapshot) State { return text(fmt.Sprintf("0x%02X", s.FirmwareVersion)) })},
	{Key: KeyPilotCurrentLimit, Platform: Sensor, Name: "Pilot Current Limit", ObjectID: "pilot_current_limit",
		Icon: "mdi:current-ac", Unit: "A", DeviceClass: "current", StateClass: SCMeasurement, Decimals: 1, Category: CatDiag,
		get: boardNum(func(s *model.Snapshot) float64 { return float64(s.HubDutyLimit) * config.AmpsPerDutyStep })},
	{Key: KeyWatchdogTimeout, Platform: Sensor, Name: "Watchdog Timeout", ObjectID: "watchdog_timeout", Icon: "mdi:timer-sand",
		Decimals: 0, Category: CatDiag,
		get: extended(func(s *model.Snapshot) float64 { return float64(s.WatchdogTime) })},
	{Key: KeyWatchdogCurrent, Platform: Sensor, Name: "Watchdog Current", ObjectID: "watchdog_current", Icon: "mdi:shield-alert",
		Decimals: 0, Category: CatDiag,
		get: extended(func(s *model.Snapshot) float64 { return float64(s.WatchdogCurrent) })},
	{Key: KeyHardwareMaxCurrent, Platform: Sensor, Name: "Hardware Max Current", ObjectID: "hardware_max_current",
		Icon: "mdi:current-ac", Unit: "A", DeviceClass: "current", Decimals: 1, Category: CatDiag,
		get: extended(func(s *model.Snapshot) float64 { return float64(s.MaxCurrentRaw) * config.AmpsPerDutyStep })},
	{Key: KeyRandomStartDelay, Platform: Switch, Name: "Randomised Start Delay", ObjectID: "randomised_start_delay",
		Icon: "mdi:shuffle-variant", Category: CatConfig,
		get: func(s *model.Snapshot) State { return flag(s.Settings.RandomStartDelay) }},
	{Key: KeyStartDelayRemaining, Platform: Sensor, Name: "Start Delay Remaining", ObjectID: "start_delay_remaining",
		Icon: "mdi:timer-outline", Unit: "s", DeviceClass: "duration", StateClass: SCMeasurement, Decimals: 0, Category: CatDiag,
		get: func(s *model.Snapshot) State {
			if !s.StartDelayPending {
				return num(0)
			}
			return num(math.Ceil(s.StartDelayRemaining.Seconds())) // never shows 0 while pending
		}},
	// Reboots the Pi, as ESPHome's restart button does (SPEC §8.8).
	{Key: KeyRestart, Platform: Button, Name: "Restart", ObjectID: "restart", Icon: "mdi:restart",
		DeviceClass: "restart", Category: CatConfig},
	// What the charger is doing, in words (SPEC §9.6.1). Never missing: it says when the board is lost.
	{Key: KeyStatus, Platform: TextSensor, Name: "Status", ObjectID: "status", Icon: "mdi:ev-station",
		get: func(s *model.Snapshot) State { return text(Status(s)) }},
	{Key: KeyBoost, Platform: Switch, Name: "Boost", ObjectID: "boost", Icon: "mdi:rocket-launch",
		get: func(s *model.Snapshot) State { return flag(s.Boost) }},
	{Key: KeyNextDispatchStart, Platform: TextSensor, Name: "Next Dispatch Start", ObjectID: "next_dispatch_start",
		DeviceClass: "timestamp", DisabledByDefault: true,
		get: func(s *model.Snapshot) State {
			if s.Settings.Dispatches.N == 0 {
				return missing
			}
			return stamp(s.Settings.Dispatches.W[0].Start)
		}},
	{Key: KeyNextDispatchEnd, Platform: TextSensor, Name: "Next Dispatch End", ObjectID: "next_dispatch_end",
		DeviceClass: "timestamp", DisabledByDefault: true,
		get: func(s *model.Snapshot) State {
			if s.Settings.Dispatches.N == 0 {
				return missing
			}
			return stamp(s.Settings.Dispatches.W[0].End)
		}},
	{Key: KeyDispatchWindows, Platform: Sensor, Name: "Dispatch Windows", ObjectID: "dispatch_windows",
		Icon: "mdi:calendar-clock", StateClass: SCMeasurement, Decimals: 0, DisabledByDefault: true,
		get: func(s *model.Snapshot) State { return num(float64(s.Settings.Dispatches.N)) }},
	{Key: KeyDispatchesLastReceived, Platform: TextSensor, Name: "Dispatches Last Received",
		ObjectID: "dispatches_last_received", DeviceClass: "timestamp", Category: CatDiag, DisabledByDefault: true,
		get: func(s *model.Snapshot) State { return stamp(s.DispatchesReceived) }},
	// The cost settings (SPEC §8.10.1). {cur} in a unit is the currency held, filled in when listed.
	{Key: KeyPeakRate, Platform: Number, Name: "Peak Rate", ObjectID: "peak_rate", Icon: "mdi:cash", Unit: "{cur}/kWh",
		Category: CatConfig, DisabledByDefault: true,
		Min: 0, Max: config.RateMax, Step: config.RateStep, Mode: apipb.NumberMode_NUMBER_MODE_BOX, get: rate(true)},
	{Key: KeyOffPeakRate, Platform: Number, Name: "Off-Peak Rate", ObjectID: "off-peak_rate", Icon: "mdi:cash", Unit: "{cur}/kWh",
		Category: CatConfig, DisabledByDefault: true,
		Min: 0, Max: config.RateMax, Step: config.RateStep, Mode: apipb.NumberMode_NUMBER_MODE_BOX, get: rate(false)},
	{Key: KeyOffPeakStart, Platform: Time, Name: "Off-Peak Start", ObjectID: "off-peak_start", Icon: "mdi:clock-start",
		Category: CatConfig, DisabledByDefault: true,
		get: func(s *model.Snapshot) State { return clock(s.Settings.Tariff.OffPeakStart) }},
	{Key: KeyOffPeakEnd, Platform: Time, Name: "Off-Peak End", ObjectID: "off-peak_end", Icon: "mdi:clock-end",
		Category: CatConfig, DisabledByDefault: true,
		get: func(s *model.Snapshot) State { return clock(s.Settings.Tariff.OffPeakEnd) }},
	{Key: KeyCurrency, Platform: Select, Name: "Currency", ObjectID: "currency", Icon: "mdi:cash-multiple",
		Category: CatConfig, DisabledByDefault: true, Options: config.Currencies,
		get: func(s *model.Snapshot) State { return text(s.Settings.Tariff.Currency) }},
	{Key: KeySixHourRule, Platform: Switch, Name: "Six-Hour Rule", ObjectID: "six-hour_rule", Icon: "mdi:timer-sand",
		Category: CatConfig, DisabledByDefault: true,
		get: func(s *model.Snapshot) State { return flag(s.Settings.Tariff.SixHourRule) }},
	{Key: KeyRatesLastSet, Platform: TextSensor, Name: "Rates Last Set", ObjectID: "rates_last_set",
		DeviceClass: "timestamp", Category: CatDiag, DisabledByDefault: true,
		get: func(s *model.Snapshot) State { return stamp(s.Settings.Tariff.RatesSetAt) }},
	// The charging cost (SPEC §8.10.5).
	{Key: KeyOffPeakEnergy, Platform: Sensor, Name: "Off-Peak Energy", ObjectID: "off-peak_energy", Unit: "kWh",
		DeviceClass: "energy", StateClass: SCTotalIncreasing, Decimals: 3, DisabledByDefault: true,
		get: func(s *model.Snapshot) State { return num(s.Cost.OffPeakKWh) }},
	{Key: KeyPeakEnergy, Platform: Sensor, Name: "Peak Energy", ObjectID: "peak_energy", Unit: "kWh",
		DeviceClass: "energy", StateClass: SCTotalIncreasing, Decimals: 3, DisabledByDefault: true,
		get: func(s *model.Snapshot) State { return num(s.Cost.PeakKWh) }},
	{Key: KeyOffPeakCost, Platform: Sensor, Name: "Off-Peak Cost", ObjectID: "off-peak_cost", Unit: "{cur}",
		DeviceClass: "monetary", StateClass: SCTotal, Decimals: 2, DisabledByDefault: true,
		get: func(s *model.Snapshot) State {
			if !s.Settings.Tariff.Priced() {
				return missing
			}
			return num(s.Cost.OffPeakCost)
		}},
	{Key: KeyPeakCost, Platform: Sensor, Name: "Peak Cost", ObjectID: "peak_cost", Unit: "{cur}",
		DeviceClass: "monetary", StateClass: SCTotal, Decimals: 2, DisabledByDefault: true,
		get: func(s *model.Snapshot) State {
			if !s.Settings.Tariff.Priced() {
				return missing
			}
			return num(s.Cost.PeakCost)
		}},
	{Key: KeySessionCost, Platform: Sensor, Name: "Session Cost", ObjectID: "session_cost", Unit: "{cur}",
		DeviceClass: "monetary", Decimals: 2, DisabledByDefault: true,
		get: func(s *model.Snapshot) State {
			if !s.SessionCostKnown {
				return missing
			}
			return num(s.SessionCost)
		}},
	{Key: KeyPriceBand, Platform: TextSensor, Name: "Price Band", ObjectID: "price_band", Icon: "mdi:tag-outline",
		DisabledByDefault: true,
		get: func(s *model.Snapshot) State {
			if s.PriceBand == model.BandUnknown {
				return missing
			}
			return text(s.PriceBand.String())
		}},
	// History backfill (SPEC §8.10.6).
	{Key: KeyUnconfirmedBlocks, Platform: Sensor, Name: "Unconfirmed Blocks", ObjectID: "unconfirmed_blocks",
		Icon: "mdi:database-clock-outline", StateClass: SCMeasurement, Decimals: 0, Category: CatDiag, DisabledByDefault: true,
		get: func(s *model.Snapshot) State { return num(float64(s.UnconfirmedBlocks)) }},
	{Key: KeyNextBackfillBlock, Platform: TextSensor, Name: "Next Backfill Block", ObjectID: "next_backfill_block",
		Icon: "mdi:database-export-outline", Category: CatDiag, DisabledByDefault: true,
		get: func(s *model.Snapshot) State {
			if !s.ClockTrusted || !s.HasNextBackfill {
				return missing
			}
			return text(FormatBackfillPayload(s.NextBackfill, s.Settings.Tariff.Currency))
		}},
}

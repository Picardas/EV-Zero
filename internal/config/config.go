// SPDX-License-Identifier: MIT

// Package config collects every constant and default from the specification in one place.
package config

import "time"

// Identity (SPEC §9.7).
const (
	NodeName     = "ev-zero"
	FriendlyName = "EO Mini Pro 2"
	Manufacturer = "EV-Zero"
	Model        = "EO Mini Pro 2"
	MockMAC      = "02:00:00:00:00:01"
	// IdentityFileName is the identity file, kept next to the state file. It holds wlan0's
	// permanent MAC, so the device keeps its Home Assistant identity when wlan0 is late or
	// randomised.
	IdentityFileName = "identity"
)

// MAC address resolution (SPEC §9.7).
const (
	// MACRetry: with no MAC at startup, try again this often. Charge control runs meanwhile.
	MACRetry = 2 * time.Second
	// MACWatch: while the MAC in use is a fallback, look this often for wlan0's permanent MAC.
	MACWatch = 10 * time.Second
)

// Default paths and devices (SPEC §4, §5).
const (
	DefaultKeyPath    = "/etc/ev-zero/noise.key"
	CredentialKeyName = "noise_key"
	DefaultStatePath  = "/var/lib/ev-zero/state"
	DefaultSockPath   = "/run/ev-zero/ctrl.sock"
	// RebootRequestFile is watched by ev-zero-reboot.path (SPEC §8.8).
	RebootRequestFile = "/run/ev-zero/reboot-request"
	DefaultSPIDev     = "/dev/spidev0.0"
	DefaultGPIOChip   = "/dev/gpiochip0"
	DefaultResetPin   = 16
	DefaultPort       = 6053
	MaxKeyFileBytes   = 127
)

// SPI and SC16IS7xx bridge (SPEC §6).
const (
	SPISpeedHz  = 1_000_000
	FlockRetry  = 25 * time.Millisecond
	FlockWait   = 2 * time.Second
	ResetLow    = 1 * time.Millisecond
	ResetSettle = 5 * time.Millisecond
	// ReplyTimeout is per attempt. The board's reply latency is well above the ~7 ms the reply
	// takes to transmit; 250 ms timed out every discover on real hardware, 1000 ms does not.
	ReplyTimeout = 1000 * time.Millisecond
	// DiscoverSlowWarn: a discover reply slower than this is logged as a warning, since it is
	// close to ReplyTimeout (the original EO software allowed up to 3.6 s; SPEC §6.3).
	DiscoverSlowWarn = 750 * time.Millisecond
	// RXBusyWindow: once reply bytes are arriving, poll RXLVL without sleeping until this long
	// after the last byte, so a late Sleep can't overrun the 64-byte FIFO (an 80-byte reply
	// takes ~7 ms at 115200 baud). RXBusySpins bounds the busy phase independently of the clock.
	RXBusyWindow     = 15 * time.Millisecond
	RXBusySpins      = 20000
	Attempts         = 3
	AttemptGap       = 50 * time.Millisecond
	RXPoll           = 1 * time.Millisecond
	FIFOSize         = 64
	MaxReplyChars    = 127
	DutyConfirmRetry = 50 * time.Millisecond
)

// Controller timing and limits (SPEC §8).
const (
	Tick                 = 2 * time.Second
	SysInfoRefresh       = 10 * time.Second
	TimerHoldOff         = 15 * time.Second
	StartupHoldOff       = 15 * time.Second
	MaxStartDelay        = 600 * time.Second
	LostAfterFailedTicks = 2
	ResetEveryFailures   = 5
	ResetDebounce        = 5 * time.Second
	EnergyMaxDt          = 30 * time.Second
	EnergySaveInterval   = 15 * time.Minute
	MinutesPerDay        = 1440
	VoltageCorrMin       = 50.0
	VoltageCorrMax       = 150.0
	VoltageCorrDefault   = 77.8
	MaxDuty              = 0x215 // 32 A
	MinChargeDuty        = 0x064 // 6 A
	AmpsPerDutyStep      = 0.06
)

// Smart mode and Boost (SPEC §8.9).
const (
	MaxDispatchWindows = 16
	MaxDispatchLength  = 24 * time.Hour
	// TimestampMaxLen bounds one RFC 3339 timestamp in a dispatch list, in bytes.
	TimestampMaxLen = 40
	BoostMax        = 12 * time.Hour
	// BoostIdleEnd: Boost ends after the car has taken no power for this long (SPEC §8.9.3).
	BoostIdleEnd = 5 * time.Minute
	// BoostMinCurrentA: at or above this current the car is taking power.
	BoostMinCurrentA = 1.0
)

// Charging cost (SPEC §8.10).
const (
	BlockLength = 30 * time.Minute
	SixHourCap  = 6 * time.Hour
	// SixHourMargin: a counter within this of SixHourCap counts as six hours, so that twelve fully
	// charged half-hours reach the cap whatever the tick timing (SPEC §8.10.3).
	SixHourMargin = time.Minute
	// BlockFutureSlack: a block start further than this ahead of a trusted clock was recorded with a
	// wrong clock (SPEC §8.10.2).
	BlockFutureSlack    = 24 * time.Hour
	RateMax             = 10.0
	RateStep            = 0.0001
	OffPeakStartDefault = 23*60 + 30
	OffPeakEndDefault   = 5*60 + 30
	CurrencyDefault     = "GBP"
	// CostUnloggedMax bounds the closed blocks waiting to be written to the half-hour log.
	CostUnloggedMax = 8
)

// Currencies are the ISO 4217 codes the Currency select offers, default first (SPEC §8.10.1).
var Currencies = []string{"GBP", "EUR", "USD", "AUD", "CAD", "CHF", "DKK", "NOK", "NZD", "PLN", "SEK"}

// Half-hour log and history backfill (SPEC §8.10.4, §8.10.6, §9.6.2).
// Retention is counted in calendar months: the cut-off is AddDate(0, -months, 0) of the wall
// clock, the same date and time N months back.
const (
	BlockLogFileName                 = "halfhour.log"
	BlockLogMaxBytes                 = 4 << 20
	BlockLogMaxLine                  = 128
	BlockLogRetentionMonths          = 6
	BlockLogConfirmedRetentionMonths = 3
	BlockLogSweepEvery               = 24 * time.Hour

	MaxConfirmBlocks    = 64
	ConfirmFlushDelay   = 5 * time.Second
	ConfirmFlushMaxWait = 30 * time.Second
	ConfirmFlushBatch   = 16
)

// Reboot from Home Assistant (SPEC §8.8).
const (
	// RebootTimeout: a request still running after this long has failed; it is withdrawn.
	RebootTimeout = 60 * time.Second
	// RebootMinUptime: a request is refused until the system has been up this long, so an
	// automation cannot cause a reboot loop.
	RebootMinUptime = 5 * time.Minute
)

// Clock trust (SPEC §8.1.1).
const (
	// ClockTrustWindow: the clock is trusted for this long, by CLOCK_BOOTTIME, after the last
	// adjtimex sync observed on the current boot.
	ClockTrustWindow = 7 * 24 * time.Hour
	// ClockUntrustedGrace: Timer mode fails open only once the system has been up this long, so
	// NTP can arrive first after a power cut (the router reboots too).
	ClockUntrustedGrace = 5 * time.Minute
	// ClockPersistEvery: while synced, the clock record is written at most this often.
	ClockPersistEvery = 1 * time.Hour
)

// ESPHome API (SPEC §9).
const (
	APIVersionMajor     = 1
	APIVersionMinor     = 10
	MaxFramePayload     = 2048
	MaxSessions         = 3
	MaxHandshakes       = 2
	HandshakeTimeout    = 10 * time.Second
	PingAfter           = 60 * time.Second
	IdleClose           = 150 * time.Second
	BackoffFailures     = 3
	BackoffWindow       = 60 * time.Second
	BackoffDuration     = 60 * time.Second
	BackoffTableSize    = 8
	SendQueueFrames     = 128
	SensorMinInterval   = 1 * time.Second
	SlowSensorInterval  = 30 * time.Second
	LogReplayLines      = 256
	LogReplayBytes      = 64 << 10
	NoisePrologue       = "NoiseAPIInit\x00\x00"
	ErrHandshakeMAC     = "Handshake MAC failure"
	ErrInvalidHandshake = "Invalid handshake frame"
	ErrEncryptionReq    = "Encryption required"
	// APIWriteTimeout bounds one socket write; a client that stops reading is closed.
	APIWriteTimeout = 10 * time.Second
	// APICommandWait bounds how long an entity command waits for the Runner (as CtrlCommandWait).
	APICommandWait = 10 * time.Second
	// APIShutdownGrace is how long sessions get to receive DisconnectRequest on shutdown.
	APIShutdownGrace = 1 * time.Second
	// APILingerClose bounds the drain after a final pre-handshake reply (probe or reject).
	APILingerClose = 500 * time.Millisecond
	// LogLineMax caps a forwarded log line, in bytes.
	LogLineMax = 1024
)

// Control socket (SPEC §10).
const (
	CtrlMaxRequest = 255
	CtrlTimeout    = 1 * time.Second
	// CtrlCommandWait bounds how long a request waits for the Runner to apply a command. A tick
	// can block on RS-485 for a few seconds (discover, poll, duty re-poll; SPEC §6.3, §8.3).
	CtrlCommandWait = 10 * time.Second
	CtrlSocketMode  = 0o660
)

// CLI hardware commands and shutdown (SPEC §4, §8.7).
const (
	// StopChargeTimeout bounds stop-charge and the panic-path duty 0: discover plus a confirmed
	// duty-0 poll take at most about 3 s (SPEC §6.3, §8.3).
	StopChargeTimeout = 10 * time.Second
)

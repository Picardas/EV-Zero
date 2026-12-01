// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/Picardas/ev-zero/internal/backend"
	"github.com/Picardas/ev-zero/internal/backend/hw"
	"github.com/Picardas/ev-zero/internal/backend/mock"
	"github.com/Picardas/ev-zero/internal/config"
	"github.com/Picardas/ev-zero/internal/controller"
	"github.com/Picardas/ev-zero/internal/ctrl"
	"github.com/Picardas/ev-zero/internal/eoproto"
	"github.com/Picardas/ev-zero/internal/logx"
)

// runClient sends one request line to the daemon. An ERR reply exits 1, so scripts can rely on
// the exit code (SPEC §4).
func runClient(sock, line string, stdout, stderr io.Writer) int {
	reply, isErr, err := ctrl.Request(sock, line)
	if err != nil {
		fmt.Fprintf(stderr, "ev-zero: connect %s: %v (is ev-zero daemon running?)\n", sock, err)
		return exitFailure
	}
	fmt.Fprint(stdout, reply)
	if isErr {
		return exitFailure
	}
	return exitOK
}

// runKeygen prints a new 32-byte Base64 PSK.
func runKeygen(stdout, stderr io.Writer) int {
	var k [32]byte
	defer clear(k[:])
	for {
		if _, err := rand.Read(k[:]); err != nil {
			fmt.Fprintf(stderr, "ev-zero: failed to generate random key: %v\n", err)
			return exitFailure
		}
		if !allZero(k[:]) {
			break
		}
	}
	fmt.Fprintln(stdout, base64.StdEncoding.EncodeToString(k[:]))
	return exitOK
}

func allZero(b []byte) bool {
	var acc byte
	for _, c := range b {
		acc |= c
	}
	return acc == 0
}

// errInvalidKey is the §5 rejection; the message names the file but never its content.
func errInvalidKey(path string) error {
	return fmt.Errorf("invalid Noise PSK in %s (expected 32-byte Base64 key)", path)
}

// loadKey reads the PSK (SPEC §5): $CREDENTIALS_DIRECTORY/noise_key if present, else path. It
// reads at most 127 bytes, trims whitespace and requires Base64 of exactly 32 non-zero bytes.
// Intermediate copies are overwritten; the caller wipes the returned array when done.
func loadKey(path string) (psk [32]byte, used string, err error) {
	used = path
	if dir := os.Getenv("CREDENTIALS_DIRECTORY"); dir != "" {
		if p := filepath.Join(dir, config.CredentialKeyName); fileExists(p) {
			used = p
		}
	}
	f, err := os.Open(used)
	if err != nil {
		return psk, used, fmt.Errorf("cannot read Noise key: %w", err)
	}
	defer f.Close()
	if fi, err := f.Stat(); err == nil && fi.Mode().Perm()&0o027 != 0 {
		logx.Warnf("Noise key file %s has overly permissive mode %04o; recommend 0600 or 0440", used, fi.Mode().Perm())
	}
	buf := make([]byte, config.MaxKeyFileBytes+1)
	defer clear(buf)
	n, err := io.ReadFull(f, buf)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return psk, used, fmt.Errorf("cannot read Noise key %s: %w", used, err)
	}
	if n > config.MaxKeyFileBytes {
		return psk, used, errInvalidKey(used)
	}
	text := bytes.TrimSpace(buf[:n])
	dec := make([]byte, base64.StdEncoding.DecodedLen(len(text)))
	defer clear(dec)
	m, err := base64.StdEncoding.Decode(dec, text)
	if err != nil || m != len(psk) || allZero(dec[:m]) {
		return psk, used, errInvalidKey(used)
	}
	copy(psk[:], dec[:m])
	return psk, used, nil
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// openBackend opens the hardware, or the simulated board with --mock.
func openBackend(o hwOptions) (backend.Transport, *mock.Board, error) {
	if o.mock {
		b := mock.New()
		return b, b, nil
	}
	t, err := hw.Open(o.hw)
	if err != nil {
		return nil, nil, err
	}
	return t, nil, nil
}

// runProbe discovers the board, sends one duty-0 poll and prints the decoded record.
func runProbe(ctx context.Context, o hwOptions, stdout, stderr io.Writer) int {
	if o.verbose {
		logx.SetLevel(logx.Debug)
	}
	tr, _, err := openBackend(o)
	if err != nil {
		fmt.Fprintf(stderr, "ev-zero: %v\n", err)
		return exitFailure
	}
	defer tr.Close()
	addr, rec, err := controller.Probe(ctx, tr)
	if err != nil {
		fmt.Fprintf(stderr, "ev-zero: probe failed: %v\n", err)
		return exitFailure
	}
	fmt.Fprint(stdout, formatProbe(addr, rec))
	if o.count > 1 {
		return runLinkTest(ctx, tr, addr, o.count-1, stdout)
	}
	return exitOK
}

// runLinkTest sends n more duty-0 polls at the daemon's tick rate and reports the RS-485 link
// quality: transactions that failed outright, failed attempts that a retry recovered, and
// transaction times. It is a commissioning diagnostic (SPEC §13.5).
func runLinkTest(ctx context.Context, tr backend.Transport, addr string, n int, stdout io.Writer) int {
	req, err := eoproto.Poll(addr, 0)
	if err != nil {
		fmt.Fprintf(stdout, "link test: %v\n", err)
		return exitFailure
	}
	accept := func(line []byte) error { _, err := eoproto.ParsePoll(line); return err }
	startErrs := tr.ErrorCount()
	var failed int
	var total, worst time.Duration
	fmt.Fprintf(stdout, "\nlink test: %d polls, one every %v\n", n, config.Tick)
	for i := 0; i < n && ctx.Err() == nil; i++ {
		t0 := time.Now()
		_, err := tr.Exchange(ctx, "poll", req, accept)
		d := time.Since(t0)
		total += d
		worst = max(worst, d)
		if err != nil {
			failed++
		}
		select {
		case <-ctx.Done():
		case <-time.After(config.Tick):
		}
	}
	fmt.Fprintf(stdout, "transactions failed:    %d of %d\n", failed, n)
	fmt.Fprintf(stdout, "failed attempts total:  %d (recovered by retry: %d)\n",
		tr.ErrorCount()-startErrs, int(tr.ErrorCount()-startErrs)-failed*config.Attempts)
	if n > 0 {
		fmt.Fprintf(stdout, "transaction time:       avg %v, max %v\n",
			(total / time.Duration(n)).Round(time.Millisecond), worst.Round(time.Millisecond))
	}
	if failed > 0 {
		return exitFailure
	}
	return exitOK
}

// formatProbe renders a decoded record for the probe command, with the pilot duty as PWM %.
// Probe runs without the daemon's state, so it converts the voltage at the default correction.
func formatProbe(addr string, r eoproto.Record) string {
	var b bytes.Buffer
	line := func(label, format string, a ...any) {
		fmt.Fprintf(&b, "%-24s%s\n", label+":", fmt.Sprintf(format, a...))
	}
	line("board_addr", "%s", addr)
	line("record_len", "%d", r.Len)
	line("firmware_version", "0x%02X (%d)", r.FirmwareVersion, r.FirmwareVersion)
	line("current_switch_setting", "0x%X (%d)", r.SwitchSetting, r.SwitchSetting)
	line("charger_state", "0x%02X (%d: %s)", r.ChargerState, r.ChargerState, eoproto.StateName(r.ChargerState))
	line("relay_state", "%d", r.RelayState)
	line("plug_state", "%d", r.PlugState)
	line("charge_duty", "0x%03X (%.1f %% pilot PWM)", r.ChargeDuty, float64(r.ChargeDuty)/10)
	line("hub_duty_limit", "0x%03X (~%.1f A)", r.HubDutyLimit, eoproto.DutyToAmps(r.HubDutyLimit))
	line("live_voltage_raw", "0x%03X (~%.1f V @ %.1f%%)", r.LiveVoltageRaw,
		eoproto.Voltage(r.LiveVoltageRaw, config.VoltageCorrDefault), config.VoltageCorrDefault)
	line("mains_frequency", "%d Hz", r.FrequencyHz)
	if r.Extended() {
		line("max_current_raw", "0x%03X (%d, ~%.1f A)", r.MaxCurrentRaw, r.MaxCurrentRaw, eoproto.DutyToAmps(r.MaxCurrentRaw))
		line("watchdog_current_raw", "0x%03X (%d)", r.WatchdogCurrent, r.WatchdogCurrent)
		line("watchdog_time_raw", "0x%03X (%d)", r.WatchdogTime, r.WatchdogTime)
		line("persistent_id", "0x%08X", r.PersistentID)
	} else {
		line("extended_fields", "missing (record shorter than %d)", eoproto.ExtendedLen)
	}
	if r.Phases() {
		line("phase_currents", "p1=%.1f A  p2=%.1f A  p3=%.1f A",
			float64(r.P1x10)/10, float64(r.P2x10)/10, float64(r.P3x10)/10)
		line("eco_7_switch", "%d", r.Eco7Switch)
	} else {
		line("phase_currents", "missing (record shorter than %d)", eoproto.PhasesLen)
	}
	return b.String()
}

// runStopCharge commands duty 0 from a fresh process (ExecStopPost, SPEC §8.7). It exits 0
// only once the board confirms duty 0.
func runStopCharge(o hwOptions, stderr io.Writer) int {
	tr, _, err := openBackend(o)
	if err != nil {
		fmt.Fprintf(stderr, "ev-zero: %v\n", err)
		return exitFailure
	}
	defer tr.Close()
	// Not tied to the signal context: a stop request must not be cut short by a second SIGTERM.
	ctx, cancel := context.WithTimeout(context.Background(), config.StopChargeTimeout)
	defer cancel()
	if err := controller.StopCharge(ctx, tr); err != nil {
		logx.Errorf("WARNING: could not confirm duty 0: %v", err)
		return exitFailure
	}
	logx.Infof("charge stopped (board confirmed duty 0)")
	return exitOK
}

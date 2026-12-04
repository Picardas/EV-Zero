// SPDX-License-Identifier: MIT

package entities

import (
	"errors"
	"fmt"
	"math"
	"slices"

	"google.golang.org/protobuf/proto"

	"github.com/Picardas/ev-zero/internal/config"
	"github.com/Picardas/ev-zero/internal/esphome/apipb"
	"github.com/Picardas/ev-zero/internal/model"
)

// ErrUnknownEntity reports a command for a key that is not an entity of the command's platform.
var ErrUnknownEntity = errors.New("unknown entity key")

// ErrInvalidValue reports a command whose value fails the SPEC §9.4 validation.
var ErrInvalidValue = errors.New("invalid value")

// Decode maps an entity command request to a model.Command, validating it per SPEC §9.4.
// key is the affected entity whenever the request names an entity of the right platform, even if
// the value is rejected, so the caller can push that entity's state and HA's UI snaps back. key
// is 0 when there is no such entity.
func Decode(m proto.Message) (cmd model.Command, key uint32, err error) {
	switch r := m.(type) {
	case *apipb.SwitchCommandRequest:
		if e := lookup(r.Key, Switch); e == nil {
			return nil, 0, unknown(r.Key)
		}
		switch r.Key {
		case KeyTimer1Enabled:
			return model.SetTimerEnabled{Index: 0, Enabled: r.State}, r.Key, nil
		case KeyTimer2Enabled:
			return model.SetTimerEnabled{Index: 1, Enabled: r.State}, r.Key, nil
		case KeyRandomStartDelay:
			return model.SetRandomStartDelay{On: r.State}, r.Key, nil
		case KeyBoost:
			return model.SetBoost{On: r.State}, r.Key, nil
		case KeySixHourRule:
			return model.SetSixHourRule{On: r.State}, r.Key, nil
		}
	case *apipb.NumberCommandRequest:
		if e := lookup(r.Key, Number); e == nil {
			return nil, 0, unknown(r.Key)
		}
		v := float64(r.State)
		switch r.Key {
		case KeyPeakRate, KeyOffPeakRate:
			if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > config.RateMax {
				return nil, r.Key, fmt.Errorf("%w: rate %v", ErrInvalidValue, r.State)
			}
			// The wire value is a float32; RoundRate gives exactly 0.3 and 0.07 (SPEC §8.10.1).
			return model.SetRate{Peak: r.Key == KeyPeakRate, Value: model.RoundRate(v)}, r.Key, nil
		}
		if math.IsNaN(v) || math.IsInf(v, 0) || v < config.VoltageCorrMin || v > config.VoltageCorrMax {
			return nil, r.Key, fmt.Errorf("%w: voltage correction %v", ErrInvalidValue, r.State)
		}
		// The wire value is a float32; round to the 0.1 step so 77.8 is not stored as 77.80000305.
		return model.SetVoltageCorrection{Percent: math.Round(v*100) / 100}, r.Key, nil
	case *apipb.SelectCommandRequest:
		if e := lookup(r.Key, Select); e == nil {
			return nil, 0, unknown(r.Key)
		}
		if r.Key == KeyCurrency {
			if !slices.Contains(config.Currencies, r.State) {
				return nil, r.Key, fmt.Errorf("%w: currency %q", ErrInvalidValue, r.State)
			}
			return model.SetCurrency{Code: r.State}, r.Key, nil
		}
		mode, err := model.ParseMode(r.State, false)
		if err != nil {
			return nil, r.Key, fmt.Errorf("%w: %v", ErrInvalidValue, err)
		}
		return model.SetMode{Mode: mode}, r.Key, nil
	case *apipb.ButtonCommandRequest:
		if e := lookup(r.Key, Button); e == nil {
			return nil, 0, unknown(r.Key)
		}
		switch r.Key {
		case KeyResetBridge:
			// The controller debounces resets to once per config.ResetDebounce (SPEC §8.4), for
			// the button and the ctrl socket alike.
			return model.ResetBridge{}, r.Key, nil
		case KeyRestart:
			// The server fills in From; the controller latches repeats (SPEC §8.8).
			return model.Reboot{}, r.Key, nil
		}
	case *apipb.TimeCommandRequest:
		if e := lookup(r.Key, Time); e == nil {
			return nil, 0, unknown(r.Key)
		}
		if r.Hour >= 24 || r.Minute >= 60 {
			return nil, r.Key, fmt.Errorf("%w: time %d:%d", ErrInvalidValue, r.Hour, r.Minute)
		}
		minute := uint16(r.Hour*60 + r.Minute) // seconds are stored as 0
		switch r.Key {
		case KeyTimer1Start:
			return model.SetTimerStart{Index: 0, Minute: minute}, r.Key, nil
		case KeyTimer1End:
			return model.SetTimerEnd{Index: 0, Minute: minute}, r.Key, nil
		case KeyTimer2Start:
			return model.SetTimerStart{Index: 1, Minute: minute}, r.Key, nil
		case KeyTimer2End:
			return model.SetTimerEnd{Index: 1, Minute: minute}, r.Key, nil
		case KeyOffPeakStart:
			return model.SetOffPeakStart{Minute: minute}, r.Key, nil
		case KeyOffPeakEnd:
			return model.SetOffPeakEnd{Minute: minute}, r.Key, nil
		}
	default:
		return nil, 0, errors.New("not an entity command")
	}
	// A table entity of the right platform without a command mapping is a programming error,
	// caught by the tests; treat it as unknown at run time.
	return nil, 0, ErrUnknownEntity
}

func lookup(key uint32, p Platform) *Entity {
	if e := ByKey(key); e != nil && e.Platform == p {
		return e
	}
	return nil
}

func unknown(key uint32) error { return fmt.Errorf("%w 0x%X", ErrUnknownEntity, key) }

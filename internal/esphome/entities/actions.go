// SPDX-License-Identifier: MIT

package entities

import (
	"errors"
	"fmt"
	"slices"

	"google.golang.org/protobuf/proto"

	"github.com/Picardas/ev-zero/internal/config"
	"github.com/Picardas/ev-zero/internal/esphome/apipb"
	"github.com/Picardas/ev-zero/internal/model"
)

// Action keys (SPEC §9.6.2). Actions use 0x5xxx.
const (
	KeySetDispatches = 0x5001
	KeyConfirmBlocks = 0x5002
)

// ErrUnknownAction reports an ExecuteServiceRequest for a key that is not an EV-Zero action.
var ErrUnknownAction = errors.New("unknown action key")

// Actions returns the ListEntitiesServicesResponse messages, sent after the entities (SPEC §9.6.2).
func Actions() []proto.Message {
	return []proto.Message{
		&apipb.ListEntitiesServicesResponse{
			Name: "set_dispatches",
			Key:  KeySetDispatches,
			Args: []*apipb.ListEntitiesServicesArgument{
				{Name: "starts", Type: apipb.ServiceArgType_SERVICE_ARG_TYPE_STRING_ARRAY},
				{Name: "ends", Type: apipb.ServiceArgType_SERVICE_ARG_TYPE_STRING_ARRAY},
			},
		},
		&apipb.ListEntitiesServicesResponse{
			Name: "confirm_blocks",
			Key:  KeyConfirmBlocks,
			Args: []*apipb.ListEntitiesServicesArgument{
				{Name: "starts", Type: apipb.ServiceArgType_SERVICE_ARG_TYPE_STRING_ARRAY},
			},
		},
	}
}

// otherType reports an argument that carries a value of a type other than STRING_ARRAY.
func otherType(a *apipb.ExecuteServiceArgument) bool {
	return a.GetBool_() || a.GetLegacyInt() != 0 || a.GetFloat_() != 0 || a.GetString_() != "" ||
		a.GetInt_() != 0 || len(a.GetBoolArray()) > 0 || len(a.GetIntArray()) > 0 || len(a.GetFloatArray()) > 0
}

// DecodeAction maps an action call to a model.Command, checking it per SPEC §9.6.2. It returns
// ErrUnknownAction for an unknown key; any other error's text is the reason to log.
func DecodeAction(r *apipb.ExecuteServiceRequest) (model.Command, error) {
	switch r.GetKey() {
	case KeySetDispatches:
		return decodeSetDispatches(r.Args)
	case KeyConfirmBlocks:
		return decodeConfirmBlocks(r.Args)
	default:
		return nil, ErrUnknownAction
	}
}

func decodeSetDispatches(args []*apipb.ExecuteServiceArgument) (model.Command, error) {
	if len(args) != 2 {
		return nil, fmt.Errorf("want 2 arguments, got %d", len(args))
	}
	for i, a := range args {
		if a == nil || otherType(a) {
			return nil, fmt.Errorf("argument %d is not a list of strings", i+1)
		}
	}
	starts, ends := args[0].GetStringArray(), args[1].GetStringArray()
	if len(starts) != len(ends) {
		return nil, fmt.Errorf("%d starts but %d ends", len(starts), len(ends))
	}
	if len(starts) > config.MaxDispatchWindows {
		return nil, fmt.Errorf("%d windows, at most %d", len(starts), config.MaxDispatchWindows)
	}
	ws := make([]model.Window, len(starts))
	for i := range starts {
		var err error
		if ws[i].Start, err = model.ParseTime(starts[i]); err != nil {
			return nil, fmt.Errorf("window %d: bad start time", i+1)
		}
		if ws[i].End, err = model.ParseTime(ends[i]); err != nil {
			return nil, fmt.Errorf("window %d: bad end time", i+1)
		}
	}
	l, err := model.NewDispatchList(ws)
	if err != nil {
		return nil, err
	}
	return model.SetDispatches{List: l}, nil
}

func decodeConfirmBlocks(args []*apipb.ExecuteServiceArgument) (model.Command, error) {
	if len(args) != 1 {
		return nil, fmt.Errorf("want 1 argument, got %d", len(args))
	}
	if args[0] == nil || otherType(args[0]) {
		return nil, errors.New("argument 1 is not a list of strings")
	}
	raw := args[0].GetStringArray()
	if len(raw) == 0 || len(raw) > config.MaxConfirmBlocks {
		return nil, fmt.Errorf("%d blocks, want 1..%d", len(raw), config.MaxConfirmBlocks)
	}
	starts := make([]int64, len(raw))
	for i, s := range raw {
		u, err := model.ParseHalfHour(s)
		if err != nil {
			return nil, fmt.Errorf("block %d: %w", i+1, err)
		}
		starts[i] = u
	}
	slices.Sort(starts)
	starts = slices.Compact(starts)
	return model.ConfirmBlocks{Starts: starts}, nil
}

// SPDX-License-Identifier: MIT

package entities

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/Picardas/ev-zero/internal/config"
	"github.com/Picardas/ev-zero/internal/esphome/apipb"
	"github.com/Picardas/ev-zero/internal/model"
)

func strArg(s ...string) *apipb.ExecuteServiceArgument {
	return &apipb.ExecuteServiceArgument{StringArray: s}
}

func call(starts, ends []string) *apipb.ExecuteServiceRequest {
	return &apipb.ExecuteServiceRequest{Key: KeySetDispatches, Args: []*apipb.ExecuteServiceArgument{strArg(starts...), strArg(ends...)}}
}

func confirmCall(starts ...string) *apipb.ExecuteServiceRequest {
	return &apipb.ExecuteServiceRequest{Key: KeyConfirmBlocks, Args: []*apipb.ExecuteServiceArgument{strArg(starts...)}}
}

func TestF1_7_ActionsList(t *testing.T) {
	a := Actions()
	if len(a) != 2 || apipb.ID(a[0]) != 41 || apipb.ID(a[1]) != 41 {
		t.Fatalf("actions %v", a)
	}
	m := a[0].(*apipb.ListEntitiesServicesResponse)
	if m.Name != "set_dispatches" || m.Key != 0x5001 || len(m.Args) != 2 ||
		m.Args[0].Name != "starts" || m.Args[1].Name != "ends" ||
		m.Args[0].Type != apipb.ServiceArgType_SERVICE_ARG_TYPE_STRING_ARRAY ||
		m.Args[1].Type != apipb.ServiceArgType_SERVICE_ARG_TYPE_STRING_ARRAY {
		t.Errorf("message %v", m)
	}
	m2 := a[1].(*apipb.ListEntitiesServicesResponse)
	if m2.Name != "confirm_blocks" || m2.Key != 0x5002 || len(m2.Args) != 1 ||
		m2.Args[0].Name != "starts" || m2.Args[0].Type != apipb.ServiceArgType_SERVICE_ARG_TYPE_STRING_ARRAY {
		t.Errorf("message %v", m2)
	}
}

func TestF1_7_DecodeAction(t *testing.T) {
	cmd, err := DecodeAction(call(
		[]string{"2026-12-03T13:00:00+01:00", "2026-12-02T23:30:00+00:00"},
		[]string{"2026-12-03T13:30:00+01:00", "2026-12-03T05:30:00Z"}))
	if err != nil {
		t.Fatal(err)
	}
	got := cmd.(model.SetDispatches).List.Windows()
	want := []model.Window{{Start: 1796254200, End: 1796275800}, {Start: 1796299200, End: 1796301000}}
	if len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("windows %v, want %v", got, want)
	}
	cmd, err = DecodeAction(call(nil, nil))
	if err != nil || cmd.(model.SetDispatches).List != (model.DispatchList{}) {
		t.Errorf("empty call: %v, %v", cmd, err)
	}
}

func TestF1_9_DecodeActionInvalid(t *testing.T) {
	const a, b = "2026-12-02T23:30:00Z", "2026-12-03T00:30:00Z"
	many := func(n int) []string {
		s := make([]string, n)
		for i := range s {
			s[i] = a
		}
		return s
	}
	cases := []struct {
		name string
		r    *apipb.ExecuteServiceRequest
		want string
	}{
		{"1 argument", &apipb.ExecuteServiceRequest{Key: KeySetDispatches, Args: []*apipb.ExecuteServiceArgument{strArg(a)}}, "want 2 arguments, got 1"},
		{"3 arguments", &apipb.ExecuteServiceRequest{Key: KeySetDispatches, Args: []*apipb.ExecuteServiceArgument{strArg(), strArg(), strArg()}}, "want 2 arguments, got 3"},
		{"single string", &apipb.ExecuteServiceRequest{Key: KeySetDispatches, Args: []*apipb.ExecuteServiceArgument{{String_: a}, strArg(b)}}, "argument 1 is not a list of strings"},
		{"int array", &apipb.ExecuteServiceRequest{Key: KeySetDispatches, Args: []*apipb.ExecuteServiceArgument{strArg(a), {IntArray: []int32{1}}}}, "argument 2 is not a list of strings"},
		{"nil argument", &apipb.ExecuteServiceRequest{Key: KeySetDispatches, Args: []*apipb.ExecuteServiceArgument{strArg(a), nil}}, "argument 2 is not a list of strings"},
		{"lengths", call([]string{a, a}, []string{b}), "2 starts but 1 ends"},
		{"17 windows", call(many(17), many(17)), "17 windows, at most 16"},
		{"bad start", call([]string{a, "tomorrow"}, []string{b, b}), "window 2: bad start time"},
		{"41 bytes", call([]string{a}, []string{"2026-12-03T00:30:00." + strings.Repeat("0", 20) + "Z"}), "window 1: bad end time"},
		{"year 10000", call([]string{a}, []string{"10000-01-01T00:00:00Z"}), "window 1: bad end time"},
		{"end == start", call([]string{a}, []string{a}), "window 1: end is not after start"},
		{"25 h", call([]string{a}, []string{"2026-12-04T00:30:00Z"}), "window 1: longer than 24 h"},
	}
	if len("2026-12-03T00:30:00."+strings.Repeat("0", 20)+"Z") != 41 {
		t.Fatal("test string is not 41 bytes")
	}
	for _, c := range cases {
		cmd, err := DecodeAction(c.r)
		if cmd != nil || err == nil || err.Error() != c.want || errors.Is(err, ErrUnknownAction) {
			t.Errorf("%s: %v, %v; want %q", c.name, cmd, err, c.want)
		}
	}
	r := call(nil, nil)
	r.Key = 0x5099
	if _, err := DecodeAction(r); !errors.Is(err, ErrUnknownAction) {
		t.Errorf("wrong key: %v", err)
	}
}

func TestF3_2_DecodeConfirmBlocks(t *testing.T) {
	// Valid: unsorted, duplicates, TZ offset normalized to UTC half-hour.
	cmd, err := DecodeAction(confirmCall(
		"2026-12-03T01:00:00+01:00", // 2026-12-03T00:00:00Z = 1796256000
		"2026-12-02T23:30:00Z",      // 1796254200
		"2026-12-02T23:30:00+00:00",
	))
	if err != nil {
		t.Fatal(err)
	}
	got := cmd.(model.ConfirmBlocks)
	want := []int64{1796254200, 1796256000}
	if !slices.Equal(got.Starts, want) {
		t.Fatalf("Starts = %v, want %v", got.Starts, want)
	}

	many := func(n int) []string {
		s := make([]string, n)
		for i := range s {
			s[i] = "2026-12-02T23:30:00Z"
		}
		return s
	}
	for _, c := range []struct {
		name string
		r    *apipb.ExecuteServiceRequest
		want string
	}{
		{"0 args", &apipb.ExecuteServiceRequest{Key: KeyConfirmBlocks}, "want 1 argument, got 0"},
		{"2 args", &apipb.ExecuteServiceRequest{Key: KeyConfirmBlocks, Args: []*apipb.ExecuteServiceArgument{strArg("2026-12-02T23:30:00Z"), strArg()}}, "want 1 argument, got 2"},
		{"nil arg", &apipb.ExecuteServiceRequest{Key: KeyConfirmBlocks, Args: []*apipb.ExecuteServiceArgument{nil}}, "argument 1 is not a list of strings"},
		{"scalar string", &apipb.ExecuteServiceRequest{Key: KeyConfirmBlocks, Args: []*apipb.ExecuteServiceArgument{{String_: "2026-12-02T23:30:00Z"}}}, "argument 1 is not a list of strings"},
		{"int array", &apipb.ExecuteServiceRequest{Key: KeyConfirmBlocks, Args: []*apipb.ExecuteServiceArgument{{IntArray: []int32{1}}}}, "argument 1 is not a list of strings"},
		{"empty array", confirmCall(), "0 blocks, want 1..64"},
		{"too many", confirmCall(many(config.MaxConfirmBlocks + 1)...), "65 blocks, want 1..64"},
		{"not half-hour", confirmCall("2026-12-02T23:15:00Z"), "block 1: not a half-hour"},
		{"bad second", confirmCall("2026-12-02T23:30:01Z"), "block 1: not a half-hour"},
		{"bad time", confirmCall("not-a-time"), "block 1: bad time"},
		{"year 10000", confirmCall("10000-01-01T00:00:00Z"), "block 1: bad time"},
	} {
		cmd, err := DecodeAction(c.r)
		if cmd != nil || err == nil || err.Error() != c.want || errors.Is(err, ErrUnknownAction) {
			t.Errorf("%s: got (%v, %v), want %q", c.name, cmd, err, c.want)
		}
	}
}

func FuzzDecodeAction(f *testing.F) {
	seed := func(key uint32, starts, ends []string) {
		f.Add(key, []byte(strings.Join(starts, "\n")), []byte(strings.Join(ends, "\n")))
	}
	seed(KeySetDispatches, []string{"2026-12-02T23:30:00Z"}, []string{"2026-12-03T00:30:00Z"})
	seed(KeySetDispatches, nil, nil)
	seed(KeyConfirmBlocks, []string{"2026-12-02T23:30:00Z"}, nil)
	seed(KeyConfirmBlocks, []string{"2026-12-02T23:15:00Z"}, nil)
	var s, e []string
	for i := 0; i < 17; i++ {
		s = append(s, fmt.Sprintf("2026-12-02T%02d:00:00Z", i))
		e = append(e, fmt.Sprintf("2026-12-02T%02d:30:00Z", i))
	}
	seed(KeySetDispatches, s, e)
	f.Fuzz(func(t *testing.T, key uint32, a, b []byte) {
		split := func(x []byte) []string {
			if len(x) == 0 {
				return nil
			}
			var out []string
			for _, p := range bytes.Split(x, []byte("\n")) {
				out = append(out, string(p))
			}
			return out
		}
		var r *apipb.ExecuteServiceRequest
		if key == KeyConfirmBlocks {
			r = &apipb.ExecuteServiceRequest{Key: key, Args: []*apipb.ExecuteServiceArgument{strArg(split(a)...)}}
		} else {
			r = call(split(a), split(b))
			r.Key = key
		}
		cmd, err := DecodeAction(r)
		if err != nil {
			return
		}
		switch v := cmd.(type) {
		case model.SetDispatches:
			if !v.List.Valid() {
				t.Fatalf("invalid list accepted for %q %q", a, b)
			}
		case model.ConfirmBlocks:
			if len(v.Starts) == 0 || len(v.Starts) > config.MaxConfirmBlocks {
				t.Fatalf("invalid confirm count %d", len(v.Starts))
			}
			for i, st := range v.Starts {
				if st < 1 || st > model.MaxTime || st%1800 != 0 || (i > 0 && v.Starts[i-1] >= st) {
					t.Fatalf("invalid confirm starts %v", v.Starts)
				}
			}
		default:
			t.Fatalf("unexpected command type %T", cmd)
		}
	})
}

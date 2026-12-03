// SPDX-License-Identifier: MIT

package apipb

import (
	"testing"

	"google.golang.org/protobuf/proto"
)

// The IDs in SPEC §9.4 and §9.6, as the pinned api.proto defines them.
func TestIDs(t *testing.T) {
	want := map[uint16]proto.Message{
		1: &HelloRequest{}, 2: &HelloResponse{}, 3: &ConnectRequest{}, 4: &ConnectResponse{},
		5: &DisconnectRequest{}, 6: &DisconnectResponse{}, 7: &PingRequest{}, 8: &PingResponse{},
		9: &DeviceInfoRequest{}, 10: &DeviceInfoResponse{}, 11: &ListEntitiesRequest{},
		12: &ListEntitiesBinarySensorResponse{}, 16: &ListEntitiesSensorResponse{},
		17: &ListEntitiesSwitchResponse{}, 18: &ListEntitiesTextSensorResponse{},
		19: &ListEntitiesDoneResponse{}, 20: &SubscribeStatesRequest{},
		21: &BinarySensorStateResponse{}, 25: &SensorStateResponse{}, 26: &SwitchStateResponse{},
		27: &TextSensorStateResponse{}, 28: &SubscribeLogsRequest{}, 29: &SubscribeLogsResponse{},
		33: &SwitchCommandRequest{}, 41: &ListEntitiesServicesResponse{},
		42: &ExecuteServiceRequest{}, 49: &ListEntitiesNumberResponse{}, 50: &NumberStateResponse{},
		51: &NumberCommandRequest{}, 52: &ListEntitiesSelectResponse{}, 53: &SelectStateResponse{},
		54: &SelectCommandRequest{}, 61: &ListEntitiesButtonResponse{}, 62: &ButtonCommandRequest{},
		103: &ListEntitiesTimeResponse{}, 104: &TimeStateResponse{}, 105: &TimeCommandRequest{},
	}
	if Count() != len(want) {
		t.Fatalf("Count() = %d, want %d", Count(), len(want))
	}
	for id, m := range want {
		if got := ID(m); got != id {
			t.Errorf("ID(%T) = %d, want %d", m, got, id)
		}
		n := New(id)
		if n == nil || n.ProtoReflect().Descriptor() != m.ProtoReflect().Descriptor() {
			t.Errorf("New(%d) = %T, want %T", id, n, m)
		}
	}
	if New(124) != nil || New(0) != nil || ID(&AreaInfo{}) != 0 {
		t.Error("unexpected ID for non-subset message")
	}
}

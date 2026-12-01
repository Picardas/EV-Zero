// SPDX-License-Identifier: MIT

// Package apipb holds the Go code generated from proto/ (the ESPHome 2025.7.5 API subset, SPEC
// §9.4) and the message-ID lookup built from the (id) option. Only ids.go is hand-written.
package apipb

import (
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
)

var (
	byID   = map[uint16]protoreflect.MessageType{}
	byName = map[protoreflect.FullName]uint16{}
)

// The IDs come from the (id) message option, so there is no hand-maintained table (SPEC §9.4).
func init() {
	msgs := File_api_subset_proto.Messages()
	for i := 0; i < msgs.Len(); i++ {
		md := msgs.Get(i)
		id, _ := proto.GetExtension(md.Options(), E_Id).(uint32)
		if id == 0 || id > 0xFFFF {
			continue // helper messages (AreaInfo, DeviceInfo) carry no ID
		}
		mt, err := protoregistry.GlobalTypes.FindMessageByName(md.FullName())
		if err != nil {
			continue
		}
		byID[uint16(id)] = mt
		byName[md.FullName()] = uint16(id)
	}
}

// ID returns the ESPHome message type ID of m, or 0 if m has none.
func ID(m proto.Message) uint16 {
	return byName[m.ProtoReflect().Descriptor().FullName()]
}

// New returns a new, empty message for type ID id, or nil if the subset has no such message.
func New(id uint16) proto.Message {
	mt, ok := byID[id]
	if !ok {
		return nil
	}
	return mt.New().Interface()
}

// Count returns the number of messages with an ID, for tests.
func Count() int { return len(byID) }

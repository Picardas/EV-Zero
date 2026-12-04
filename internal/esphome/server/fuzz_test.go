// SPDX-License-Identifier: MIT

package server

import (
	"context"
	"io"
	"net"
	"net/netip"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/Picardas/ev-zero/internal/esphome/apipb"
	"github.com/Picardas/ev-zero/internal/esphome/entities"
	"github.com/Picardas/ev-zero/internal/logx"
)

// FuzzMessage dispatches arbitrary decrypted messages (SPEC §13.2): any type, any body.
func FuzzMessage(f *testing.F) {
	seed := func(m proto.Message) {
		b, _ := proto.Marshal(m)
		f.Add(apipb.ID(m), b)
	}
	seed(&apipb.HelloRequest{ClientInfo: "Home Assistant", ApiVersionMajor: 1, ApiVersionMinor: 14})
	seed(&apipb.SubscribeStatesRequest{})
	seed(&apipb.SubscribeLogsRequest{Level: apipb.LogLevel_LOG_LEVEL_DEBUG, DumpConfig: true})
	seed(&apipb.SelectCommandRequest{Key: entities.KeyChargeMode, State: "On"})
	seed(&apipb.NumberCommandRequest{Key: entities.KeyVoltageCorrection, State: 99})
	seed(&apipb.TimeCommandRequest{Key: entities.KeyTimer1Start, Hour: 25})
	seed(&apipb.SwitchCommandRequest{Key: entities.KeyTimer2Enabled, State: true})
	seed(&apipb.NumberCommandRequest{Key: entities.KeyPeakRate, State: 0.3})
	seed(&apipb.SelectCommandRequest{Key: entities.KeyCurrency, State: "EUR"})
	seed(&apipb.ButtonCommandRequest{Key: entities.KeyResetBridge})
	seed(&apipb.ButtonCommandRequest{Key: entities.KeyRestart})
	seed(&apipb.ExecuteServiceRequest{Key: entities.KeySetDispatches, Args: []*apipb.ExecuteServiceArgument{
		{StringArray: []string{"2026-12-02T23:30:00Z"}}, {StringArray: []string{"2026-12-03T00:30:00Z"}}}})
	var starts, ends []string
	for i := 0; i < 17; i++ {
		starts, ends = append(starts, "2026-12-02T23:30:00Z"), append(ends, "2026-12-03T00:30:00Z")
	}
	seed(&apipb.ExecuteServiceRequest{Key: entities.KeySetDispatches, Args: []*apipb.ExecuteServiceArgument{
		{StringArray: starts}, {StringArray: ends}}})
	seed(&apipb.ExecuteServiceRequest{Key: entities.KeyConfirmBlocks, Args: []*apipb.ExecuteServiceArgument{
		{StringArray: []string{"2026-12-02T23:30:00Z", "2026-12-03T00:00:00Z"}}}})
	seed(&apipb.ExecuteServiceRequest{Key: entities.KeyConfirmBlocks, Args: []*apipb.ExecuteServiceArgument{
		{StringArray: []string{"bad-time"}}}})
	seed(&apipb.ListEntitiesRequest{})
	seed(&apipb.DeviceInfoRequest{})
	seed(&apipb.DisconnectRequest{})
	f.Add(uint16(124), []byte{0x0a, 0x20})
	f.Add(uint16(54), []byte{0x12, 0xff, 0xff, 0xff, 0xff, 0x0f})

	logx.SetOutput(io.Discard)
	ctl := newFake()
	srv := New(ctl, testID, testPSK)
	defer logx.SetSink(nil)
	f.Fuzz(func(t *testing.T, typ uint16, body []byte) {
		a, b := net.Pipe()
		defer b.Close()
		c := newSession(srv, a, netip.Addr{})
		srv.mu.Lock()
		srv.conns[c] = struct{}{}
		srv.established++
		srv.mu.Unlock()
		stop := make(chan struct{})
		go func() { // drain the send queue as the writer would
			for {
				select {
				case bt := <-c.out:
					for _, m := range bt.msgs {
						if len(m.body) > 0xFFFF-20 {
							t.Errorf("type %d body %d bytes", m.typ, len(m.body))
						}
					}
				case <-stop:
					return
				}
			}
		}()
		c.dispatch(context.Background(), typ, body)
		c.dispatch(context.Background(), typ, body) // repeated messages must be safe too
		close(stop)
		srv.remove(c)
	})
}

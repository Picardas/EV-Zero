// SPDX-License-Identifier: MIT

package server

import (
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/Picardas/ev-zero/internal/config"
	"github.com/Picardas/ev-zero/internal/esphome/apipb"
	"github.com/Picardas/ev-zero/internal/esphome/entities"
	"github.com/Picardas/ev-zero/internal/esphome/noise"
	"github.com/Picardas/ev-zero/internal/logx"
	"github.com/Picardas/ev-zero/internal/model"
)

// outMsg is one encoded message waiting to be encrypted and sent.
type outMsg struct {
	typ  uint16
	body []byte
}

// batch is one send-queue entry. Replies that belong together (ListEntities, the initial state
// dump, the log replay) are one entry, so the queue bound counts events rather than frames.
type batch struct {
	msgs  []outMsg
	final bool // close the session after sending
}

type session struct {
	srv  *Server
	conn net.Conn
	ip   netip.Addr

	// Guarded by srv.mu.
	tr          *noise.Transport
	inHandshake bool
	logLevel    apipb.LogLevel // 0: not subscribed to logs

	out        chan batch
	done       chan struct{}
	writerDone chan struct{}
	closeOnce  sync.Once
	reason     atomic.Pointer[string] // why the session was closed from outside the reader

	push pushState
}

func newSession(s *Server, conn net.Conn, ip netip.Addr) *session {
	return &session{
		srv:        s,
		conn:       conn,
		ip:         ip,
		out:        make(chan batch, config.SendQueueFrames),
		done:       make(chan struct{}),
		writerDone: make(chan struct{}),
	}
}

// close closes the connection. It never logs, because the log sink calls it (SPEC §11.1); a
// non-empty reason is logged by the reader goroutine when it notices.
func (c *session) close(reason string) {
	c.closeOnce.Do(func() {
		if reason != "" {
			c.reason.Store(&reason)
		}
		close(c.done)
		c.conn.Close()
	})
}

func (c *session) closed() bool {
	select {
	case <-c.done:
		return true
	default:
		return false
	}
}

// enqueue adds b to the send queue without blocking. A full queue closes the session
// (SPEC §9.2): the client is not keeping up and HA will reconnect.
func (c *session) enqueue(b batch) bool {
	if c.closed() {
		return false
	}
	select {
	case c.out <- b:
		return true
	default:
		c.close("send queue full")
		return false
	}
}

func encode(msgs []proto.Message) []outMsg {
	out := make([]outMsg, 0, len(msgs))
	for _, m := range msgs {
		body, err := proto.Marshal(m)
		if err != nil {
			continue // cannot happen for the generated subset
		}
		out = append(out, outMsg{typ: apipb.ID(m), body: body})
	}
	return out
}

// send queues msgs as one batch.
func (c *session) send(msgs ...proto.Message) bool {
	if len(msgs) == 0 {
		return true
	}
	return c.enqueue(batch{msgs: encode(msgs)})
}

// sendFinal queues msg and closes the session once it is written.
func (c *session) sendFinal(msg proto.Message) {
	if !c.enqueue(batch{msgs: encode([]proto.Message{msg}), final: true}) {
		c.close("")
	}
}

// run performs the handshake and then serves the session.
func (c *session) run(ctx context.Context, accepted time.Time) {
	tr, fr, ok := c.handshake(accepted)
	if !ok {
		return
	}
	c.srv.promote(c, tr)
	logx.Infof("Home Assistant Noise session established")
	c.conn.SetDeadline(time.Time{})
	go c.writer()
	if c.serve(ctx, fr) {
		// A final reply is queued; the writer closes the session once it is sent.
		select {
		case <-c.writerDone:
		case <-time.After(c.srv.t.write):
		}
	}
	c.close("")
	<-c.writerDone
	if r := c.reason.Load(); r != nil {
		logx.Warnf("closing Home Assistant client %s: %s", c.ip, *r)
	}
}

// handshake runs SPEC §9.1 and §9.3 up to an established transport.
func (c *session) handshake(accepted time.Time) (*noise.Transport, *noise.FrameReader, bool) {
	c.conn.SetDeadline(accepted.Add(c.srv.t.handshake))
	fr := noise.NewFrameReader(c.conn)
	if _, err := fr.Next(); err != nil {
		c.handshakeReadError(err)
		return nil, nil, false
	}
	// The client hello's content is reserved by ESPHome and ignored. Reply at once: aioesphomeapi
	// pipelines msg1 behind the hello but waits for our hello before reading msg2.
	if !c.writeRaw(noise.ServerHello(c.srv.id.Name, c.srv.id.MAC)) {
		return nil, nil, false
	}
	msg1, err := fr.Next()
	if err != nil {
		c.handshakeReadError(err)
		return nil, nil, false
	}
	r, err := noise.NewResponder(c.srv.psk[:], c.srv.rng())
	if err != nil {
		logx.Errorf("Noise responder: %v", err)
		return nil, nil, false
	}
	reply, tr, err := r.Respond(msg1)
	c.writeRaw(reply)
	if err != nil {
		c.lingerClose()
	}
	switch {
	case errors.Is(err, noise.ErrHandshakeMAC):
		limitedf(logx.Warn, "Noise handshake MAC failure")
		if c.srv.backoff.fail(c.ip, c.srv.now()) {
			logx.Warnf("refusing %s for %s after %d handshake MAC failures", c.ip, config.BackoffDuration, config.BackoffFailures)
		}
		return nil, nil, false
	case err != nil:
		limitedf(logx.Warn, "rejecting invalid Noise handshake frame (len=%d)", len(msg1))
		return nil, nil, false
	}
	return tr, fr, true
}

func (c *session) handshakeReadError(err error) {
	var fe *noise.FrameError
	var ne net.Error
	switch {
	case errors.Is(err, noise.ErrPlaintext):
		logx.Infof("plaintext probe received; signaling encryption required")
		c.writeRaw(noise.PlaintextProbeReply())
		c.lingerClose()
	case errors.As(err, &fe):
		limitedf(logx.Warn, "rejecting invalid client frame (preamble=0x%02X len=%d)", fe.Preamble, fe.Len)
	case errors.As(err, &ne) && ne.Timeout():
		logx.Infof("closing client: Noise handshake timeout")
	default:
		logx.Debugf("API client %s closed during handshake: %v", c.ip, err)
	}
}

// writeRaw writes pre-handshake bytes synchronously, under the handshake deadline.
func (c *session) writeRaw(b []byte) bool {
	_, err := c.conn.Write(b)
	return err == nil
}

// lingerClose sends FIN after a final reply and discards what the client already sent. Closing
// with unread input makes the kernel send RST, which can destroy the reply before the client
// reads it; HA must see "Encryption required" and "Handshake MAC failure" to act on them.
func (c *session) lingerClose() {
	if tc, ok := c.conn.(*net.TCPConn); ok {
		tc.CloseWrite()
	}
	c.conn.SetReadDeadline(time.Now().Add(config.APILingerClose))
	io.CopyN(io.Discard, c.conn, config.MaxFramePayload)
}

// serve reads frames until the session ends, keeping the session alive per SPEC §9.2: ping after
// pingAfter of silence, close after idleClose. Deadlines are real socket deadlines, so a silent
// client is reaped on time whatever other clients do. It returns true if a final reply is queued.
func (c *session) serve(ctx context.Context, fr *noise.FrameReader) bool {
	t := c.srv.t
	lastRx := time.Now()
	pinged := false
	for {
		limit := t.pingAfter
		if pinged {
			limit = t.idleClose
		}
		c.conn.SetReadDeadline(lastRx.Add(limit))
		p, err := fr.Next()
		if err != nil {
			var ne net.Error
			var fe *noise.FrameError
			switch {
			case c.closed():
			case errors.As(err, &ne) && ne.Timeout():
				if !pinged {
					pinged = true
					c.send(&apipb.PingRequest{})
					continue
				}
				logx.Infof("closing idle Home Assistant client")
			case errors.As(err, &fe):
				limitedf(logx.Warn, "rejecting invalid client frame (preamble=0x%02X len=%d)", fe.Preamble, fe.Len)
			case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, net.ErrClosed):
				logx.Debugf("Home Assistant client %s disconnected", c.ip)
			default:
				logx.Debugf("Home Assistant client %s: %v", c.ip, err)
			}
			return false
		}
		lastRx, pinged = time.Now(), false
		typ, body, err := c.tr.Open(p)
		if err != nil {
			limitedf(logx.Warn, "Noise frame decrypt/length failure")
			return false
		}
		if c.dispatch(ctx, typ, body) {
			return true
		}
	}
}

// writer encrypts and sends queued batches in order; it is the only user of tr.Seal.
func (c *session) writer() {
	defer close(c.writerDone)
	var buf []byte
	for {
		var b batch
		select {
		case b = <-c.out:
		case <-c.done:
			return
		}
		buf = buf[:0]
		for _, m := range b.msgs {
			f, err := c.tr.Seal(m.typ, m.body)
			if err != nil {
				continue
			}
			buf = append(buf, f...)
		}
		c.conn.SetWriteDeadline(time.Now().Add(c.srv.t.write))
		if _, err := c.conn.Write(buf); err != nil {
			c.close("")
			return
		}
		if b.final {
			c.close("")
			return
		}
		if cap(buf) > 16<<10 {
			buf = nil // don't pin a large replay buffer for the session's lifetime
		}
	}
}

// dispatch handles one decrypted message (SPEC §9.4). It returns true when the session must end.
func (c *session) dispatch(ctx context.Context, typ uint16, body []byte) bool {
	m := apipb.New(typ)
	if m == nil || !fromClient(m) {
		logx.Debugf("ignoring unknown ESPHome msg type %d", typ)
		return false
	}
	// Unknown fields are kept and ignored, so newer HA Hello fields are harmless (SPEC §9.4).
	// Only the type and size of a bad message are logged, never its contents (SPEC §11.1).
	if err := proto.Unmarshal(body, m); err != nil {
		logx.Debugf("ignoring malformed ESPHome msg type %d (%d bytes)", typ, len(body))
		return false
	}
	id := &c.srv.id
	switch r := m.(type) {
	case *apipb.HelloRequest:
		c.send(&apipb.HelloResponse{
			ApiVersionMajor: config.APIVersionMajor,
			ApiVersionMinor: config.APIVersionMinor,
			ServerInfo:      "EV-Zero " + id.Version,
			Name:            id.Name,
		})
	case *apipb.ConnectRequest:
		c.send(&apipb.ConnectResponse{})
	case *apipb.DisconnectRequest:
		c.sendFinal(&apipb.DisconnectResponse{})
		return true
	case *apipb.PingRequest:
		c.send(&apipb.PingResponse{})
	case *apipb.PingResponse:
		// Traffic; the read loop already reset the keepalive.
	case *apipb.DeviceInfoRequest:
		// project_name and project_version are omitted so HA shows manufacturer and model
		// (SPEC §9.7).
		c.send(&apipb.DeviceInfoResponse{
			Name:                   id.Name,
			MacAddress:             id.MAC,
			EsphomeVersion:         id.Version,
			CompilationTime:        id.BuildTime,
			Model:                  id.Model,
			Manufacturer:           id.Manufacturer,
			FriendlyName:           id.FriendlyName,
			ApiEncryptionSupported: true,
		})
	case *apipb.ListEntitiesRequest:
		all := entities.All()
		cur := c.srv.ctl.Latest().Settings.Tariff.Currency
		c.push.mu.Lock()
		c.push.listCur = cur
		c.push.mu.Unlock()
		msgs := make([]proto.Message, 0, len(all)+2)
		for i := range all {
			msgs = append(msgs, all[i].ListMessage(cur))
		}
		msgs = append(msgs, entities.Actions()...)
		c.send(append(msgs, &apipb.ListEntitiesDoneResponse{})...)
	case *apipb.SubscribeStatesRequest:
		c.subscribeStates()
	case *apipb.SubscribeLogsRequest:
		c.srv.subscribeLogs(c, r.Level)
	case *apipb.SwitchCommandRequest, *apipb.NumberCommandRequest, *apipb.SelectCommandRequest,
		*apipb.ButtonCommandRequest, *apipb.TimeCommandRequest:
		c.srv.command(ctx, m, c.ip)
	case *apipb.ExecuteServiceRequest:
		c.srv.action(ctx, r)
	}
	return false
}

// fromClient reports whether m is a message the client may send (SPEC §9.4). Everything else in
// the subset, such as a HelloResponse sent by a confused client, is treated as unknown.
func fromClient(m proto.Message) bool {
	switch m.(type) {
	case *apipb.HelloRequest, *apipb.ConnectRequest, *apipb.DisconnectRequest, *apipb.PingRequest,
		*apipb.PingResponse, *apipb.DeviceInfoRequest, *apipb.ListEntitiesRequest,
		*apipb.SubscribeStatesRequest, *apipb.SubscribeLogsRequest, *apipb.SwitchCommandRequest,
		*apipb.NumberCommandRequest, *apipb.SelectCommandRequest, *apipb.ButtonCommandRequest,
		*apipb.TimeCommandRequest, *apipb.ExecuteServiceRequest:
		return true
	}
	return false
}

// command applies an entity command from the authenticated client at ip, then pushes the
// entity's state to every subscriber, rejected or not, so HA's UI snaps back (SPEC §9.4).
func (s *Server) command(ctx context.Context, m proto.Message, ip netip.Addr) {
	mark := s.pushSeq.Load()
	cmd, key, err := entities.Decode(m)
	if err != nil {
		logx.Debugf("ignoring ESPHome command (type %d): %v", apipb.ID(m), err)
	} else {
		if _, ok := cmd.(model.Reboot); ok {
			cmd = model.Reboot{From: "Home Assistant " + ip.String()} // SPEC §8.8
		}
		cctx, cancel := context.WithTimeout(ctx, s.t.command)
		err = s.ctl.Do(cctx, cmd)
		cancel()
		if err != nil {
			logx.Infof("Home Assistant command rejected: %v", err)
		}
	}
	if key != 0 {
		s.pushEntity(key, mark)
	}
}

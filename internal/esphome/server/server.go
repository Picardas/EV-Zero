// SPDX-License-Identifier: MIT

// Package server implements the ESPHome native API server (SPEC §9): sessions, Noise framing,
// message dispatch, state pushes, keepalive, backoff and log forwarding.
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

	"github.com/Picardas/ev-zero/internal/config"
	"github.com/Picardas/ev-zero/internal/esphome/apipb"
	"github.com/Picardas/ev-zero/internal/esphome/entities"
	"github.com/Picardas/ev-zero/internal/esphome/noise"
	"github.com/Picardas/ev-zero/internal/logx"
	"github.com/Picardas/ev-zero/internal/model"
)

// Identity is what the device reports in the server hello, HelloResponse and DeviceInfo.
type Identity struct {
	Name         string // node name, e.g. "ev-zero"
	FriendlyName string
	MAC          string // lower-case colon form
	Version      string
	BuildTime    string
	Manufacturer string
	Model        string
}

// limitedf is logx.Limitedf, which rate-limits per call site (SPEC §11). Calling it through a
// variable keeps the caller's site as the key; tests replace it to see every line.
var limitedf = logx.Limitedf

// timing holds the protocol timeouts, shortened by tests.
type timing struct {
	handshake, pingAfter, idleClose, write, command, shutdown time.Duration
}

var defaultTiming = timing{
	handshake: config.HandshakeTimeout,
	pingAfter: config.PingAfter,
	idleClose: config.IdleClose,
	write:     config.APIWriteTimeout,
	command:   config.APICommandWait,
	shutdown:  config.APIShutdownGrace,
}

// Server is an ESPHome native API server.
type Server struct {
	ctl model.Controller
	id  Identity
	psk [32]byte

	t   timing
	now func() time.Time // rate limits and backoff; deadlines use the real clock
	rng func() io.Reader // Noise ephemeral source; nil reader means crypto/rand

	pushSeq atomic.Uint64 // numbers every state push, to drop redundant post-command pushes
	serving atomic.Bool   // set when Serve begins; the identity is fixed from then on

	mu          sync.Mutex
	conns       map[*session]struct{}
	handshakes  int
	established int
	logSubs     int
	missed      logBuffer
	backoff     backoffTable
}

// New creates a server. psk is the 32-byte Noise pre-shared key; the caller may wipe its copy
// afterwards. New installs the server as the logx sink for log forwarding, so lines logged from
// now on are kept for the first Home Assistant session that subscribes to logs (SPEC §11.1).
func New(ctl model.Controller, id Identity, psk [32]byte) *Server {
	s := &Server{
		ctl:   ctl,
		id:    id,
		psk:   psk,
		t:     defaultTiming,
		now:   time.Now,
		rng:   func() io.Reader { return nil },
		conns: map[*session]struct{}{},
	}
	logx.SetSink(s.logSink)
	return s
}

// SetMAC sets the MAC address the server reports, for a daemon that learns it only after New.
// It must be called before Serve, not concurrently with it; once Serve has begun it returns an
// error and changes nothing, because sessions read the identity without locking.
func (s *Server) SetMAC(mac string) error {
	if s.serving.Load() {
		return errors.New("SetMAC called after Serve began")
	}
	s.id.MAC = mac
	return nil
}

// Serve accepts connections on ln until ctx is cancelled, then sends DisconnectRequest to every
// established session, closes all sessions and returns nil. ln should be a TCP4 listener on
// config.DefaultPort (SPEC §9.1). Serve closes ln.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	s.serving.Store(true)
	logx.Infof("ESPHome Noise API listening on TCP %s (mac=%s)", ln.Addr(), s.id.MAC)
	stop := context.AfterFunc(ctx, func() { ln.Close() })
	defer stop()

	var wg sync.WaitGroup
	var err error
	for {
		conn, aerr := ln.Accept()
		if aerr != nil {
			if ctx.Err() != nil {
				break
			}
			var ne net.Error
			if errors.As(aerr, &ne) && ne.Timeout() {
				continue
			}
			if errors.Is(aerr, net.ErrClosed) {
				err = aerr
				break
			}
			// Transient errors such as EMFILE: back off briefly rather than spin.
			limitedf(logx.Warn, "API accept failed: %v", aerr)
			select {
			case <-time.After(100 * time.Millisecond):
			case <-ctx.Done():
			}
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.handle(ctx, conn)
		}()
	}
	ln.Close()
	s.shutdown(&wg)
	return err
}

// shutdown tells established clients we are going away, then closes everything.
func (s *Server) shutdown(wg *sync.WaitGroup) {
	s.mu.Lock()
	for c := range s.conns {
		if c.tr != nil {
			c.sendFinal(&apipb.DisconnectRequest{})
		} else {
			c.close("")
		}
	}
	s.mu.Unlock()
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
		return
	case <-time.After(s.t.shutdown):
	}
	s.mu.Lock()
	for c := range s.conns {
		c.close("")
	}
	s.mu.Unlock()
	<-done
}

// Sessions returns the number of established (post-handshake) sessions.
func (s *Server) Sessions() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.established
}

// handle runs one connection from accept to close.
func (s *Server) handle(ctx context.Context, conn net.Conn) {
	accepted := time.Now()
	ip := remoteIP(conn)
	if s.backoff.blocked(ip, s.now()) {
		logx.Debugf("refusing connection from %s: handshake backoff", ip)
		conn.Close()
		return
	}
	c := newSession(s, conn, ip)
	s.mu.Lock()
	switch {
	case len(s.conns) >= config.MaxSessions:
		s.mu.Unlock()
		limitedf(logx.Warn, "rejecting connection: max %d clients reached", config.MaxSessions)
		conn.Close()
		return
	case s.handshakes >= config.MaxHandshakes:
		s.mu.Unlock()
		limitedf(logx.Warn, "rejecting connection: %d handshakes in progress", config.MaxHandshakes)
		conn.Close()
		return
	}
	s.conns[c] = struct{}{}
	s.handshakes++
	c.inHandshake = true
	s.mu.Unlock()

	defer s.remove(c)
	c.run(ctx, accepted)
}

func (s *Server) remove(c *session) {
	c.close("")
	s.mu.Lock()
	delete(s.conns, c)
	if c.inHandshake {
		s.handshakes--
		c.inHandshake = false
	}
	if c.tr != nil {
		s.established--
	}
	if c.logLevel != 0 {
		s.logSubs--
		c.logLevel = 0
	}
	s.mu.Unlock()
	c.stopStates()
}

// promote moves c from handshaking to established, with transport tr.
func (s *Server) promote(c *session, tr *noise.Transport) {
	s.mu.Lock()
	c.tr = tr
	s.handshakes--
	c.inHandshake = false
	s.established++
	s.mu.Unlock()
}

func remoteIP(c net.Conn) netip.Addr {
	if a, ok := c.RemoteAddr().(*net.TCPAddr); ok {
		return a.AddrPort().Addr().Unmap()
	}
	return netip.Addr{}
}

// action applies a user-defined action from an authenticated client (SPEC §9.6.2). API 1.10 has no
// reply; the new state reaches subscribers through the usual pushes.
func (s *Server) action(ctx context.Context, r *apipb.ExecuteServiceRequest) {
	cmd, err := entities.DecodeAction(r)
	switch {
	case errors.Is(err, entities.ErrUnknownAction):
		logx.Debugf("ignoring ESPHome action with unknown key 0x%X", r.Key)
		return
	case err != nil:
		if r.GetKey() == entities.KeyConfirmBlocks {
			logx.Warnf("backfill confirmation rejected: %v", err)
		} else {
			logx.Warnf("dispatch list rejected: %v (the list held is kept)", err)
		}
		return
	}
	cctx, cancel := context.WithTimeout(ctx, s.t.command)
	err = s.ctl.Do(cctx, cmd)
	cancel()
	if err != nil {
		logx.Infof("Home Assistant command rejected: %v", err)
	}
}

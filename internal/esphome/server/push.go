// SPDX-License-Identifier: MIT

package server

import (
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/Picardas/ev-zero/internal/config"
	"github.com/Picardas/ev-zero/internal/esphome/entities"
	"github.com/Picardas/ev-zero/internal/model"
)

// pushState tracks what one session was last sent, for on-change pushes (SPEC §9.5).
type pushState struct {
	mu         sync.Mutex
	subscribed bool
	cancel     func()
	lastAt     time.Time // newest snapshot pushed, to drop stale ones
	sent       []entities.State
	sentAt     []time.Time
	sentSeq    []uint64
	// listCur is the currency the entities were last listed with; empty before the first list.
	listCur string
}

// subscribeStates sends every stateful entity's state and then pushes changes (SPEC §9.5).
func (c *session) subscribeStates() {
	p := &c.push
	p.mu.Lock()
	if p.subscribed {
		p.mu.Unlock()
		snap := c.srv.ctl.Latest()
		c.pushSnapshot(&snap, true, 0, 0)
		return
	}
	n := len(entities.All())
	p.subscribed = true
	p.sent = make([]entities.State, n)
	p.sentAt = make([]time.Time, n)
	p.sentSeq = make([]uint64, n)
	// Subscribe before reading Latest, so no snapshot falls between the two.
	ch, cancel := c.srv.ctl.Subscribe()
	p.cancel = cancel
	p.mu.Unlock()

	snap := c.srv.ctl.Latest()
	c.pushSnapshot(&snap, true, 0, 0)
	go func() {
		for {
			select {
			case s, ok := <-ch:
				if !ok {
					return
				}
				c.pushSnapshot(&s, false, 0, 0)
			case <-c.done:
				return
			}
		}
	}()
}

func (c *session) stopStates() {
	p := &c.push
	p.mu.Lock()
	cancel := p.cancel
	p.cancel = nil
	p.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// pushSnapshot queues the states that changed since the last push. full sends every state.
// forceKey names an entity to send regardless of change (after a command), unless an identical
// state already went out after push number mark, i.e. after the command started. Sensors are
// compared at their published precision and rate-limited; a held-back change goes out with the
// next snapshot after the interval, since the controller publishes one every tick.
func (c *session) pushSnapshot(snap *model.Snapshot, full bool, forceKey uint32, mark uint64) {
	p := &c.push
	p.mu.Lock()
	// Hold the lock while queueing, so two pushes cannot reach the queue out of order.
	defer p.mu.Unlock()
	if !p.subscribed {
		return
	}
	// Units are sent at list time, so a currency change needs a new list (SPEC §8.10.1).
	if p.listCur != "" && snap.Settings.Tariff.Currency != p.listCur {
		c.close("the currency changed; the entities must be listed again")
		return
	}
	if !full && forceKey == 0 && snap.At.Before(p.lastAt) {
		return
	}
	if snap.At.After(p.lastAt) {
		p.lastAt = snap.At
	}
	now := c.srv.now()
	all := entities.All()
	var msgs []proto.Message
	for i := range all {
		e := &all[i]
		if !e.Stateful() {
			continue
		}
		st := e.State(snap)
		switch {
		case full:
		case e.Key == forceKey:
			if p.sentSeq[i] > mark && e.Equal(st, p.sent[i]) {
				continue
			}
		case !due(e, st, p.sent[i], now.Sub(p.sentAt[i])):
			continue
		}
		p.sent[i], p.sentAt[i], p.sentSeq[i] = st, now, c.srv.pushSeq.Add(1)
		msgs = append(msgs, e.StateMessage(st))
	}
	c.send(msgs...)
}

// due reports whether a changed state should be pushed now (SPEC §9.5).
func due(e *entities.Entity, st, last entities.State, since time.Duration) bool {
	if e.Equal(st, last) {
		return false
	}
	if st.Missing != last.Missing || e.Platform != entities.Sensor {
		return true // missing transitions and non-sensors go immediately
	}
	limit := config.SensorMinInterval
	if e.Slow {
		limit = config.SlowSensorInterval
	}
	return since >= limit
}

// pushEntity sends entity key's current state to every state subscriber that has not been sent
// it since push number mark.
func (s *Server) pushEntity(key uint32, mark uint64) {
	snap := s.ctl.Latest()
	s.mu.Lock()
	sessions := make([]*session, 0, len(s.conns))
	for c := range s.conns {
		sessions = append(sessions, c)
	}
	s.mu.Unlock()
	for _, c := range sessions {
		c.pushSnapshot(&snap, false, key, mark)
	}
}

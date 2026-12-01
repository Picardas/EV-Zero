// SPDX-License-Identifier: MIT

package server

import (
	"net/netip"
	"sync"
	"time"

	"github.com/Picardas/ev-zero/internal/config"
)

// backoffTable refuses an IPv4 address for config.BackoffDuration after config.BackoffFailures
// handshake MAC failures within config.BackoffWindow (SPEC §9.2). It holds at most
// config.BackoffTableSize addresses, so a scan from many addresses cannot grow it.
type backoffTable struct {
	mu      sync.Mutex
	entries []backoffEntry
}

type backoffEntry struct {
	ip    netip.Addr
	fails []time.Time
	until time.Time
	last  time.Time
}

func (b *backoffTable) find(ip netip.Addr) *backoffEntry {
	for i := range b.entries {
		if b.entries[i].ip == ip {
			return &b.entries[i]
		}
	}
	return nil
}

// blocked reports whether ip is currently refused.
func (b *backoffTable) blocked(ip netip.Addr, now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	e := b.find(ip)
	return e != nil && now.Before(e.until)
}

// fail records a MAC failure from ip and reports whether ip has just become blocked.
func (b *backoffTable) fail(ip netip.Addr, now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	e := b.find(ip)
	if e == nil {
		if len(b.entries) < config.BackoffTableSize {
			b.entries = append(b.entries, backoffEntry{ip: ip})
			e = &b.entries[len(b.entries)-1]
		} else {
			e = b.victim(now)
			*e = backoffEntry{ip: ip}
		}
	}
	e.last = now
	kept := e.fails[:0]
	for _, t := range e.fails {
		if now.Sub(t) < config.BackoffWindow {
			kept = append(kept, t)
		}
	}
	e.fails = append(kept, now)
	if len(e.fails) >= config.BackoffFailures {
		e.fails = e.fails[:0]
		e.until = now.Add(config.BackoffDuration)
		return true
	}
	return false
}

// victim picks the entry to replace when the table is full: one that is not blocking, least
// recently active; if every entry is blocking, the one whose block ends first.
func (b *backoffTable) victim(now time.Time) *backoffEntry {
	var best *backoffEntry
	for i := range b.entries {
		e := &b.entries[i]
		active := now.Before(e.until)
		switch {
		case best == nil:
			best = e
		case now.Before(best.until) && !active:
			best = e
		case now.Before(best.until) == active:
			if (active && e.until.Before(best.until)) || (!active && e.last.Before(best.last)) {
				best = e
			}
		}
	}
	return best
}

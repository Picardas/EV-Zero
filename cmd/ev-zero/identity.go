// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"errors"
	"net"
	"time"

	"github.com/Picardas/ev-zero/internal/logx"
	"github.com/Picardas/ev-zero/internal/state"
	"github.com/Picardas/ev-zero/internal/sysinfo"
)

// macSource says where the MAC address the daemon reports came from (SPEC §9.7).
type macSource int

const (
	macNone      macSource = iota // nothing found yet
	macPermanent                  // wlan0's permanent (burned-in) address
	macSaved                      // the identity file: wlan0's permanent address seen earlier
	macCurrent                    // wlan0's current address, not known to be permanent
	macEth                        // eth0's address
)

// macReader is what macResolver reads from the host; sysinfo.Host implements it.
type macReader interface {
	WlanMAC() (mac string, permanent bool, err error)
	EthMAC() (string, error)
}

var _ macReader = sysinfo.Host{}

// macResolver picks the MAC address Home Assistant identifies the device by, in this order:
// wlan0's permanent address, the one saved in the identity file, wlan0's current address, eth0's
// address. It never invents one. wlan0's permanent address is saved in the identity file, so a
// later start that finds wlan0 not up yet, or randomised, still reports the same device.
//
// A macResolver is used by one goroutine at a time.
type macResolver struct {
	host   macReader
	path   string // the identity file
	saved  string // its wlan_mac, once loaded
	loaded bool
}

func newMACResolver(host macReader, identityPath string) *macResolver {
	return &macResolver{host: host, path: identityPath}
}

// load reads the identity file once. A problem with it is logged and treated as no saved MAC.
func (r *macResolver) load() {
	if r.loaded {
		return
	}
	r.loaded = true
	id, warns, err := state.LoadIdentity(r.path)
	for _, w := range warns {
		logx.Warnf("%s", w)
	}
	if err != nil {
		logx.Warnf("ignoring the identity file: %v", err)
		return
	}
	r.saved = id.WlanMAC
}

// resolve returns the best MAC address available now and where it came from, or "" and macNone.
// A permanent wlan0 address is saved to the identity file if it is not there already.
func (r *macResolver) resolve() (string, macSource) {
	r.load()
	wlan, permanent, werr := r.host.WlanMAC()
	switch {
	case werr == nil && permanent:
		r.persist(wlan)
		return wlan, macPermanent
	case r.saved != "":
		return r.saved, macSaved
	case werr == nil:
		return wlan, macCurrent
	}
	eth, eerr := r.host.EthMAC()
	if eerr == nil {
		return eth, macEth
	}
	logx.Debugf("no MAC address: %v", errors.Join(werr, eerr))
	return "", macNone
}

// persist saves mac, wlan0's permanent address, in the identity file unless it is there already.
// A failed save is logged; the daemon carries on with mac.
func (r *macResolver) persist(mac string) {
	if mac == r.saved {
		return
	}
	if err := state.SaveIdentity(r.path, state.Identity{WlanMAC: mac}); err != nil {
		logx.Errorf("cannot save the wlan0 MAC address: %v", err)
		return
	}
	if r.saved == "" {
		logx.Infof("saved the wlan0 MAC address %s in %s", mac, r.path)
	} else {
		logx.Warnf("wlan0's permanent MAC address changed from %s to %s (new Wi-Fi hardware?): Home Assistant will see a new device", r.saved, mac)
	}
	r.saved = mac
}

// announce logs why a fallback MAC address is in use.
func announce(mac string, src macSource) {
	switch src {
	case macSaved:
		logx.Warnf("wlan0's permanent MAC address is not available yet; using the saved %s", mac)
	case macCurrent:
		logx.Warnf("wlan0's MAC address %s may not be its permanent one (randomised?); using it until the permanent one is known", mac)
	case macEth:
		logx.Warnf("no wlan0 MAC address; using eth0's %s", mac)
	}
}

// watch runs while the MAC in use, active, is a fallback. Every interval it looks for wlan0's
// permanent address; when one appears it is saved and watch returns. The running daemon keeps
// active, so if the two differ the new identity takes effect on the next restart.
func (r *macResolver) watch(ctx context.Context, active string, every time.Duration) {
	tk := time.NewTicker(every)
	defer tk.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tk.C:
		}
		mac, permanent, err := r.host.WlanMAC()
		if err != nil || !permanent {
			continue
		}
		r.persist(mac)
		if mac != active {
			logx.Warnf("wlan0's permanent MAC address %s is now known; the ESPHome API keeps %s until the next restart", mac, active)
		} else {
			logx.Infof("wlan0's permanent MAC address %s confirmed", mac)
		}
		return
	}
}

// deadliner is a listener whose Accept can be interrupted, as *net.TCPListener.
type deadliner interface {
	SetDeadline(time.Time) error
}

// refuseConns accepts and immediately closes connections on ln until stop returns, so Home
// Assistant sees a quick refusal and retries, instead of waiting for a hello that never comes.
// It returns a function that stops it, waits for it and leaves ln ready for Serve. Without
// deadline support (not a TCP listener), connections are left queued instead.
func refuseConns(ln net.Listener) (stop func()) {
	dl, ok := ln.(deadliner)
	if !ok {
		return func() {}
	}
	quit := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-quit:
				return
			default:
			}
			conn, err := ln.Accept()
			if err == nil {
				conn.Close()
				continue
			}
			if errors.Is(err, net.ErrClosed) {
				return
			}
			var ne net.Error
			if !errors.As(err, &ne) || !ne.Timeout() {
				// Transient errors such as EMFILE: back off briefly rather than spin.
				select {
				case <-quit:
					return
				case <-time.After(100 * time.Millisecond):
				}
			}
		}
	}()
	return func() {
		close(quit)
		_ = dl.SetDeadline(time.Now()) // wake a blocked Accept
		<-done
		_ = dl.SetDeadline(time.Time{})
	}
}

// waitForMAC retries resolve every interval until it finds a MAC address or ctx is cancelled,
// refusing API connections meanwhile. It returns "" and macNone if ctx was cancelled.
func (r *macResolver) waitForMAC(ctx context.Context, ln net.Listener, every time.Duration) (string, macSource) {
	stop := refuseConns(ln)
	defer stop()
	tk := time.NewTicker(every)
	defer tk.Stop()
	for {
		select {
		case <-ctx.Done():
			return "", macNone
		case <-tk.C:
		}
		if mac, src := r.resolve(); src != macNone {
			return mac, src
		}
	}
}

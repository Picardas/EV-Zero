// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime/debug"
	"sync"
	"time"

	"github.com/Picardas/ev-zero/internal/backend"
	"github.com/Picardas/ev-zero/internal/backend/mock"
	"github.com/Picardas/ev-zero/internal/config"
	"github.com/Picardas/ev-zero/internal/controller"
	"github.com/Picardas/ev-zero/internal/ctrl"
	"github.com/Picardas/ev-zero/internal/esphome/server"
	"github.com/Picardas/ev-zero/internal/logx"
	"github.com/Picardas/ev-zero/internal/reboot"
	"github.com/Picardas/ev-zero/internal/sdnotify"
	"github.com/Picardas/ev-zero/internal/sysinfo"
	"github.com/Picardas/ev-zero/internal/version"
)

// Test hooks for MAC resolution (SPEC §9.7). macHost, if set, replaces the real host, also under
// --mock, so a mock daemon can exercise the resolver and the identity file.
var (
	macHost  *sysinfo.Host
	macRetry = config.MACRetry
	macWatch = config.MACWatch
)

// runnerPanic carries a recovered Runner panic out of its goroutine.
type runnerPanic struct {
	value any
	stack []byte
}

func (p *runnerPanic) Error() string { return fmt.Sprintf("controller panic: %v", p.value) }

// mockRebooter stands in for the reboot helper under --mock. Nothing reboots, so the Runner's
// timeout later withdraws the request, as it would with the helper missing.
type mockRebooter struct{}

func (mockRebooter) Request() error {
	logx.Infof("mock: reboot request not acted on (no reboot under --mock)")
	return nil
}

func (mockRebooter) Cancel() error { return nil }

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

// runDaemon runs the daemon until ctx is cancelled (SIGINT/SIGTERM) or the Runner fails.
func runDaemon(ctx context.Context, o daemonOptions) int {
	if o.verbose {
		logx.SetLevel(logx.Debug)
	}
	if os.Geteuid() == 0 && !o.mock {
		logx.Warnf("running as root is discouraged; run the ev-zero systemd unit, which uses the ev-zero user")
	}

	psk, keyPath, err := loadKey(o.keyPath)
	defer clear(psk[:])
	if err != nil {
		logx.Errorf("%v", err)
		return exitFailure
	}
	logx.Debugf("Noise key loaded from %s", keyPath)

	// Listen first, so a port clash fails fast, whether or not the MAC is known yet.
	ln, err := net.Listen("tcp4", o.listen)
	if err != nil {
		logx.Errorf("ESPHome API: %v", err)
		return exitFailure
	}
	defer ln.Close() // Serve closes it too; this covers the paths where Serve never runs
	if o.onListen != nil {
		o.onListen(ln.Addr().String())
	}

	// No fake MAC: HA identifies the device by it (SPEC §9.7). --mock uses the placeholder and
	// leaves the identity file alone.
	var resolver *macResolver
	mac, src := config.MockMAC, macPermanent
	if !o.mock || macHost != nil {
		host := sysinfo.Host{}
		if macHost != nil {
			host = *macHost
		}
		resolver = newMACResolver(host, filepath.Join(filepath.Dir(o.statePath), config.IdentityFileName))
		mac, src = resolver.resolve()
		announce(mac, src)
	}

	tr, board, err := openBackend(o.hwOptions)
	if err != nil {
		logx.Errorf("%v", err)
		return exitFailure
	}
	defer tr.Close()

	// Only the real daemon can reboot the host; --mock only logs the request (SPEC §8.8).
	var rb controller.Rebooter = reboot.File{Path: config.RebootRequestFile}
	if o.mock {
		rb = mockRebooter{}
	}
	var si sysinfo.Info = sysinfo.Host{}
	var wall func(time.Time) time.Time
	var mockCtl func(string) error
	if board != nil { // --mock: a simulated clock too (SPEC §13.3)
		clk := mock.NewClock(sysinfo.Host{}, o.mockFreshBoot, o.now)
		si, wall = clk, clk.Wall
		mockCtl = func(arg string) error {
			if handled, err := clk.Control(arg); handled {
				return err
			}
			return board.Scenario(arg)
		}
	}
	ctl, err := controller.New(controller.Options{
		Transport:    tr,
		SysInfo:      si,
		Wall:         wall,
		Now:          o.now,
		TickInterval: o.tick,
		StatePath:    o.statePath,
		Rebooter:     rb,
		OnStopping:   func() { _ = sdnotify.Stopping() }, // SPEC §8.7 step 1
	})
	if err != nil {
		logx.Errorf("%v", err)
		return exitFailure
	}

	srv := server.New(ctl, server.Identity{
		Name:         config.NodeName,
		FriendlyName: config.FriendlyName,
		MAC:          mac,
		Version:      version.Version,
		BuildTime:    version.BuildTime,
		Manufacturer: config.Manufacturer,
		Model:        config.Model,
	}, psk)
	clear(psk[:]) // best effort; Go cannot guarantee erasure (SPEC §5)

	// The servers outlive the Runner's shutdown sequence, so they stop only after duty 0 has
	// been sent and the state saved (SPEC §8.7 step 3).
	srvCtx, stopServers := context.WithCancel(context.Background())
	defer stopServers()
	var wg sync.WaitGroup
	wg.Go(func() { serveAPI(srvCtx, srv, ln, resolver, mac, src) })
	if o.sockPath != "" {
		copt := ctrl.Options{Path: o.sockPath, Controller: ctl, Version: version.Version, APISessions: srv.Sessions}
		if board != nil {
			copt.Mock = mockCtl
		}
		wg.Go(func() {
			if err := ctrl.Serve(srvCtx, copt); err != nil {
				logx.Errorf("%v", err)
			}
		})
	}

	firstTick := make(chan struct{}, 1)
	onTick := func() {
		_ = sdnotify.Watchdog() // every tick, even a failed one: it proves the loop is alive (SPEC §8.1)
		select {
		case firstTick <- struct{}{}:
		default:
		}
	}
	// Run recovers panics inside its loop itself, runs the shutdown sequence and returns
	// controller.ErrPanic. This recover is the backstop for a panic that escapes it.
	runDone := make(chan error, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				runDone <- &runnerPanic{value: r, stack: debug.Stack()}
			}
		}()
		runDone <- ctl.Run(ctx, onTick)
	}()

	var runErr error
	started := (<-chan struct{})(firstTick) // set to nil after the first tick; onTick keeps its own reference
loop:
	for {
		select {
		case <-started:
			_ = sdnotify.Ready()
			logx.Infof("EV-Zero daemon started (mode=%s, mock=%s)", ctl.Latest().Settings.Mode, yesNo(o.mock))
			started = nil // later ticks only feed the watchdog
		case runErr = <-runDone:
			break loop
		}
	}

	code := exitOK
	var rp *runnerPanic
	switch {
	case errors.As(runErr, &rp):
		logx.Errorf("%v\n%s", rp, rp.stack)
		logx.Infof("shutting down cleanly")
		_ = sdnotify.Stopping()
		emergencyStop(tr)
		code = exitFailure
	case runErr != nil:
		logx.Errorf("%v", runErr) // includes controller.ErrPanic; Run has already sent duty 0
		code = exitFailure
	}
	stopServers()
	wg.Wait()
	return code
}

// serveAPI runs the ESPHome API on ln until ctx is cancelled. With no MAC address yet (src is
// macNone), charge control is already running; the API refuses connections until r finds one,
// so Home Assistant retries quickly rather than hanging. While the MAC in use is a fallback, r
// watches for wlan0's permanent address and saves it for the next start.
func serveAPI(ctx context.Context, srv *server.Server, ln net.Listener, r *macResolver, mac string, src macSource) {
	if src == macNone {
		logx.Warnf("ESPHome API waits for a MAC address (wlan0 not up yet; charge control is running)")
		if mac, src = r.waitForMAC(ctx, ln, macRetry); src == macNone {
			ln.Close() // shut down before a MAC was found; Serve never ran
			return
		}
		announce(mac, src)
		if err := srv.SetMAC(mac); err != nil {
			logx.Errorf("ESPHome API: %v", err) // cannot happen: Serve has not run
		}
	}
	var watchDone chan struct{}
	if r != nil && src != macPermanent {
		watchDone = make(chan struct{})
		go func() {
			defer close(watchDone)
			r.watch(ctx, mac, macWatch)
		}()
	}
	if err := srv.Serve(ctx, ln); err != nil && ctx.Err() == nil {
		logx.Errorf("ESPHome API: %v", err)
	}
	if watchDone != nil {
		<-watchDone // returns once ctx is cancelled, if not before
	}
}

// emergencyStop sends duty 0 after a Runner panic, when the Runner cannot (SPEC §8.7 step 4).
// The state cannot be saved here: the Runner owns it.
func emergencyStop(tr backend.Transport) {
	ctx, cancel := context.WithTimeout(context.Background(), config.StopChargeTimeout)
	defer cancel()
	if err := controller.StopCharge(ctx, tr); err != nil {
		logx.Errorf("WARNING: could not confirm duty 0 on shutdown: %v", err)
		return
	}
	logx.Infof("charge stopped (board confirmed duty 0)")
}

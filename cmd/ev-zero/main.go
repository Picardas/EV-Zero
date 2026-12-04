// SPDX-License-Identifier: MIT

// Command ev-zero is the EV-Zero daemon and CLI for the EO Mini Pro 2 (SPEC §4).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Picardas/ev-zero/internal/backend/hw"
	"github.com/Picardas/ev-zero/internal/config"
	"github.com/Picardas/ev-zero/internal/version"
)

// Exit codes (SPEC §4).
const (
	exitOK      = 0
	exitFailure = 1
	exitUsage   = 2
)

const usageText = `EV-Zero %s: unofficial, local-only controller for the EO Mini Pro 2 (ESPHome native API)
Usage:
  ev-zero daemon   [--mock [--mock-fresh-boot]] [--port N] [--key PATH] [--state PATH] [--sock PATH]
                   [--spi DEV] [--gpio CHIP] [--pin N] [-v]
  ev-zero status | off | on | timer | smart | reset    [--sock PATH]
  ev-zero t1|t2 on|off [HH:MM HH:MM]                   [--sock PATH]
  ev-zero delay on|off                                 [--sock PATH]
  ev-zero boost on|off                                 [--sock PATH]
  ev-zero dispatch clear | START/END [START/END ...]   [--sock PATH]   (RFC 3339 times, SPEC §10)
  ev-zero confirm START [START ...]                    [--sock PATH]   (RFC 3339 half-hours, SPEC §10)
  ev-zero mock <scenario>                              [--sock PATH]   (daemon run with --mock)
  ev-zero probe        [--mock] [--count N] [-v] [--spi DEV] [--gpio CHIP] [--pin N]
  ev-zero stop-charge  [--spi DEV] [--gpio CHIP] [--pin N]
  ev-zero keygen
  ev-zero version
Defaults: --port 6053, --key /etc/ev-zero/noise.key ($CREDENTIALS_DIRECTORY/noise_key first),
  --state /var/lib/ev-zero/state, --sock /run/ev-zero/ctrl.sock (empty disables),
  --spi /dev/spidev0.0, --gpio /dev/gpiochip0, --pin 16
`

// clientCommands are relayed verbatim to the control socket (SPEC §10).
var clientCommands = map[string]bool{
	"status": true, "off": true, "on": true, "timer": true, "reset": true,
	"t1": true, "t2": true, "delay": true, "mock": true, "smart": true, "boost": true, "dispatch": true, "confirm": true,
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

// usageError is reported with the usage text and exit code 2.
type usageError struct{ msg string }

func (e *usageError) Error() string { return e.msg }

func usagef(format string, a ...any) error { return &usageError{fmt.Sprintf(format, a...)} }

// run dispatches one command and returns the process exit code.
func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintf(stderr, usageText, version.Version)
		return exitUsage
	}
	cmd, rest := args[0], args[1:]
	var err error
	switch {
	case cmd == "-h" || cmd == "--help" || cmd == "help":
		fmt.Fprintf(stdout, usageText, version.Version)
		return exitOK
	case cmd == "daemon":
		var o daemonOptions
		if o, err = parseDaemon(rest); err == nil {
			return runDaemon(ctx, o)
		}
	case clientCommands[cmd]:
		var sock string
		var words []string
		if sock, words, err = parseClient(rest); err == nil {
			line := strings.Join(append([]string{cmd}, words...), " ")
			if len(line) < config.CtrlMaxRequest {
				return runClient(sock, line, stdout, stderr)
			}
			err = usagef("request too long (%d bytes, at most 254)", len(line))
		}
	case cmd == "probe" || cmd == "stop-charge":
		var o hwOptions
		if o, err = parseHW(cmd, rest); err == nil {
			if cmd == "probe" {
				return runProbe(ctx, o, stdout, stderr)
			}
			return runStopCharge(o, stderr)
		}
	case cmd == "keygen":
		if err = noArgs(rest); err == nil {
			return runKeygen(stdout, stderr)
		}
	case cmd == "version":
		if err = noArgs(rest); err == nil {
			fmt.Fprintf(stdout, "ev-zero %s (built %s)\n", version.Version, version.BuildTime)
			return exitOK
		}
	default:
		err = usagef("unknown command %q", cmd)
	}
	if errors.Is(err, flag.ErrHelp) {
		fmt.Fprintf(stdout, usageText, version.Version)
		return exitOK
	}
	fmt.Fprintf(stderr, "ev-zero: %v\n", err)
	var ue *usageError
	if errors.As(err, &ue) || isFlagError(err) {
		fmt.Fprintf(stderr, usageText, version.Version)
		return exitUsage
	}
	return exitFailure
}

// flagError marks errors from the flag package, which are usage errors.
type flagError struct{ err error }

func (e *flagError) Error() string { return e.err.Error() }
func (e *flagError) Unwrap() error { return e.err }

func isFlagError(err error) bool {
	var fe *flagError
	return errors.As(err, &fe)
}

func newFlags(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard) // run prints the error and our own usage text
	return fs
}

// parseInterleaved parses flags that may appear before, between or after positional words,
// e.g. "t1 on 00:30 05:30 --sock PATH".
func parseInterleaved(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil, err
			}
			return nil, &flagError{err}
		}
		args = fs.Args()
		if len(args) == 0 {
			return pos, nil
		}
		pos = append(pos, args[0])
		args = args[1:]
	}
}

func noArgs(args []string) error {
	if len(args) > 0 {
		return usagef("unexpected argument %q", args[0])
	}
	return nil
}

type hwOptions struct {
	mock    bool
	count   int  // probe --count: number of duty-0 polls for the link-quality report
	verbose bool // probe -v: print per-attempt RS-485 failures (DBG)
	hw      hw.Options
}

// addHWFlags registers --spi, --gpio and --pin (and --mock if withMock).
func addHWFlags(fs *flag.FlagSet, o *hwOptions, withMock bool) {
	if withMock {
		fs.BoolVar(&o.mock, "mock", false, "")
	}
	fs.StringVar(&o.hw.SPIDev, "spi", config.DefaultSPIDev, "")
	fs.StringVar(&o.hw.GPIOChip, "gpio", config.DefaultGPIOChip, "")
	fs.IntVar(&o.hw.Pin, "pin", config.DefaultResetPin, "")
}

func checkHW(o hwOptions) error {
	if o.mock {
		return nil
	}
	if err := hw.CheckDevices(o.hw); err != nil {
		return usagef("%v", err)
	}
	return nil
}

func parseHW(cmd string, args []string) (hwOptions, error) {
	var o hwOptions
	fs := newFlags(cmd)
	addHWFlags(fs, &o, cmd == "probe")
	if cmd == "probe" {
		fs.IntVar(&o.count, "count", 1, "")
		fs.BoolVar(&o.verbose, "v", false, "")
	}
	pos, err := parseInterleaved(fs, args)
	if err == nil {
		err = noArgs(pos)
	}
	if err == nil {
		err = checkHW(o)
	}
	return o, err
}

type daemonOptions struct {
	hwOptions
	port      int
	listen    string // TCP4 listen address; tests use 127.0.0.1:0
	keyPath   string
	statePath string
	sockPath  string
	verbose   bool
	onListen  func(addr string) // test hook: called with the API listener's address

	mockFreshBoot bool // --mock-fresh-boot: the simulated clock starts as after a boot (SPEC §13.3)

	// Test hooks, never set from the command line: the clock and tick interval of the Runner
	// (controller.Options.Now, TickInterval) and of the mock clock. nil and 0: time.Now, config.Tick.
	now  func() time.Time
	tick time.Duration
}

func parseDaemon(args []string) (daemonOptions, error) {
	var o daemonOptions
	fs := newFlags("daemon")
	addHWFlags(fs, &o.hwOptions, true)
	port := fs.String("port", strconv.Itoa(config.DefaultPort), "")
	fs.StringVar(&o.keyPath, "key", config.DefaultKeyPath, "")
	fs.StringVar(&o.statePath, "state", config.DefaultStatePath, "")
	fs.StringVar(&o.sockPath, "sock", config.DefaultSockPath, "")
	fs.BoolVar(&o.verbose, "v", false, "")
	fs.BoolVar(&o.mockFreshBoot, "mock-fresh-boot", false, "")
	pos, err := parseInterleaved(fs, args)
	if err != nil {
		return o, err
	}
	if err := noArgs(pos); err != nil {
		return o, err
	}
	if o.mockFreshBoot && !o.mock {
		return o, usagef("--mock-fresh-boot needs --mock")
	}
	p, err := strconv.Atoi(*port)
	if err != nil || p < 1 || p > 65535 {
		return o, usagef("invalid --port")
	}
	o.port = p
	o.listen = fmt.Sprintf("0.0.0.0:%d", p)
	if o.statePath == "" {
		return o, usagef("--state must not be empty")
	}
	return o, checkHW(o.hwOptions)
}

func parseClient(args []string) (sock string, words []string, err error) {
	fs := newFlags("client")
	fs.StringVar(&sock, "sock", config.DefaultSockPath, "")
	words, err = parseInterleaved(fs, args)
	if err == nil && sock == "" {
		err = usagef("--sock must not be empty")
	}
	return sock, words, err
}

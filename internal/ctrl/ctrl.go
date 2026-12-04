// SPDX-License-Identifier: MIT

// Package ctrl implements the local control socket and its CLI client (SPEC §10).
package ctrl

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Picardas/ev-zero/internal/config"
	"github.com/Picardas/ev-zero/internal/logx"
	"github.com/Picardas/ev-zero/internal/model"
)

// Options configures the control socket server.
type Options struct {
	Path        string
	Controller  model.Controller
	Version     string
	APISessions func() int             // may be nil
	Mock        func(arg string) error // non-nil only with --mock: handles "mock <scenario>"
}

// Fixed replies (SPEC §10).
const (
	replyUnknown     = "ERR unknown command (try: status, off, on, timer, reset, t1, t2)"
	replyTimerUsage  = "ERR usage: t1|t2 on|off [HH:MM HH:MM]"
	replyInvalidTime = "ERR invalid HH:MM"
	replyTimerOK     = "OK timer updated"
	replyResetOK     = "OK bridge reset"
	replyResetFailed = "ERR bridge reset failed"
	replyMockUsage   = "ERR usage: mock plug|unplug|charge|full|fault|clear|offline|online|sync|unsync|clock=<time>|clock=real"
	errReplyPrefix   = "ERR"

	replyBoostUsage    = "ERR usage: boost on|off"
	replyDispatchUsage = "ERR usage: dispatch clear | dispatch START/END [START/END ...]"
	replyDispatchLong  = "ERR dispatch request too long (at most 254 bytes: 5 windows)"
	replyConfirmUsage  = "ERR usage: confirm START [START ...]"
	replyConfirmLong   = "ERR confirm request too long (at most 254 bytes)"
	unknownCmdLogSize  = 32
)

// Serve listens on opt.Path until ctx is cancelled, then removes the socket.
func Serve(ctx context.Context, opt Options) error {
	if opt.Controller == nil {
		return errors.New("ctrl: no controller")
	}
	// A stale socket from a killed daemon would make bind fail.
	if err := os.Remove(opt.Path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("ctrl: remove stale %s: %w", opt.Path, err)
	}
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: opt.Path, Net: "unix"})
	if err != nil {
		return fmt.Errorf("ctrl: listen %s: %w", opt.Path, err)
	}
	defer os.Remove(opt.Path)
	// The runtime directory is 0750 and the unit's UMask is 0077; the group needs rw on the
	// socket itself so that "sudo -u ev-zero ev-zero status" and group members can connect.
	if err := os.Chmod(opt.Path, config.CtrlSocketMode); err != nil {
		ln.Close()
		return fmt.Errorf("ctrl: chmod %s: %w", opt.Path, err)
	}

	var wg sync.WaitGroup
	stop := context.AfterFunc(ctx, func() { ln.Close() })
	defer stop()
	for {
		c, err := ln.AcceptUnix()
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			ln.Close()
			wg.Wait()
			return fmt.Errorf("ctrl: accept: %w", err)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			handleConn(ctx, opt, c)
		}()
	}
	wg.Wait()
	return nil
}

// handleConn serves one request: read at most 255 bytes, strip CR/LF, reply once, close.
func handleConn(ctx context.Context, opt Options, c net.Conn) {
	defer c.Close()
	_ = c.SetReadDeadline(time.Now().Add(config.CtrlTimeout))
	line, err := readRequest(c)
	if err != nil {
		logx.Debugf("ctrl: read request: %v", err)
		return
	}
	reply := Handle(ctx, opt, line)
	if !strings.HasSuffix(reply, "\n") {
		reply += "\n"
	}
	_ = c.SetWriteDeadline(time.Now().Add(config.CtrlTimeout))
	if _, err := io.WriteString(c, reply); err != nil {
		logx.Debugf("ctrl: write reply: %v", err)
	}
}

// readRequest reads up to the first LF, EOF or config.CtrlMaxRequest bytes.
func readRequest(r io.Reader) (string, error) {
	buf := make([]byte, config.CtrlMaxRequest)
	n := 0
	for n < len(buf) {
		m, err := r.Read(buf[n:])
		n += m
		if i := bytes.IndexByte(buf[:n], '\n'); i >= 0 {
			n = i
			break
		}
		if err != nil {
			if errors.Is(err, io.EOF) && n > 0 {
				break
			}
			return "", err
		}
	}
	return strings.TrimRight(string(buf[:n]), "\r\n"), nil
}

// Handle returns the reply (without the trailing newline) for one request line. Commands match
// exactly and case-sensitively (SPEC §10).
func Handle(ctx context.Context, opt Options, line string) string {
	switch line {
	case "status":
		var n int
		if opt.APISessions != nil {
			n = opt.APISessions()
		}
		return Status(opt.Controller.Latest(), opt.Version, n)
	case "off", "on", "timer", "smart":
		m := map[string]model.Mode{"off": model.ModeOff, "on": model.ModeOn, "timer": model.ModeTimer, "smart": model.ModeSmart}[line]
		if err := do(ctx, opt, model.SetMode{Mode: m}); err != nil {
			return errReply(err)
		}
		return "OK mode=" + m.String()
	case "reset":
		if err := do(ctx, opt, model.ResetBridge{}); err != nil {
			logx.Debugf("ctrl: reset: %v", err)
			return replyResetFailed
		}
		return replyResetOK
	case "boost on", "boost off":
		if err := do(ctx, opt, model.SetBoost{On: line == "boost on"}); err != nil {
			return errReply(err)
		}
		return "OK " + line
	case "delay on", "delay off":
		on := line == "delay on"
		if err := do(ctx, opt, model.SetRandomStartDelay{On: on}); err != nil {
			return errReply(err)
		}
		if on {
			return "OK start delay on"
		}
		return "OK start delay off"
	}
	if idx, rest, ok := timerPrefix(line); ok {
		return handleTimer(ctx, opt, idx, rest)
	}
	if line == "boost" || strings.HasPrefix(line, "boost ") {
		return replyBoostUsage
	}
	if line == "dispatch" || strings.HasPrefix(line, "dispatch ") {
		// readRequest reads at most CtrlMaxRequest bytes, so a line that fills the buffer may have
		// been cut off. For a dispatch list that would silently drop windows: refuse it (SPEC §10).
		if len(line) >= config.CtrlMaxRequest {
			return replyDispatchLong
		}
		return handleDispatch(ctx, opt, strings.Fields(line)[1:])
	}
	if line == "confirm" || strings.HasPrefix(line, "confirm ") {
		if len(line) >= config.CtrlMaxRequest {
			return replyConfirmLong
		}
		return handleConfirm(ctx, opt, strings.Fields(line)[1:])
	}
	if arg, ok := strings.CutPrefix(line, "mock "); ok && opt.Mock != nil {
		if strings.ContainsAny(arg, " \t") || arg == "" {
			return replyMockUsage
		}
		if err := opt.Mock(arg); err != nil {
			return errReply(err)
		}
		return "OK mock " + arg
	}
	logx.Debugf("ctrl: unknown command %q", truncate(line, unknownCmdLogSize))
	return replyUnknown
}

func timerPrefix(line string) (idx int, rest string, ok bool) {
	for i, p := range []string{"t1 ", "t2 "} {
		if r, found := strings.CutPrefix(line, p); found {
			return i, r, true
		}
	}
	return 0, "", false
}

// handleTimer serves "t1|t2 on|off" and "t1|t2 on HH:MM HH:MM".
func handleTimer(ctx context.Context, opt Options, idx int, rest string) string {
	f := strings.Fields(rest)
	var cmd model.Command
	switch {
	case len(f) == 1 && (f[0] == "on" || f[0] == "off"):
		cmd = model.SetTimerEnabled{Index: idx, Enabled: f[0] == "on"}
	case len(f) == 3 && f[0] == "on":
		start, ok1 := ParseHHMM(f[1])
		end, ok2 := ParseHHMM(f[2])
		if !ok1 || !ok2 {
			return replyInvalidTime
		}
		cmd = model.SetTimerWindow{Index: idx, Start: start, End: end}
	default:
		return replyTimerUsage
	}
	if err := do(ctx, opt, cmd); err != nil {
		return errReply(err)
	}
	return replyTimerOK
}

// handleDispatch serves "dispatch clear" and "dispatch START/END [START/END ...]" (SPEC §10).
func handleDispatch(ctx context.Context, opt Options, words []string) string {
	if len(words) == 0 {
		return replyDispatchUsage
	}
	if len(words) == 1 && words[0] == "clear" {
		if err := do(ctx, opt, model.SetDispatches{}); err != nil {
			return errReply(err)
		}
		return "OK dispatches cleared"
	}
	ws := make([]model.Window, 0, len(words))
	for _, w := range words {
		win, err := model.ParseWindow(w)
		if err != nil {
			return replyDispatchUsage
		}
		ws = append(ws, win)
	}
	l, err := model.NewDispatchList(ws)
	if err != nil {
		logx.Warnf("dispatch list rejected: %v (the list held is kept)", err)
		return "ERR invalid dispatch list: " + err.Error()
	}
	if err := do(ctx, opt, model.SetDispatches{List: l}); err != nil {
		return errReply(err)
	}
	return fmt.Sprintf("OK dispatches set (%d held)", opt.Controller.Latest().Settings.Dispatches.N)
}

// handleConfirm serves "confirm START [START ...]" (SPEC §10).
func handleConfirm(ctx context.Context, opt Options, words []string) string {
	if len(words) == 0 {
		return replyConfirmUsage
	}
	if len(words) > config.MaxConfirmBlocks {
		return fmt.Sprintf("ERR too many blocks (at most %d)", config.MaxConfirmBlocks)
	}
	starts := make([]int64, 0, len(words))
	for _, w := range words {
		u, err := model.ParseHalfHour(w)
		if err != nil {
			return fmt.Sprintf("ERR bad half-hour %q: %v", truncate(w, unknownCmdLogSize), err)
		}
		starts = append(starts, u)
	}
	slices.Sort(starts)
	starts = slices.Compact(starts)
	if err := do(ctx, opt, model.ConfirmBlocks{Starts: starts}); err != nil {
		return errReply(err)
	}
	return fmt.Sprintf("OK confirmed (%d unconfirmed remaining)", opt.Controller.Latest().UnconfirmedBlocks)
}

// ParseHHMM parses H:M with 1–2 digits each, hour < 24 and minute < 60, and returns minutes
// since midnight. "7:5" is 07:05; trailing characters are rejected.
func ParseHHMM(s string) (uint16, bool) {
	h, m, ok := strings.Cut(s, ":")
	if !ok {
		return 0, false
	}
	hv, ok1 := smallUint(h)
	mv, ok2 := smallUint(m)
	if !ok1 || !ok2 || hv >= 24 || mv >= 60 {
		return 0, false
	}
	return uint16(hv*60 + mv), true
}

func smallUint(s string) (int, bool) {
	if len(s) < 1 || len(s) > 2 {
		return 0, false
	}
	v := 0
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
		v = v*10 + int(s[i]-'0')
	}
	return v, true
}

func do(ctx context.Context, opt Options, cmd model.Command) error {
	ctx, cancel := context.WithTimeout(ctx, config.CtrlCommandWait)
	defer cancel()
	return opt.Controller.Do(ctx, cmd)
}

// errReply renders an unexpected command failure on one line.
func errReply(err error) string {
	return errReplyPrefix + " " + strings.ReplaceAll(err.Error(), "\n", " ")
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n] + "..."
	}
	return s
}

// Request sends one request line to the daemon at path and returns the reply text.
// isErr reports whether the reply begins with "ERR".
func Request(path, line string) (reply string, isErr bool, err error) {
	c, err := net.DialTimeout("unix", path, config.CtrlTimeout)
	if err != nil {
		return "", false, err
	}
	defer c.Close()
	// The daemon may wait for the Runner before replying, so allow for that on the read side.
	_ = c.SetDeadline(time.Now().Add(config.CtrlCommandWait + config.CtrlTimeout))
	if _, err := io.WriteString(c, line+"\n"); err != nil {
		return "", false, err
	}
	b, err := io.ReadAll(io.LimitReader(c, 64<<10))
	if err != nil {
		return "", false, err
	}
	reply = string(b)
	return reply, strings.HasPrefix(reply, errReplyPrefix), nil
}

// SPDX-License-Identifier: MIT

// Package logx is EV-Zero's levelled logger (SPEC §11). Lines go to stderr as
// "ev-zero[LVL]: message" and are also handed to an optional Sink (the ESPHome log forwarder).
package logx

import (
	"fmt"
	"io"
	"os"
	"runtime"
	"sync"
	"time"
)

// Level is a log severity. Lower is more severe, matching ESPHome's ordering.
type Level int

// Levels, most severe first.
const (
	Error Level = iota
	Warn
	Info
	Debug
)

var levelTags = [...]string{"ERR", "WRN", "INF", "DBG"}

// String returns the three-letter tag used in log lines.
func (l Level) String() string {
	if l < Error || l > Debug {
		return "???"
	}
	return levelTags[l]
}

// Sink receives every emitted line. It must not block and must not log.
type Sink func(level Level, at time.Time, msg string)

var (
	mu        sync.Mutex
	out       io.Writer = os.Stderr
	threshold           = Info
	sink      Sink
	now       = time.Now
	limited   = map[string]*limitState{}
)

type limitState struct {
	last       time.Time
	suppressed int
}

// RateLimit is the minimum interval between identical rate-limited lines from one call site.
const RateLimit = 10 * time.Second

// SetLevel sets the most verbose level written to stderr.
func SetLevel(l Level) { mu.Lock(); threshold = l; mu.Unlock() }

// SetOutput redirects stderr output, for tests.
func SetOutput(w io.Writer) { mu.Lock(); out = w; mu.Unlock() }

// SetSink installs the forwarding sink (nil removes it). The sink sees all levels, including Debug.
func SetSink(s Sink) { mu.Lock(); sink = s; mu.Unlock() }

func emit(l Level, msg string) {
	mu.Lock()
	t := now()
	if l <= threshold {
		fmt.Fprintf(out, "ev-zero[%s]: %s\n", l, msg)
	}
	s := sink
	mu.Unlock()
	if s != nil {
		s(l, t, msg)
	}
}

// Errorf logs at Error level.
func Errorf(format string, a ...any) { emit(Error, fmt.Sprintf(format, a...)) }

// Warnf logs at Warn level.
func Warnf(format string, a ...any) { emit(Warn, fmt.Sprintf(format, a...)) }

// Infof logs at Info level.
func Infof(format string, a ...any) { emit(Info, fmt.Sprintf(format, a...)) }

// Debugf logs at Debug level.
func Debugf(format string, a ...any) { emit(Debug, fmt.Sprintf(format, a...)) }

// Limitedf logs like the level's plain function, but at most once per RateLimit per call site.
// Suppressed repeats are counted and reported as "(N suppressed)" on the next emitted line.
func Limitedf(l Level, format string, a ...any) {
	_, file, line, _ := runtime.Caller(1)
	key := fmt.Sprintf("%s:%d", file, line)
	mu.Lock()
	st := limited[key]
	if st == nil {
		st = &limitState{}
		limited[key] = st
	}
	t := now()
	if !st.last.IsZero() && t.Sub(st.last) < RateLimit {
		st.suppressed++
		mu.Unlock()
		return
	}
	n := st.suppressed
	st.last, st.suppressed = t, 0
	mu.Unlock()
	msg := fmt.Sprintf(format, a...)
	if n > 0 {
		msg = fmt.Sprintf("%s (%d suppressed)", msg, n)
	}
	emit(l, msg)
}

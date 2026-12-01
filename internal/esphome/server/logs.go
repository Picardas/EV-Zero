// SPDX-License-Identifier: MIT

package server

import (
	"fmt"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/Picardas/ev-zero/internal/config"
	"github.com/Picardas/ev-zero/internal/esphome/apipb"
	"github.com/Picardas/ev-zero/internal/logx"
)

// esphomeLevel maps a logx level to ESPHome's LogLevel.
func esphomeLevel(l logx.Level) apipb.LogLevel {
	switch l {
	case logx.Error:
		return apipb.LogLevel_LOG_LEVEL_ERROR
	case logx.Warn:
		return apipb.LogLevel_LOG_LEVEL_WARN
	case logx.Info:
		return apipb.LogLevel_LOG_LEVEL_INFO
	default:
		return apipb.LogLevel_LOG_LEVEL_DEBUG
	}
}

type logLine struct {
	at    time.Time
	level apipb.LogLevel
	msg   string
}

// logBuffer is the missed-line buffer of SPEC §11.1: lines logged while no session is
// subscribed to logs, capped at config.LogReplayLines and config.LogReplayBytes, oldest dropped.
type logBuffer struct {
	lines   []logLine
	bytes   int
	dropped int
}

func (b *logBuffer) add(l logLine) {
	b.lines = append(b.lines, l)
	b.bytes += len(l.msg)
	for len(b.lines) > config.LogReplayLines || b.bytes > config.LogReplayBytes {
		b.bytes -= len(b.lines[0].msg)
		b.lines[0] = logLine{}
		b.lines = b.lines[1:]
		b.dropped++
	}
}

// drain returns the replay messages for a subscriber at level max, oldest first and preceded by
// the drop summary, and empties the buffer.
func (b *logBuffer) drain(max apipb.LogLevel) []proto.Message {
	var out []proto.Message
	if b.dropped > 0 {
		out = append(out, &apipb.SubscribeLogsResponse{
			Level:   apipb.LogLevel_LOG_LEVEL_WARN,
			Message: fmt.Appendf(nil, "[replayed] %d older lines dropped", b.dropped),
		})
	}
	for _, l := range b.lines {
		if l.level <= max {
			out = append(out, &apipb.SubscribeLogsResponse{
				Level:   l.level,
				Message: fmt.Appendf(nil, "[replayed %s] %s", l.at.Local().Format("15:04:05"), l.msg),
			})
		}
	}
	*b = logBuffer{}
	return out
}

// logSink is installed as the logx sink. It must not block and must not log.
func (s *Server) logSink(l logx.Level, at time.Time, msg string) {
	if len(msg) > config.LogLineMax {
		msg = msg[:config.LogLineMax]
	}
	lvl := esphomeLevel(l)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.logSubs == 0 {
		// Only events are kept: in normal operation the sink also sees per-tick DBG lines,
		// which would push the interesting ones out of the buffer within minutes.
		if l <= logx.Info {
			s.missed.add(logLine{at: at, level: lvl, msg: msg})
		}
		return
	}
	var body []byte
	for c := range s.conns {
		if c.logLevel == 0 || lvl > c.logLevel {
			continue
		}
		if body == nil {
			body, _ = proto.Marshal(&apipb.SubscribeLogsResponse{Level: lvl, Message: []byte(msg)})
		}
		c.enqueue(batch{msgs: []outMsg{{typ: logsResponseID, body: body}}})
	}
}

var logsResponseID = apipb.ID(&apipb.SubscribeLogsResponse{})

// subscribeLogs starts forwarding lines at or below level to c. The first subscription after a
// gap replays and clears the missed-line buffer; it runs under s.mu, so no line is lost or
// duplicated between the replay and the live stream (SPEC §11.1).
func (s *Server) subscribeLogs(c *session, level apipb.LogLevel) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if level == apipb.LogLevel_LOG_LEVEL_NONE {
		if c.logLevel != 0 {
			s.logSubs--
		}
		c.logLevel = 0
		return
	}
	if c.logLevel == 0 {
		s.logSubs++
	}
	c.logLevel = level
	if replay := s.missed.drain(level); len(replay) > 0 {
		c.send(replay...)
	}
}

// SPDX-License-Identifier: MIT

// Package noise implements ESPHome's Noise framing (SPEC §9.1, §9.3) as a responder, on top of
// github.com/flynn/noise: the outer frame, the plaintext probe reply, the server hello, the
// Noise_NNpsk0_25519_ChaChaPoly_SHA256 handshake with its exact reject frames, and the
// encrypted transport with its inner "type | len | protobuf" plaintext.
package noise

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	"github.com/Picardas/ev-zero/internal/config"
)

// Frame preambles (SPEC §9.1).
const (
	PreambleNoise     = 0x01
	PreamblePlaintext = 0x00
	HeaderLen         = 3
)

// ErrPlaintext reports that the connection's first byte was 0x00: a plaintext API client.
var ErrPlaintext = errors.New("plaintext probe")

// FrameError reports a frame with a bad preamble or an oversize length (SPEC §9.1).
type FrameError struct {
	Preamble byte
	Len      int
}

func (e *FrameError) Error() string {
	return fmt.Sprintf("invalid client frame (preamble=0x%02X len=%d)", e.Preamble, e.Len)
}

// FrameReader reads "0x01 | len BE16 | payload" frames from a stream. It keeps partial input
// across errors, so a read deadline that fires mid-frame loses nothing and Next can be retried.
type FrameReader struct {
	r     io.Reader
	buf   []byte
	n     int  // bytes buffered
	first bool // no byte has been consumed yet: a 0x00 here is a plaintext probe
}

// NewFrameReader returns a reader for frames whose payload is at most config.MaxFramePayload.
func NewFrameReader(r io.Reader) *FrameReader {
	return &FrameReader{r: r, buf: make([]byte, HeaderLen+config.MaxFramePayload), first: true}
}

// Next returns the next frame's payload, valid until the following call. It returns
// ErrPlaintext if the stream starts with 0x00, *FrameError for a bad header, or the
// underlying read error (io.EOF, a timeout); after a timeout, Next may be called again.
func (f *FrameReader) Next() ([]byte, error) {
	if err := f.fill(1); err != nil {
		return nil, err
	}
	if f.first && f.buf[0] == PreamblePlaintext {
		return nil, ErrPlaintext
	}
	if err := f.fill(HeaderLen); err != nil {
		return nil, err
	}
	n := int(binary.BigEndian.Uint16(f.buf[1:3]))
	if f.buf[0] != PreambleNoise || n > config.MaxFramePayload {
		return nil, &FrameError{Preamble: f.buf[0], Len: n}
	}
	if err := f.fill(HeaderLen + n); err != nil {
		return nil, err
	}
	f.first = false
	f.n = 0 // the caller reads the payload before the next fill overwrites it
	return f.buf[HeaderLen : HeaderLen+n], nil
}

func (f *FrameReader) fill(want int) error {
	for f.n < want {
		m, err := f.r.Read(f.buf[f.n:want])
		f.n += m
		if f.n >= want {
			return nil
		}
		if err != nil {
			if errors.Is(err, io.EOF) && f.n > 0 {
				return io.ErrUnexpectedEOF
			}
			return err
		}
	}
	return nil
}

// AppendFrame appends the frame "0x01 | len BE16 | payload" to dst. The payload must fit in 16 bits.
func AppendFrame(dst, payload []byte) []byte {
	dst = append(dst, PreambleNoise, byte(len(payload)>>8), byte(len(payload)))
	return append(dst, payload...)
}

// PlaintextProbeReply returns the exact bytes sent to a plaintext client:
// 01 00 14 01 "Encryption required" (SPEC §9.1).
func PlaintextProbeReply() []byte {
	return AppendFrame(nil, append([]byte{0x01}, config.ErrEncryptionReq...))
}

// RejectFrame returns the frame "0x01 | len | 0x01 text" used to refuse a handshake (SPEC §9.3).
func RejectFrame(text string) []byte {
	return AppendFrame(nil, append([]byte{0x01}, text...))
}

// ServerHello returns the server-hello frame: 01 name 00 mac(12 lowercase hex) 00 (SPEC §9.3).
// mac may be given with or without colons.
func ServerHello(name, mac string) []byte {
	p := make([]byte, 0, 1+len(name)+1+12+1)
	p = append(p, 0x01)
	p = append(p, name...)
	p = append(p, 0)
	for i := 0; i < len(mac); i++ {
		c := mac[i]
		switch {
		case c == ':' || c == '-':
			continue
		case c >= 'A' && c <= 'F':
			c += 'a' - 'A'
		}
		p = append(p, c)
	}
	p = append(p, 0)
	return AppendFrame(nil, p)
}

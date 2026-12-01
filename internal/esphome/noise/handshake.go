// SPDX-License-Identifier: MIT

package noise

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	fnoise "github.com/flynn/noise"

	"github.com/Picardas/ev-zero/internal/config"
)

// Msg1Len is the exact client handshake payload length: 00 | e(32) | tag(16) (SPEC §9.3).
const Msg1Len = 1 + 32 + 16

// MaxMessage is the largest protobuf body Seal accepts: the frame and inner length fields are
// 16-bit, and the ciphertext adds a 4-byte inner header and a 16-byte tag.
const MaxMessage = 0xFFFF - 4 - 16

// Handshake errors. Their text is the exact reject text sent to the client (SPEC §9.3).
var (
	//lint:ignore ST1005 the text is the wire protocol's reject message and must match exactly.
	ErrHandshakeMAC = errors.New(config.ErrHandshakeMAC)
	//lint:ignore ST1005 the text is the wire protocol's reject message and must match exactly.
	ErrInvalidHandshake = errors.New(config.ErrInvalidHandshake)
)

// ErrDecrypt reports a transport frame that failed to decrypt or whose inner length is wrong.
var ErrDecrypt = errors.New("noise frame decrypt/length failure")

var suite = fnoise.NewCipherSuite(fnoise.DH25519, fnoise.CipherChaChaPoly, fnoise.HashSHA256)

// Responder runs the server side of one handshake.
type Responder struct {
	hs   *fnoise.HandshakeState
	done bool
}

// NewResponder prepares a Noise_NNpsk0_25519_ChaChaPoly_SHA256 responder with the ESPHome
// prologue. rng supplies the ephemeral key; nil means crypto/rand (tests inject a fixed one).
func NewResponder(psk []byte, rng io.Reader) (*Responder, error) {
	if len(psk) != 32 {
		return nil, errors.New("noise: PSK must be 32 bytes")
	}
	hs, err := fnoise.NewHandshakeState(fnoise.Config{
		CipherSuite:           suite,
		Random:                rng,
		Pattern:               fnoise.HandshakeNN,
		Initiator:             false,
		Prologue:              []byte(config.NoisePrologue),
		PresharedKey:          psk,
		PresharedKeyPlacement: 0,
	})
	if err != nil {
		return nil, fmt.Errorf("noise: %w", err)
	}
	return &Responder{hs: hs}, nil
}

// Respond processes the client's handshake frame payload. On success it returns the msg2 frame
// to send and the established Transport. On failure it returns the reject frame to send and
// ErrHandshakeMAC or ErrInvalidHandshake; the caller sends it and closes. A Responder is
// single-use.
func (r *Responder) Respond(payload []byte) (reply []byte, t *Transport, err error) {
	if r.done {
		return RejectFrame(config.ErrInvalidHandshake), nil, ErrInvalidHandshake
	}
	r.done = true
	if len(payload) != Msg1Len || payload[0] != 0x00 {
		return RejectFrame(config.ErrInvalidHandshake), nil, ErrInvalidHandshake
	}
	// The psk0 token makes the tag over the empty payload depend on the PSK, so a wrong key
	// fails here, before any DH.
	if _, _, _, err := r.hs.ReadMessage(nil, payload[1:]); err != nil {
		return RejectFrame(config.ErrHandshakeMAC), nil, ErrHandshakeMAC
	}
	msg2, cs1, cs2, err := r.hs.WriteMessage([]byte{0x00}, nil)
	if err != nil || cs1 == nil || cs2 == nil {
		// A low-order client ephemeral makes the DH fail. That is not a key mismatch, so it
		// must not trigger HA's re-authentication.
		return RejectFrame(config.ErrInvalidHandshake), nil, ErrInvalidHandshake
	}
	// Split: the first CipherState is initiator-to-responder.
	return AppendFrame(nil, msg2), &Transport{rx: cs1, tx: cs2}, nil
}

// Transport encrypts and decrypts established-session frames. Seal and Open may be used from
// different goroutines, but each of them from one goroutine at a time.
type Transport struct {
	tx, rx *fnoise.CipherState
	sbuf   []byte
	obuf   []byte
}

// Seal returns the complete frame carrying message type typ with protobuf body msg. The returned
// slice is reused by the next Seal call.
func (t *Transport) Seal(typ uint16, msg []byte) ([]byte, error) {
	if len(msg) > MaxMessage {
		return nil, fmt.Errorf("noise: message type %d too large (%d bytes)", typ, len(msg))
	}
	pt := make([]byte, 4, 4+len(msg))
	binary.BigEndian.PutUint16(pt[0:2], typ)
	binary.BigEndian.PutUint16(pt[2:4], uint16(len(msg)))
	pt = append(pt, msg...)
	n := len(pt) + 16
	t.sbuf = append(t.sbuf[:0], PreambleNoise, byte(n>>8), byte(n))
	out, err := t.tx.Encrypt(t.sbuf, nil, pt)
	if err != nil {
		return nil, fmt.Errorf("noise: %w", err)
	}
	t.sbuf = out
	return out, nil
}

// Open decrypts a transport frame payload and returns the message type and protobuf body. The
// body is valid until the next Open call. Any failure is ErrDecrypt (SPEC §9.3).
func (t *Transport) Open(payload []byte) (typ uint16, msg []byte, err error) {
	pt, err := t.rx.Decrypt(t.obuf[:0], nil, payload)
	if err != nil {
		return 0, nil, ErrDecrypt
	}
	t.obuf = pt
	if len(pt) < 4 || int(binary.BigEndian.Uint16(pt[2:4])) != len(pt)-4 {
		return 0, nil, ErrDecrypt
	}
	return binary.BigEndian.Uint16(pt[0:2]), pt[4:], nil
}

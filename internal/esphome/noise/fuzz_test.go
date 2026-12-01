// SPDX-License-Identifier: MIT

package noise

import (
	"bytes"
	"encoding/hex"
	"testing"

	fnoise "github.com/flynn/noise"
)

// FuzzFrame drives the frame reader, the handshake and the transport with arbitrary bytes
// (SPEC §13.2). Mode 0 runs the pre-handshake path with the vector's PSK; mode 1 feeds the
// frames to a transport keyed as in the deterministic vector, so post-handshake decrypt and
// length checks are reached too.
func FuzzFrame(f *testing.F) {
	v := loadDet(f)
	var all []byte
	for _, w := range v.Wire {
		if w.Dir == "C>S" {
			b, _ := hex.DecodeString(w.Hex)
			all = append(all, b...)
		}
	}
	f.Add(byte(0), all)
	hello, _ := hex.DecodeString(v.Wire[4].Hex)
	f.Add(byte(1), hello)
	f.Add(byte(0), []byte{0, 0x13, 0x0a})
	f.Add(byte(0), []byte{1, 0xff, 0xff})
	f.Add(byte(1), []byte{1, 0, 4, 1, 2, 3, 4})

	psk, _ := hex.DecodeString(v.PSK)
	k1, _ := hex.DecodeString("5a9ab3ffe37c1bd79831883a996190afa1e69ab53471b5d775b0d6986c774721")
	f.Fuzz(func(t *testing.T, mode byte, data []byte) {
		fr := NewFrameReader(bytes.NewReader(data))
		var tr *Transport
		if mode&1 == 1 {
			var k [32]byte
			copy(k[:], k1)
			tr = &Transport{rx: fnoise.UnsafeNewCipherState(suite, k, 0), tx: fnoise.UnsafeNewCipherState(suite, k, 0)}
		} else {
			if _, err := fr.Next(); err != nil {
				return
			}
			p, err := fr.Next()
			if err != nil {
				return
			}
			r, err := NewResponder(psk, bytes.NewReader(make([]byte, 32)))
			if err != nil {
				t.Fatal(err)
			}
			reply, tr2, err := r.Respond(p)
			if len(reply) == 0 || (err == nil) != (tr2 != nil) {
				t.Fatalf("inconsistent Respond result: %d %v %v", len(reply), tr2 != nil, err)
			}
			if err != nil {
				return
			}
			tr = tr2
		}
		for i := 0; i < 64; i++ {
			p, err := fr.Next()
			if err != nil {
				return
			}
			_, body, err := tr.Open(p)
			if err != nil {
				return
			}
			if len(body) > len(p) {
				t.Fatalf("body %d longer than frame %d", len(body), len(p))
			}
			if _, err := tr.Seal(29, body); err != nil {
				t.Fatal(err)
			}
		}
	})
}

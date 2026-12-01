// SPDX-License-Identifier: MIT

package noise

import (
	"bufio"
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	fnoise "github.com/flynn/noise"

	"github.com/Picardas/ev-zero/internal/config"
)

// readVector reads a test vector from docs/reference/test-vectors.
func readVector(t testing.TB, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", "reference", "test-vectors", name))
	if err != nil {
		t.Fatalf("read test vector: %v", err)
	}
	return b
}

type detVector struct {
	PSK        string `json:"psk_hex"`
	Prologue   string `json:"prologue_hex"`
	ClientPriv string `json:"client_ephemeral_private_hex"`
	ServerPriv string `json:"server_ephemeral_private_hex"`
	Wire       []struct {
		Dir   string `json:"dir"`
		Hex   string `json:"hex"`
		Plain string `json:"plain_hex"`
	} `json:"wire"`
	HandshakeHash string `json:"handshake_hash_hex"`
}

func unhex(t testing.TB, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func loadDet(t testing.TB) detVector {
	var v detVector
	if err := json.Unmarshal(readVector(t, "noise-handshake-deterministic.json"), &v); err != nil {
		t.Fatal(err)
	}
	if len(v.Wire) != 6 {
		t.Fatalf("vector has %d wire entries, want 6", len(v.Wire))
	}
	return v
}

// TestDeterministicVector reproduces noise-handshake-deterministic.json byte for byte (SPEC §9.3).
func TestDeterministicVector(t *testing.T) {
	v := loadDet(t)
	if got := hex.EncodeToString([]byte(config.NoisePrologue)); got != v.Prologue {
		t.Fatalf("prologue %s, want %s", got, v.Prologue)
	}
	in := bytes.NewReader(append(append(unhex(t, v.Wire[0].Hex), unhex(t, v.Wire[1].Hex)...), unhex(t, v.Wire[4].Hex)...))
	fr := NewFrameReader(in)

	hello, err := fr.Next()
	if err != nil || len(hello) != 0 {
		t.Fatalf("client hello: %x, %v", hello, err)
	}
	if got := ServerHello(config.NodeName, config.MockMAC); !bytes.Equal(got, unhex(t, v.Wire[2].Hex)) {
		t.Fatalf("server hello\n got %x\nwant %s", got, v.Wire[2].Hex)
	}
	msg1, err := fr.Next()
	if err != nil {
		t.Fatal(err)
	}
	r, err := NewResponder(unhex(t, v.PSK), bytes.NewReader(unhex(t, v.ServerPriv)))
	if err != nil {
		t.Fatal(err)
	}
	reply, tr, err := r.Respond(msg1)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(reply, unhex(t, v.Wire[3].Hex)) {
		t.Fatalf("msg2\n got %x\nwant %s", reply, v.Wire[3].Hex)
	}
	if got := hex.EncodeToString(r.hs.ChannelBinding()); got != v.HandshakeHash {
		t.Fatalf("handshake hash %s, want %s", got, v.HandshakeHash)
	}

	frame, err := fr.Next()
	if err != nil {
		t.Fatal(err)
	}
	typ, body, err := tr.Open(frame)
	if err != nil {
		t.Fatal(err)
	}
	plain := unhex(t, v.Wire[4].Plain)
	if typ != 1 || !bytes.Equal(body, plain[4:]) {
		t.Fatalf("HelloRequest: type %d body %x", typ, body)
	}
	want5 := unhex(t, v.Wire[5].Plain)
	out, err := tr.Seal(2, want5[4:])
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out, unhex(t, v.Wire[5].Hex)) {
		t.Fatalf("HelloResponse\n got %x\nwant %s", out, v.Wire[5].Hex)
	}
}

// TestInitiatorInterop runs a flynn/noise initiator against the Responder over several messages.
func TestInitiatorInterop(t *testing.T) {
	psk := bytes.Repeat([]byte{7}, 32)
	cli, srv := pipeHandshake(t, psk, psk)
	for i := 0; i < 3; i++ {
		ct, _ := cli.tx.Encrypt(nil, nil, []byte{0, 7, 0, 1, byte(i)})
		typ, body, err := srv.Open(ct)
		if err != nil || typ != 7 || !bytes.Equal(body, []byte{byte(i)}) {
			t.Fatalf("Open: %d %x %v", typ, body, err)
		}
		fr, err := srv.Seal(8, nil)
		if err != nil {
			t.Fatal(err)
		}
		pt, err := cli.rx.Decrypt(nil, nil, fr[HeaderLen:])
		if err != nil || !bytes.Equal(pt, []byte{0, 8, 0, 0}) {
			t.Fatalf("client decrypt: %x %v", pt, err)
		}
	}
	// A tampered frame and a wrong inner length are both ErrDecrypt.
	ct, _ := cli.tx.Encrypt(nil, nil, []byte{0, 7, 0, 1, 0})
	ct[0] ^= 1
	if _, _, err := srv.Open(ct); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("tampered: %v", err)
	}
	cli2, srv2 := pipeHandshake(t, psk, psk)
	ct, _ = cli2.tx.Encrypt(nil, nil, []byte{0, 7, 0, 5, 0})
	if _, _, err := srv2.Open(ct); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("length mismatch: %v", err)
	}
}

type clientCS struct{ tx, rx *fnoise.CipherState }

func pipeHandshake(t *testing.T, cpsk, spsk []byte) (clientCS, *Transport) {
	t.Helper()
	hs, err := fnoise.NewHandshakeState(fnoise.Config{
		CipherSuite: suite, Pattern: fnoise.HandshakeNN, Initiator: true,
		Prologue: []byte(config.NoisePrologue), PresharedKey: cpsk, PresharedKeyPlacement: 0,
	})
	if err != nil {
		t.Fatal(err)
	}
	m1, _, _, err := hs.WriteMessage([]byte{0}, nil)
	if err != nil {
		t.Fatal(err)
	}
	r, err := NewResponder(spsk, nil)
	if err != nil {
		t.Fatal(err)
	}
	reply, tr, err := r.Respond(m1)
	if err != nil {
		t.Fatal(err)
	}
	_, c1, c2, err := hs.ReadMessage(nil, reply[HeaderLen+1:])
	if err != nil {
		t.Fatal(err)
	}
	return clientCS{tx: c1, rx: c2}, tr
}

// TestRawRejects checks the pre-handshake reply bytes against esphome-raw-rejects.txt.
func TestRawRejects(t *testing.T) {
	type rcase struct{ title, cs, sc string }
	var cases []rcase
	sc := bufio.NewScanner(bytes.NewReader(readVector(t, "esphome-raw-rejects.txt")))
	for sc.Scan() {
		l := sc.Text()
		switch {
		case strings.HasPrefix(l, "## "):
			cases = append(cases, rcase{title: l[3:]})
		case strings.HasPrefix(l, "C>S ") && len(cases) > 0:
			cases[len(cases)-1].cs = strings.TrimSpace(l[4:])
		case strings.HasPrefix(l, "S>C ") && len(cases) > 0:
			cases[len(cases)-1].sc = strings.TrimSpace(l[4:])
		}
	}
	if len(cases) != 7 {
		t.Fatalf("parsed %d cases, want 7", len(cases))
	}
	for _, c := range cases {
		got := simulate(t, unhex(t, c.cs), "ev-zero", "02:00:00:00:00:01")
		want := c.sc
		if strings.HasPrefix(want, "(nothing") {
			want = ""
		}
		if hex.EncodeToString(got) != want {
			t.Errorf("%s:\n got %x\nwant %s", c.title, got, want)
		}
	}
}

// simulate is the server's pre-handshake logic, reduced to bytes in and bytes out.
func simulate(t *testing.T, in []byte, name, mac string) []byte {
	var out []byte
	fr := NewFrameReader(bytes.NewReader(in))
	if _, err := fr.Next(); err != nil {
		if errors.Is(err, ErrPlaintext) {
			return PlaintextProbeReply()
		}
		return nil
	}
	out = append(out, ServerHello(name, mac)...)
	p, err := fr.Next()
	if err != nil {
		return out
	}
	r, err := NewResponder(bytes.Repeat([]byte{1}, 32), nil)
	if err != nil {
		t.Fatal(err)
	}
	reply, _, _ := r.Respond(p)
	return append(out, reply...)
}

func TestProbeAndRejectBytes(t *testing.T) {
	if got := hex.EncodeToString(PlaintextProbeReply()); got != "01001401456e6372797074696f6e207265717569726564" {
		t.Errorf("probe reply %s", got)
	}
	if got := RejectFrame(config.ErrHandshakeMAC); string(got[4:]) != "Handshake MAC failure" || got[3] != 1 {
		t.Errorf("MAC reject %x", got)
	}
}

func TestFrameReaderErrors(t *testing.T) {
	for _, c := range []struct {
		in   string
		pre  byte
		n    int
		want error
	}{
		{"020000", 2, 0, nil},
		{"01ffff", 1, 0xffff, nil},
		{"010801", 1, 0x801, nil},
	} {
		_, err := NewFrameReader(bytes.NewReader(unhex(t, c.in))).Next()
		var fe *FrameError
		if !errors.As(err, &fe) || fe.Preamble != c.pre || fe.Len != c.n {
			t.Errorf("%s: %v", c.in, err)
		}
	}
	// Exactly 2048 is accepted.
	in := append([]byte{1, 0x08, 0x00}, make([]byte, 2048)...)
	if p, err := NewFrameReader(bytes.NewReader(in)).Next(); err != nil || len(p) != 2048 {
		t.Errorf("2048: %d %v", len(p), err)
	}
	// A truncated frame is an unexpected EOF; an empty stream is EOF.
	if _, err := NewFrameReader(bytes.NewReader([]byte{1, 0, 5, 1})).Next(); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("truncated: %v", err)
	}
	if _, err := NewFrameReader(bytes.NewReader(nil)).Next(); !errors.Is(err, io.EOF) {
		t.Errorf("empty: %v", err)
	}
	// 0x00 only counts as plaintext as the very first byte.
	fr := NewFrameReader(bytes.NewReader([]byte{1, 0, 0, 0, 0, 0}))
	if _, err := fr.Next(); err != nil {
		t.Fatal(err)
	}
	var fe *FrameError
	if _, err := fr.Next(); !errors.As(err, &fe) {
		t.Errorf("later 0x00: %v", err)
	}
}

// slowReader returns one byte per call, then a timeout-like error every other call.
type slowReader struct {
	b    []byte
	tick bool
}

var errTimeout = errors.New("timeout")

func (s *slowReader) Read(p []byte) (int, error) {
	s.tick = !s.tick
	if s.tick {
		return 0, errTimeout
	}
	if len(s.b) == 0 {
		return 0, io.EOF
	}
	p[0] = s.b[0]
	s.b = s.b[1:]
	return 1, nil
}

// TestFrameReaderResumes checks that an error mid-frame keeps the partial frame (SPEC §9.2:
// keepalive uses read deadlines, which can fire at any byte).
func TestFrameReaderResumes(t *testing.T) {
	fr := NewFrameReader(&slowReader{b: []byte{1, 0, 3, 'a', 'b', 'c', 1, 0, 0}})
	var got []string
	for i := 0; i < 100 && len(got) < 2; i++ {
		p, err := fr.Next()
		if errors.Is(err, errTimeout) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, string(p))
	}
	if len(got) != 2 || got[0] != "abc" || got[1] != "" {
		t.Fatalf("got %q", got)
	}
}

func TestResponderRejects(t *testing.T) {
	psk := bytes.Repeat([]byte{9}, 32)
	for _, c := range []struct {
		name string
		msg  []byte
		want error
	}{
		{"short", []byte{0, 1, 2}, ErrInvalidHandshake},
		{"long", make([]byte, 50), ErrInvalidHandshake},
		{"nonzero", append([]byte{1}, make([]byte, 48)...), ErrInvalidHandshake},
		{"garbage", make([]byte, 49), ErrHandshakeMAC},
	} {
		r, _ := NewResponder(psk, nil)
		reply, tr, err := r.Respond(c.msg)
		if !errors.Is(err, c.want) || tr != nil || string(reply[4:]) != c.want.Error() {
			t.Errorf("%s: %v %q", c.name, err, reply)
		}
	}
	// A wrong PSK is a MAC failure.
	hs, _ := fnoise.NewHandshakeState(fnoise.Config{
		CipherSuite: suite, Pattern: fnoise.HandshakeNN, Initiator: true,
		Prologue: []byte(config.NoisePrologue), PresharedKey: bytes.Repeat([]byte{8}, 32),
	})
	m1, _, _, _ := hs.WriteMessage([]byte{0}, nil)
	r, _ := NewResponder(psk, nil)
	if _, _, err := r.Respond(m1); !errors.Is(err, ErrHandshakeMAC) {
		t.Errorf("wrong PSK: %v", err)
	}
	if _, _, err := r.Respond(m1); !errors.Is(err, ErrInvalidHandshake) {
		t.Errorf("reuse: %v", err)
	}
	if _, err := NewResponder(make([]byte, 31), nil); err == nil {
		t.Error("31-byte PSK accepted")
	}
}

func TestSealLimits(t *testing.T) {
	_, tr := pipeHandshake(t, make([]byte, 32), make([]byte, 32))
	if _, err := tr.Seal(29, make([]byte, MaxMessage+1)); err == nil {
		t.Error("oversize Seal accepted")
	}
	f, err := tr.Seal(29, make([]byte, MaxMessage))
	if err != nil || len(f) != HeaderLen+0xFFFF {
		t.Errorf("max Seal: %d %v", len(f), err)
	}
}

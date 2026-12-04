#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Independent ESPHome native API interop client for EV-Zero (SPEC §13.3, `make interop`).

It shares no code with EV-Zero: Noise_NNpsk0_25519_ChaChaPoly_SHA256 and the protobuf wire format
are implemented here from the standard library and python3-cryptography, so it checks EV-Zero
against an implementation written separately from the Go code.

Usage:
  python3 -I tools/esphome_client.py --self-test build/host/ev-zero
      Starts `<binary> daemon --mock` on a free port with a temporary key, state file and control
      socket, runs the API flow, stops the daemon with SIGTERM and exits non-zero on any failure.
  python3 -I tools/esphome_client.py --host HOST [--port 6053] --key KEYFILE
      Runs the read-only part of the flow against a running device.
"""
import argparse
import base64
import hashlib
import hmac
import os
import re
import shutil
import signal
import socket
import struct
import subprocess
import sys
import tempfile
import time

from cryptography.exceptions import InvalidTag
from cryptography.hazmat.primitives import serialization
from cryptography.hazmat.primitives.asymmetric.x25519 import X25519PrivateKey, X25519PublicKey
from cryptography.hazmat.primitives.ciphers.aead import ChaCha20Poly1305

NODE = "ev-zero"
MOCK_MAC = "02:00:00:00:00:01"
PROLOGUE = b"NoiseAPIInit\x00\x00"
PROTOCOL = b"Noise_NNpsk0_25519_ChaChaPoly_SHA256"
PROBE_REPLY = b"\x01\x00\x14\x01Encryption required"
N_ENTITIES = 54
N_STATEFUL = 52  # every entity but the two buttons
# This client never presses a button: it may be pointed at a real charger, and 0x1060 reboots it.

# Message IDs from the ESPHome 2025.7.5 api.proto (looked up independently of EV-Zero).
HELLO_REQ, HELLO_RESP, CONNECT_REQ, CONNECT_RESP = 1, 2, 3, 4
DISCONNECT_REQ, DISCONNECT_RESP, PING_REQ, PING_RESP = 5, 6, 7, 8
DEVICE_INFO_REQ, DEVICE_INFO_RESP, LIST_REQ, LIST_DONE = 9, 10, 11, 19
SUBSCRIBE_STATES, SUBSCRIBE_LOGS, LOGS_RESP = 20, 28, 29
LIST_SERVICE, EXECUTE_SERVICE = 41, 42
SWITCH_CMD, NUMBER_CMD, SELECT_CMD, BUTTON_CMD, TIME_CMD = 33, 51, 54, 62, 105
LIST_TYPES = {12: "binary_sensor", 16: "sensor", 17: "switch", 18: "text_sensor", 49: "number",
              52: "select", 61: "button", 103: "time"}
STATE_TYPES = {21, 25, 26, 27, 50, 53, 104}
WANT_PLATFORMS = {"select": 2, "switch": 5, "time": 6, "number": 3, "button": 2, "text_sensor": 9,
                  "sensor": 21, "binary_sensor": 6}
KEY_CHARGE_MODE, KEY_TIMER2_ENABLED, KEY_TIMER2_START = 0x1001, 0x1020, 0x1021
KEY_SET_DISPATCHES, KEY_CONFIRM_BLOCKS = 0x5001, 0x5002
KEY_BOOST = 0x1070
KEY_PEAK_RATE = 0x1080
KEY_NEXT_DISPATCH_START, KEY_DISPATCH_WINDOWS = 0x2010, 0x2012
KEY_UNCONFIRMED_BLOCKS, KEY_NEXT_BACKFILL_BLOCK = 0x2027, 0x2028
# Field number of disabled_by_default in each ListEntities*Response.
DIS_FIELD = {12: 7, 16: 12, 17: 7, 18: 6, 49: 9, 52: 7, 61: 6, 103: 6}
WANT_DISABLED = {0x2010, 0x2011, 0x2012, 0x2013, 0x1080, 0x1081, 0x1082, 0x1083, 0x1084, 0x1085, 0x2026,
                0x2020, 0x2021, 0x2022, 0x2023, 0x2024, 0x2025, 0x2027, 0x2028}


class Failure(Exception):
    pass


def check(cond, msg):
    if not cond:
        raise Failure(msg)


# ---------------------------------------------------------------- protobuf wire format

def enc_varint(v):
    out = bytearray()
    while True:
        b = v & 0x7F
        v >>= 7
        if v:
            out.append(b | 0x80)
        else:
            out.append(b)
            return bytes(out)


def dec_varint(b, i):
    r = shift = 0
    while True:
        if i >= len(b):
            raise Failure("truncated varint")
        c = b[i]
        i += 1
        r |= (c & 0x7F) << shift
        shift += 7
        if not c & 0x80:
            return r, i


def f_varint(n, v):
    return enc_varint(n << 3) + enc_varint(v)


def f_bytes(n, v):
    if isinstance(v, str):
        v = v.encode()
    return enc_varint(n << 3 | 2) + enc_varint(len(v)) + v


def f_fixed32(n, v):
    return enc_varint(n << 3 | 5) + struct.pack("<I", v)


def f_float(n, v):
    return enc_varint(n << 3 | 5) + struct.pack("<f", v)


def decode(b):
    """Returns {field: [raw values]}: ints for varints, bytes for fixed32/64 and length-delimited."""
    i, out = 0, {}
    while i < len(b):
        key, i = dec_varint(b, i)
        n, wt = key >> 3, key & 7
        if wt == 0:
            v, i = dec_varint(b, i)
        elif wt == 1:
            v, i = b[i:i + 8], i + 8
        elif wt == 2:
            ln, i = dec_varint(b, i)
            v, i = b[i:i + ln], i + ln
        elif wt == 5:
            v, i = b[i:i + 4], i + 4
        else:
            raise Failure("bad wire type %d" % wt)
        out.setdefault(n, []).append(v)
    return out


def g_str(m, n):
    return m.get(n, [b""])[0].decode()


def g_int(m, n):
    return m.get(n, [0])[0]


def g_fixed32(m, n):
    v = m.get(n, [b"\0\0\0\0"])[0]
    return struct.unpack("<I", v)[0]


def g_float(m, n):
    v = m.get(n, [b"\0\0\0\0"])[0]
    return struct.unpack("<f", v)[0]


# ---------------------------------------------------------------- Noise (initiator)

def hkdf(ck, ikm, n):
    t = hmac.new(ck, ikm, hashlib.sha256).digest()
    o1 = hmac.new(t, b"\x01", hashlib.sha256).digest()
    o2 = hmac.new(t, o1 + b"\x02", hashlib.sha256).digest()
    if n == 2:
        return o1, o2
    return o1, o2, hmac.new(t, o2 + b"\x03", hashlib.sha256).digest()


def nonce(n):
    return b"\0" * 4 + struct.pack("<Q", n)


class Symmetric:
    def __init__(self):
        self.h = hashlib.sha256(PROTOCOL).digest()
        self.ck, self.k, self.n = self.h, None, 0

    def mix_hash(self, d):
        self.h = hashlib.sha256(self.h + d).digest()

    def mix_key(self, d):
        self.ck, self.k = hkdf(self.ck, d, 2)
        self.n = 0

    def mix_key_and_hash(self, d):
        self.ck, t, self.k = hkdf(self.ck, d, 3)
        self.mix_hash(t)
        self.n = 0

    def encrypt_and_hash(self, p):
        c = ChaCha20Poly1305(self.k).encrypt(nonce(self.n), p, self.h)
        self.n += 1
        self.mix_hash(c)
        return c

    def decrypt_and_hash(self, c):
        p = ChaCha20Poly1305(self.k).decrypt(nonce(self.n), c, self.h)
        self.n += 1
        self.mix_hash(c)
        return p


def raw(x):
    return x.public_bytes(serialization.Encoding.Raw, serialization.PublicFormat.Raw)


class Conn:
    def __init__(self, host, port, timeout=5.0):
        self.s = socket.create_connection((host, port), timeout=timeout)
        self.tx = self.rx = None
        self.tn = self.rn = 0

    def close(self):
        try:
            self.s.close()
        except OSError:
            pass

    def send_frame(self, p):
        self.s.sendall(b"\x01" + struct.pack(">H", len(p)) + p)

    def recv_n(self, m):
        b = b""
        while len(b) < m:
            x = self.s.recv(m - len(b))
            if not x:
                raise EOFError("connection closed")
            b += x
        return b

    def recv_frame(self):
        hd = self.recv_n(3)
        check(hd[0] == 1, "bad preamble in %r" % hd)
        return self.recv_n(struct.unpack(">H", hd[1:])[0])

    def handshake(self, psk):
        """Returns (server_hello_payload, reply_payload). On success the transport is ready."""
        ss = Symmetric()
        ss.mix_hash(PROLOGUE)
        ss.mix_key_and_hash(psk)
        e = X25519PrivateKey.generate()
        epub = raw(e.public_key())
        ss.mix_hash(epub)
        ss.mix_key(epub)
        msg1 = epub + ss.encrypt_and_hash(b"")
        # Client hello and msg1 pipelined, as aioesphomeapi does.
        self.s.sendall(b"\x01\x00\x00" + b"\x01" + struct.pack(">H", len(msg1) + 1) + b"\x00" + msg1)
        hello = self.recv_frame()
        reply = self.recv_frame()
        if reply[:1] != b"\x00":
            return hello, reply
        check(len(reply) == 49, "msg2 length %d" % len(reply))
        re_ = reply[1:33]
        ss.mix_hash(re_)
        ss.mix_key(re_)
        ss.mix_key(e.exchange(X25519PublicKey.from_public_bytes(re_)))
        check(ss.decrypt_and_hash(reply[33:]) == b"", "msg2 payload not empty")
        k1, k2 = hkdf(ss.ck, b"", 2)
        self.tx, self.rx = ChaCha20Poly1305(k1), ChaCha20Poly1305(k2)
        return hello, reply

    def send(self, typ, data=b""):
        p = struct.pack(">HH", typ, len(data)) + data
        c = self.tx.encrypt(nonce(self.tn), p, None)
        self.tn += 1
        self.send_frame(c)

    def recv(self, timeout=3.0):
        """Returns (type, decoded fields). Answers PingRequests transparently."""
        deadline = time.monotonic() + timeout
        while True:
            left = deadline - time.monotonic()
            if left <= 0:
                raise socket.timeout("no message")
            self.s.settimeout(left)
            c = self.recv_frame()
            p = self.rx.decrypt(nonce(self.rn), c, None)
            self.rn += 1
            t, ln = struct.unpack(">HH", p[:4])
            check(ln == len(p) - 4, "inner length %d != %d" % (ln, len(p) - 4))
            if t == PING_REQ:
                self.send(PING_RESP)
                continue
            return t, decode(p[4:])

    def expect(self, typ, timeout=3.0):
        t, m = self.recv(timeout)
        check(t == typ, "expected message %d, got %d %r" % (typ, t, m))
        return m


# ---------------------------------------------------------------- the flow

def snake_case(name):
    return re.sub(r"[^a-z0-9_-]", "_", name.lower().replace(" ", "_"))


def log(msg):
    print("esphome_client: " + msg, flush=True)


def wait_state(c, key, typ, timeout=5.0):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        t, m = c.recv(deadline - time.monotonic())
        if t == typ and g_fixed32(m, 1) == key:
            return m
    raise Failure("no state push for key 0x%X" % key)


def api_flow(host, port, psk, mock, commands):
    c = Conn(host, port)
    try:
        hello, reply = c.handshake(psk)
        check(reply[:1] == b"\x00", "handshake rejected: %r" % reply)
        check(hello[:1] == b"\x01" and hello.endswith(b"\x00"), "server hello %r" % hello)
        name, mac = hello[1:-1].split(b"\x00")
        check(name == NODE.encode(), "server hello name %r" % name)
        check(re.fullmatch(rb"[0-9a-f]{12}", mac) is not None, "server hello mac %r" % mac)
        if mock:
            check(mac == MOCK_MAC.replace(":", "").encode(), "mock MAC %r" % mac)
        log("handshake OK (%s, %s)" % (name.decode(), mac.decode()))

        c.send(HELLO_REQ, f_bytes(1, "esphome_client.py") + f_varint(2, 1) + f_varint(3, 10))
        m = c.expect(HELLO_RESP)
        check((g_int(m, 1), g_int(m, 2)) == (1, 10), "API version %d.%d" % (g_int(m, 1), g_int(m, 2)))
        check(g_str(m, 3).startswith("EV-Zero "), "server_info %r" % g_str(m, 3))
        check(g_str(m, 4) == NODE, "hello name %r" % g_str(m, 4))
        c.send(CONNECT_REQ)
        c.expect(CONNECT_RESP)
        log("Hello OK (%s, API 1.10)" % g_str(m, 3))

        c.send(DEVICE_INFO_REQ)
        m = c.expect(DEVICE_INFO_RESP)
        check(g_str(m, 2) == NODE, "device name %r" % g_str(m, 2))
        check(g_str(m, 6) == "EO Mini Pro 2", "model %r" % g_str(m, 6))
        check(g_str(m, 12) == "EV-Zero", "manufacturer %r" % g_str(m, 12))
        check(g_str(m, 13) == "EO Mini Pro 2", "friendly_name %r" % g_str(m, 13))
        check(8 not in m and 9 not in m, "project_name/project_version must be omitted")
        check(g_int(m, 19) == 1, "api_encryption_supported not set")
        if mock:
            check(g_str(m, 3).lower() == MOCK_MAC, "mac_address %r" % g_str(m, 3))
        log("DeviceInfo OK (%s %s, version %s)" % (g_str(m, 12), g_str(m, 6), g_str(m, 4)))

        c.send(LIST_REQ)
        ents, counts = {}, {}
        services = {}
        disabled = set()
        while True:
            t, m = c.recv()
            if t == LIST_DONE:
                break
            if t == LIST_SERVICE:
                args = [decode(a) for a in m.get(3, [])]
                services[g_fixed32(m, 2)] = (g_str(m, 1), [(g_str(a, 1), g_int(a, 2)) for a in args])
                continue
            check(t in LIST_TYPES, "unexpected message %d in ListEntities" % t)
            key, oid, nm = g_fixed32(m, 2), g_str(m, 1), g_str(m, 3)
            check(key not in ents, "duplicate key 0x%X" % key)
            check(oid == snake_case(nm), "object_id %r != snake_case(%r)" % (oid, nm))
            check(4 not in m, "unique_id sent for %s" % oid)
            ents[key] = (LIST_TYPES[t], oid)
            if g_int(m, DIS_FIELD[t]):
                disabled.add(key)
            counts[LIST_TYPES[t]] = counts.get(LIST_TYPES[t], 0) + 1
        check(len(ents) == N_ENTITIES, "ListEntities returned %d entities, want %d" % (len(ents), N_ENTITIES))
        check(counts == WANT_PLATFORMS, "platform counts %r" % counts)
        want_services = {
            KEY_SET_DISPATCHES: ("set_dispatches", [("starts", 7), ("ends", 7)]),
            KEY_CONFIRM_BLOCKS: ("confirm_blocks", [("starts", 7)]),
        }
        check(services == want_services, "listed actions %r, want %r" % (services, want_services))
        check(disabled == WANT_DISABLED, "disabled by default: %r" % sorted(disabled))
        log("ListEntities OK (%d entities)" % len(ents))

        c.send(SUBSCRIBE_STATES)
        states = {}
        deadline = time.monotonic() + 5
        while len(states) < N_STATEFUL and time.monotonic() < deadline:
            t, m = c.recv(deadline - time.monotonic())
            check(t in STATE_TYPES, "unexpected message %d after subscribe" % t)
            states[g_fixed32(m, 1)] = (t, m)
        check(len(states) == N_STATEFUL, "got %d states, want %d" % (len(states), N_STATEFUL))
        check(set(states) <= set(ents), "state for unlisted key")
        if mock:  # a fresh mock has no rates: cost is "unknown", energy is a number (SPEC §8.10.5)
            check(g_int(states[0x2022][1], 3) == 1, "Off-Peak Cost not missing before the rates are set")
            check(g_int(states[0x2020][1], 3) == 0, "Off-Peak Energy missing")
            check(g_float(states[KEY_UNCONFIRMED_BLOCKS][1], 2) == 0.0, "Unconfirmed Blocks not 0")
            check(g_int(states[KEY_NEXT_BACKFILL_BLOCK][1], 3) == 1, "Next Backfill Block not missing when empty")
        log("SubscribeStates OK (%d states, mode %s)" % (len(states), g_str(states[KEY_CHARGE_MODE][1], 2)))

        if commands:
            command_flow(c)

        c.send(SUBSCRIBE_LOGS, f_varint(1, 5))  # LOG_LEVEL_DEBUG
        t, m = c.recv(5)
        while t != LOGS_RESP:
            t, m = c.recv(5)
        log("SubscribeLogs OK (first line %r)" % g_str(m, 3)[:60])

        c.send(DISCONNECT_REQ)
        while True:
            t, _ = c.recv()
            if t == DISCONNECT_RESP:
                break
        log("Disconnect OK")
    finally:
        c.close()


def command_flow(c):
    def select(state):
        c.send(SELECT_CMD, f_fixed32(1, KEY_CHARGE_MODE) + f_bytes(2, state))
        return g_str(wait_state(c, KEY_CHARGE_MODE, 53), 2)

    got = select("Timer")
    check(got == "Timer", "mode after select Timer: %r" % got)
    got = select("on")  # not an exact option: rejected, but the state is still pushed
    check(got == "Timer", "mode after rejected select: %r" % got)
    got = select("Off")
    check(got == "Off", "mode after select Off: %r" % got)

    c.send(TIME_CMD, f_fixed32(1, KEY_TIMER2_START) + f_varint(2, 23) + f_varint(3, 15) + f_varint(4, 30))
    m = wait_state(c, KEY_TIMER2_START, 104)
    check((g_int(m, 3), g_int(m, 4), g_int(m, 5)) == (23, 15, 0), "timer 2 start %r" % m)

    c.send(SWITCH_CMD, f_fixed32(1, KEY_TIMER2_ENABLED) + f_varint(2, 1))
    check(g_int(wait_state(c, KEY_TIMER2_ENABLED, 26), 2) == 1, "timer 2 not enabled")
    c.send(SWITCH_CMD, f_fixed32(1, KEY_TIMER2_ENABLED) + f_varint(2, 0))
    check(g_int(wait_state(c, KEY_TIMER2_ENABLED, 26), 2) == 0, "timer 2 not disabled")

    def dispatches(pairs):
        starts = b"".join(f_bytes(9, s) for s, _ in pairs)
        ends = b"".join(f_bytes(9, e) for _, e in pairs)
        c.send(EXECUTE_SERVICE, f_fixed32(1, KEY_SET_DISPATCHES) + f_bytes(2, starts) + f_bytes(2, ends))

    c.send(NUMBER_CMD, f_fixed32(1, KEY_PEAK_RATE) + f_float(2, 0.3))
    check(abs(g_float(wait_state(c, KEY_PEAK_RATE, 50), 2) - 0.3) < 1e-6, "peak rate not set")

    check(select("Smart") == "Smart", "mode after select Smart")
    dispatches([("2030-01-02T13:00:00+01:00", "2030-01-02T13:30:00+01:00"),
                ("2030-01-01T23:30:00+00:00", "2030-01-02T05:30:00Z")])
    m = wait_state(c, KEY_NEXT_DISPATCH_START, 27)
    check(g_str(m, 2) == "2030-01-01T23:30:00Z", "next dispatch start %r" % m)
    check(g_float(wait_state(c, KEY_DISPATCH_WINDOWS, 25), 2) == 2.0, "dispatch windows not 2")
    dispatches([("2030-01-01T00:00:00Z", "2030-01-01T01:00:00Z")] * 17)  # rejected: nothing changes
    dispatches([])
    check(g_int(wait_state(c, KEY_NEXT_DISPATCH_START, 27), 3) == 1, "next dispatch start not missing")
    check(g_float(wait_state(c, KEY_DISPATCH_WINDOWS, 25), 2) == 0.0, "dispatch windows not 0")
    c.send(SWITCH_CMD, f_fixed32(1, KEY_BOOST) + f_varint(2, 1))
    check(g_int(wait_state(c, KEY_BOOST, 26), 2) == 1, "Boost not on in Smart")
    check(select("Off") == "Off", "mode after select Off")
    check(g_int(wait_state(c, KEY_BOOST, 26), 2) == 0, "Boost still on after the mode change")
    c.send(SWITCH_CMD, f_fixed32(1, KEY_BOOST) + f_varint(2, 1))
    check(g_int(wait_state(c, KEY_BOOST, 26), 2) == 0, "Boost accepted in Off")
    # Exercise confirm_blocks (valid empty-op and rejected malformed payload; session stays intact).
    for starts in (["2030-01-01T00:00:00Z"], ["not-a-half-hour"]):
        arg = b"".join(f_bytes(9, s) for s in starts)
        c.send(EXECUTE_SERVICE, f_fixed32(1, KEY_CONFIRM_BLOCKS) + f_bytes(2, arg))
    c.send(PING_REQ)
    c.expect(PING_RESP)
    log("commands OK (select, rejected select, time, switch, Smart mode, set_dispatches, confirm_blocks, Boost)")


def plaintext_probe(host, port):
    s = socket.create_connection((host, port), timeout=5)
    try:
        s.sendall(bytes.fromhex("00130a0f0a0e486f6d6520417373697374616e741001180a"))
        got = b""
        while True:
            try:
                x = s.recv(256)
            except ConnectionResetError:
                raise Failure("plaintext probe: connection reset after %r" % got)
            if not x:
                break
            got += x
    finally:
        s.close()
    check(got == PROBE_REPLY, "plaintext probe reply %r" % got)
    log("plaintext probe OK")


def wrong_key(host, port, psk):
    bad = bytes(b ^ 0x5A for b in psk)
    c = Conn(host, port)
    try:
        hello, reply = c.handshake(bad)
        check(reply == b"\x01Handshake MAC failure", "wrong-key reply %r" % reply)
        try:
            check(c.s.recv(1) == b"", "connection not closed after MAC failure")
        except ConnectionResetError:
            pass
    finally:
        c.close()
    log("wrong key OK (Handshake MAC failure)")


def free_port():
    s = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    s.bind(("127.0.0.1", 0))
    port = s.getsockname()[1]
    s.close()
    return port


def self_test(binary):
    tmp = tempfile.mkdtemp(prefix="ev-zero-interop-")
    psk = os.urandom(32)
    key = os.path.join(tmp, "noise.key")
    fd = os.open(key, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
    os.write(fd, base64.b64encode(psk) + b"\n")
    os.close(fd)
    port = free_port()
    errlog = open(os.path.join(tmp, "daemon.log"), "w+")
    env = {k: v for k, v in os.environ.items() if k not in ("CREDENTIALS_DIRECTORY", "NOTIFY_SOCKET")}
    argv = [binary, "daemon", "--mock", "--port", str(port), "--key", key,
            "--state", os.path.join(tmp, "state"), "--sock", os.path.join(tmp, "ctrl.sock")]
    log("starting " + " ".join(argv[1:3]) + " --port %d" % port)
    proc = subprocess.Popen(argv, stdin=subprocess.DEVNULL, stdout=errlog, stderr=errlog, env=env)
    ok = False
    try:
        deadline = time.monotonic() + 15
        while True:
            check(proc.poll() is None, "daemon exited early with code %s" % proc.returncode)
            try:
                socket.create_connection(("127.0.0.1", port), timeout=1).close()
                break
            except OSError:
                check(time.monotonic() < deadline, "daemon did not listen on port %d" % port)
                time.sleep(0.1)
        # The readiness probe above is a connection that closes without a byte; let it clear.
        time.sleep(0.2)
        api_flow("127.0.0.1", port, psk, mock=True, commands=True)
        plaintext_probe("127.0.0.1", port)
        wrong_key("127.0.0.1", port, psk)  # once only: three failures trigger the backoff
        proc.send_signal(signal.SIGTERM)
        try:
            code = proc.wait(timeout=15)
        except subprocess.TimeoutExpired:
            raise Failure("daemon did not exit within 15 s of SIGTERM")
        check(code == 0, "daemon exited with code %d after SIGTERM" % code)
        log("daemon stopped cleanly")
        ok = True
    finally:
        if proc.poll() is None:
            proc.kill()
            proc.wait()
        if not ok:
            errlog.seek(0)
            sys.stderr.write("---- daemon output ----\n" + errlog.read()[-8000:])
        errlog.close()
        shutil.rmtree(tmp, ignore_errors=True)
    return ok


def main():
    ap = argparse.ArgumentParser(description=__doc__.split("\n")[0])
    ap.add_argument("--self-test", metavar="BINARY", help="start BINARY daemon --mock and run the full flow")
    ap.add_argument("--host")
    ap.add_argument("--port", type=int, default=6053)
    ap.add_argument("--key", help="Base64 PSK file (with --host)")
    a = ap.parse_args()
    try:
        if a.self_test:
            ok = self_test(a.self_test)
        elif a.host and a.key:
            with open(a.key) as f:
                psk = base64.b64decode(f.read().strip())
            check(len(psk) == 32, "key must decode to 32 bytes")
            api_flow(a.host, a.port, psk, mock=False, commands=False)
            ok = True
        else:
            ap.error("give --self-test BINARY, or --host and --key")
    except (Failure, OSError, EOFError, ValueError, InvalidTag) as e:
        log("FAIL: %s" % e)
        return 1
    if not ok:
        return 1
    log("PASS")
    return 0


if __name__ == "__main__":
    sys.exit(main())

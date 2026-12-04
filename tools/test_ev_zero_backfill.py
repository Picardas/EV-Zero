#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Unit, mock-HA WebSocket, and end-to-end tests for EV-Zero history backfill (SPEC §13.3).

Usage:
  python3 -I tools/test_ev_zero_backfill.py --binary build/host/ev-zero
"""
import argparse
import base64
import contextlib
from datetime import datetime, timezone
import hashlib
import http
import io
import json
import os
import shutil
import signal
import socket
import ssl
import struct
import subprocess
import sys
import tempfile
import threading
import time
import unittest

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

import esphome_client as esp  # noqa: E402
import ev_zero_backfill as bf  # noqa: E402

BINARY_PATH = "build/host/ev-zero"


def free_port() -> int:
    s = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    s.bind(("127.0.0.1", 0))
    p = s.getsockname()[1]
    s.close()
    return p


class MockHAWebSocketServer:
    """Strict mock of Home Assistant Core 2026.11 /api/websocket recorder statistics endpoints."""

    def __init__(self, expected_token: str = "test-ha-token", ssl_context: ssl.SSLContext | None = None):
        self.expected_token = expected_token
        self.ssl_context = ssl_context
        self.lock = threading.Lock()
        # {stat_id: {hour_epoch_int: {"start": ms_int, "state": float, "sum": float}}}
        self.series: dict[str, dict[int, dict]] = {}
        self.metadata: dict[str, dict] = {}
        self.import_calls: list[dict] = []
        self.query_calls: list[dict] = []
        self.fail_imports = 0
        self.async_delay_s = 0.0
        self.send_fragmented = False
        self.send_ping = False
        self._stop = False
        self._conns: list[socket.socket] = []

        self.srv = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        self.srv.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        self.srv.bind(("127.0.0.1", 0))
        self.srv.listen(16)
        self.port = self.srv.getsockname()[1]
        scheme = "wss" if ssl_context is not None else "ws"
        self.url = f"{scheme}://127.0.0.1:{self.port}/api/websocket"
        self.thread = threading.Thread(target=self._serve, daemon=True)
        self.thread.start()

    def close(self) -> None:
        self._stop = True
        try:
            self.srv.shutdown(socket.SHUT_RDWR)
        except OSError:
            pass
        try:
            self.srv.close()
        except OSError:
            pass
        with self.lock:
            conns = list(self._conns)
        for c in conns:
            try:
                c.shutdown(socket.SHUT_RDWR)
            except OSError:
                pass
            try:
                c.close()
            except OSError:
                pass
        self.thread.join(timeout=3)

    def hourly_changes(self, stat_id: str) -> dict[str, float]:
        """Exact Home Assistant statistics-graph hourly change = sum[i] - sum[i-1]."""
        with self.lock:
            rows = sorted(self.series.get(stat_id, {}).values(), key=lambda r: r["start"])
        out = {}
        for i in range(1, len(rows)):
            ts = datetime.fromtimestamp(rows[i]["start"] / 1000.0, tz=timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
            out[ts] = round(rows[i]["sum"] - rows[i - 1]["sum"], 6)
        return out

    def _serve(self) -> None:
        while not self._stop:
            try:
                conn, _ = self.srv.accept()
            except OSError:
                break
            with self.lock:
                self._conns.append(conn)
            threading.Thread(target=self._handle_conn, args=(conn,), daemon=True).start()

    def _recv_exact(self, conn: socket.socket, buf: bytearray, n: int) -> bytes:
        while len(buf) < n:
            chunk = conn.recv(max(4096, n - len(buf)))
            if not chunk:
                raise EOFError("EOF")
            buf.extend(chunk)
        out = bytes(buf[:n])
        del buf[:n]
        return out

    def _send_ws_frame(self, conn: socket.socket, opcode: int, payload: bytes, fin: bool = True) -> None:
        b1 = (0x80 if fin else 0x00) | (opcode & 0x0F)
        n = len(payload)
        if n < 126:
            hdr = bytes([b1, n])
        elif n <= 0xFFFF:
            hdr = bytes([b1, 126]) + struct.pack("!H", n)
        else:
            hdr = bytes([b1, 127]) + struct.pack("!Q", n)
        conn.sendall(hdr + payload)

    def _send_json(self, conn: socket.socket, obj: dict) -> None:
        data = json.dumps(obj, separators=(",", ":")).encode("utf-8")
        if self.send_ping:
            self._send_ws_frame(conn, 0x9, b"hb")
        if self.send_fragmented and len(data) > 6:
            mid = len(data) // 2
            self._send_ws_frame(conn, 0x1, data[:mid], fin=False)
            self._send_ws_frame(conn, 0x0, data[mid:], fin=True)
        else:
            self._send_ws_frame(conn, 0x1, data, fin=True)

    def _recv_ws_msg(self, conn: socket.socket, buf: bytearray) -> str:
        parts = []
        while True:
            b1, b2 = self._recv_exact(conn, buf, 2)
            fin = bool(b1 & 0x80)
            op = b1 & 0x0F
            masked = bool(b2 & 0x80)
            ln = b2 & 0x7F
            if ln == 126:
                ln = struct.unpack("!H", self._recv_exact(conn, buf, 2))[0]
            elif ln == 127:
                ln = struct.unpack("!Q", self._recv_exact(conn, buf, 8))[0]
            if not masked:
                raise ValueError("client WebSocket frame must be masked")
            key = self._recv_exact(conn, buf, 4)
            raw = self._recv_exact(conn, buf, ln)
            payload = bytes(b ^ key[i % 4] for i, b in enumerate(raw))
            if op == 0x9:
                self._send_ws_frame(conn, 0xA, payload[:125])
                continue
            if op == 0xA:
                continue
            if op == 0x8:
                raise EOFError("client closed")
            parts.append(payload)
            if fin:
                return b"".join(parts).decode("utf-8")

    def _handle_conn(self, conn: socket.socket) -> None:
        try:
            conn.settimeout(15.0)
            if self.ssl_context is not None:
                conn = self.ssl_context.wrap_socket(conn, server_side=True)
                conn.settimeout(15.0)
            raw = bytearray()
            while b"\r\n\r\n" not in raw:
                chunk = conn.recv(4096)
                if not chunk:
                    return
                raw.extend(chunk)
            sep = raw.index(b"\r\n\r\n")
            head = raw[:sep].decode("latin-1")
            buf = bytearray(raw[sep + 4 :])
            headers = {}
            for ln in head.split("\r\n")[1:]:
                if ":" in ln:
                    k, v = ln.split(":", 1)
                    headers[k.strip().lower()] = v.strip()
            accept = base64.b64encode(
                hashlib.sha1(headers["sec-websocket-key"].encode("ascii") + bf.WS_GUID).digest()
            ).decode("ascii")
            resp = (
                "HTTP/1.1 101 Switching Protocols\r\n"
                "Upgrade: websocket\r\n"
                "Connection: Upgrade\r\n"
                f"Sec-WebSocket-Accept: {accept}\r\n\r\n"
            ).encode("ascii")
            conn.sendall(resp)

            self._send_json(conn, {"type": "auth_required", "ha_version": "2026.11.3"})
            auth = json.loads(self._recv_ws_msg(conn, buf))
            if auth.get("type") != "auth" or auth.get("access_token") != self.expected_token:
                self._send_json(conn, {"type": "auth_invalid", "message": "Invalid access token"})
                return
            self._send_json(conn, {"type": "auth_ok", "ha_version": "2026.11.3"})

            while not self._stop:
                req = json.loads(self._recv_ws_msg(conn, buf))
                mid = req["id"]
                mtype = req["type"]
                try:
                    if mtype == "recorder/import_statistics":
                        result = self._handle_import(req)
                    elif mtype == "recorder/statistics_during_period":
                        result = self._handle_query(req)
                    else:
                        raise ValueError(f"unknown WS command {mtype!r}")
                    self._send_json(conn, {"id": mid, "type": "result", "success": True, "result": result})
                except Exception as e:
                    self._send_json(
                        conn,
                        {"id": mid, "type": "result", "success": False, "error": {"code": "invalid_format", "message": str(e)}},
                    )
        except (EOFError, OSError):
            pass
        finally:
            try:
                conn.close()
            except OSError:
                pass

    def _validate_and_store_meta(self, meta: dict) -> str:
        if "has_mean" in meta:
            raise ValueError("deprecated has_mean rejected on HA Core 2026.11+")
        if meta.get("mean_type") != 0:
            raise ValueError(f"expected mean_type=0, got {meta.get('mean_type')!r}")
        if meta.get("has_sum") is not True:
            raise ValueError("expected has_sum=true")
        stat_id = meta.get("statistic_id", "")
        source = meta.get("source", "")
        if ":" not in stat_id or source == "recorder" or stat_id.split(":", 1)[0] != source:
            raise ValueError(f"invalid external stat source={source!r} statistic_id={stat_id!r}")
        uom = meta.get("unit_of_measurement")
        ucls = meta.get("unit_class")
        if uom == "kWh" and ucls != "energy":
            raise ValueError(f"kWh must use unit_class='energy', got {ucls!r}")
        if uom != "kWh" and ucls is not None:
            raise ValueError(f"currency metric must use unit_class=None, got {ucls!r}")
        self.metadata[stat_id] = meta
        return stat_id

    def _handle_import(self, req: dict):
        with self.lock:
            self.import_calls.append(req)
            if self.fail_imports > 0:
                self.fail_imports -= 1
                raise RuntimeError("injected recorder import failure")
            meta = req["metadata"]
            stat_id = self._validate_and_store_meta(meta)
            rows_to_commit = []
            for st in req["stats"]:
                dt = datetime.fromisoformat(st["start"].replace("Z", "+00:00")).astimezone(timezone.utc)
                if dt.minute != 0 or dt.second != 0 or dt.microsecond != 0:
                    raise ValueError(f"stat start must be full hour: {st['start']}")
                ep = int(dt.timestamp())
                rows_to_commit.append((ep, {"start": ep * 1000, "state": float(st["state"]), "sum": float(st["sum"])}))
            delay = self.async_delay_s

        def commit():
            with self.lock:
                bucket = self.series.setdefault(stat_id, {})
                for ep, row in rows_to_commit:
                    bucket[ep] = row

        if delay > 0:
            threading.Timer(delay, commit).start()
        else:
            commit()
        return None

    def _handle_query(self, req: dict) -> dict:
        with self.lock:
            self.query_calls.append(req)
            start_dt = datetime.fromisoformat(req["start_time"].replace("Z", "+00:00")).astimezone(timezone.utc)
            end_dt = datetime.fromisoformat(req["end_time"].replace("Z", "+00:00")).astimezone(timezone.utc)
            if start_dt >= end_dt:
                raise ValueError(f"start_time {start_dt} must precede end_time {end_dt}")
            s_ep, e_ep = int(start_dt.timestamp()), int(end_dt.timestamp())
            period = req.get("period", "hour")
            out = {}
            for sid in req.get("statistic_ids", []):
                rows = [r for ep, r in sorted(self.series.get(sid, {}).items()) if s_ep <= ep < e_ep]
                if period == "month" and rows:
                    by_month: dict[tuple[int, int], dict] = {}
                    for r in rows:
                        d = datetime.fromtimestamp(r["start"] / 1000.0, tz=timezone.utc)
                        ms_start = int(d.replace(day=1, hour=0, minute=0, second=0, microsecond=0).timestamp() * 1000)
                        by_month[(d.year, d.month)] = {"start": ms_start, "sum": r["sum"], "state": r["state"]}
                    rows = [by_month[k] for k in sorted(by_month)]
                if rows:
                    out[sid] = rows
            return out


def write_noise_key(path: str, psk: bytes) -> None:
    fd = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
    os.write(fd, base64.b64encode(psk) + b"\n")
    os.close(fd)


def run_ctrl(sock: str, line: str) -> str:
    s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
    s.settimeout(12.0)
    s.connect(sock)
    s.sendall((line + "\n").encode("utf-8"))
    out = b""
    while True:
        chunk = s.recv(4096)
        if not chunk:
            break
        out += chunk
    s.close()
    return out.decode("utf-8")


def wait_ctrl_status(sock: str, want: str, timeout: float = 15.0) -> str:
    deadline = time.monotonic() + timeout
    last = ""
    while time.monotonic() < deadline:
        try:
            last = run_ctrl(sock, "status")
            if want in last:
                return last
        except OSError:
            pass
        time.sleep(0.1)
    raise AssertionError(f"ctrl status missing {want!r}; last:\n{last}")


class DaemonProcess:
    def __init__(self, workdir: str, port: int, psk: bytes):
        self.dir = workdir
        self.port = port
        self.psk = psk
        self.key = os.path.join(workdir, "noise.key")
        self.state = os.path.join(workdir, "state")
        self.log = os.path.join(workdir, "halfhour.log")
        self.sock = os.path.join(workdir, "ctrl.sock")
        write_noise_key(self.key, psk)
        self.proc = None
        self.log_file = None

    def start(self, wall_time: str) -> None:
        self.log_file = open(os.path.join(self.dir, "daemon.log"), "a+")
        env = {k: v for k, v in os.environ.items() if k not in ("CREDENTIALS_DIRECTORY", "NOTIFY_SOCKET")}
        argv = [
            BINARY_PATH,
            "daemon",
            "--mock",
            "--mock-fresh-boot",
            "--port",
            str(self.port),
            "--key",
            self.key,
            "--state",
            self.state,
            "--sock",
            self.sock,
        ]
        self.proc = subprocess.Popen(argv, stdin=subprocess.DEVNULL, stdout=self.log_file, stderr=self.log_file, env=env)
        deadline = time.monotonic() + 15.0
        while True:
            if self.proc.poll() is not None:
                raise AssertionError(f"daemon exited early {self.proc.returncode}")
            if os.path.exists(self.sock):
                try:
                    socket.create_connection(("127.0.0.1", self.port), timeout=1).close()
                    break
                except OSError:
                    pass
            if time.monotonic() > deadline:
                raise AssertionError("daemon did not become ready")
            time.sleep(0.05)
        time.sleep(0.15)
        # Always set mock clock BEFORE mock sync on fresh boot.
        assert run_ctrl(self.sock, f"mock clock={wall_time}").startswith("OK")
        assert run_ctrl(self.sock, "mock sync").startswith("OK")
        wait_ctrl_status(self.sock, "clock_synced:       yes")

    def stop(self) -> int:
        if not self.proc:
            return 0
        self.proc.send_signal(signal.SIGTERM)
        code = self.proc.wait(timeout=15)
        self.proc = None
        if self.log_file:
            self.log_file.close()
            self.log_file = None
        return code


def esphome_connect_and_subscribe(port: int, psk: bytes):
    c = esp.Conn("127.0.0.1", port, timeout=10.0)
    _, reply = c.handshake(psk)
    assert reply[:1] == b"\x00", f"handshake rejected: {reply!r}"
    c.send(esp.HELLO_REQ, esp.f_bytes(1, "ha-test") + esp.f_varint(2, 1) + esp.f_varint(3, 10))
    c.expect(esp.HELLO_RESP)
    c.send(esp.CONNECT_REQ)
    c.expect(esp.CONNECT_RESP)
    c.send(esp.SUBSCRIBE_STATES)
    states = {}
    deadline = time.monotonic() + 5.0
    while len(states) < esp.N_STATEFUL and time.monotonic() < deadline:
        t, m = c.recv(deadline - time.monotonic())
        states[esp.g_fixed32(m, 1)] = (t, m)
    assert len(states) == esp.N_STATEFUL
    return c, states


def next_backfill_payload(c: esp.Conn, states: dict) -> str | None:
    _, msg = states[esp.KEY_NEXT_BACKFILL_BLOCK]
    if esp.g_int(msg, 3) == 1:
        return None
    return esp.g_str(msg, 2)


def run_helper_script(block_payload: str, url: str, token_file: str, extra_args: list[str] | None = None) -> subprocess.CompletedProcess:
    cmd = [
        sys.executable,
        "-I",
        os.path.join(os.path.dirname(os.path.abspath(__file__)), "ev_zero_backfill.py"),
        "--block",
        block_payload,
        "--url",
        url,
        "--token-file",
        token_file,
        "--verify-timeout",
        "5",
    ]
    if extra_args:
        cmd.extend(extra_args)
    env = {k: v for k, v in os.environ.items() if k != "EV_ZERO_HA_TOKEN"}
    return subprocess.run(cmd, capture_output=True, text=True, env=env, timeout=15)


def send_confirm_blocks(c: esp.Conn, starts: list[str]) -> None:
    arg = b"".join(esp.f_bytes(9, s) for s in starts)
    c.send(esp.EXECUTE_SERVICE, esp.f_fixed32(1, esp.KEY_CONFIRM_BLOCKS) + esp.f_bytes(2, arg))


def drain_backfill_via_esphome(
    port: int, psk: bytes, ha_url: str, token_file: str, limit: int = 100
) -> list[str]:
    """Mimics the Home Assistant backfill automation strictly via ESPHome entities + script + action."""
    c, states = esphome_connect_and_subscribe(port, psk)
    seen_blocks: list[str] = []
    try:
        for _ in range(limit):
            payload = next_backfill_payload(c, states)
            if payload is None:
                break
            seen_blocks.append(payload)
            res = run_helper_script(payload, ha_url, token_file)
            assert res.returncode == 0, f"helper failed: rc={res.returncode} stderr={res.stderr}"
            confirmed_start = res.stdout.strip()
            send_confirm_blocks(c, [confirmed_start])
            # Wait for 0x2028 push changing away from current payload.
            deadline = time.monotonic() + 10.0
            while time.monotonic() < deadline:
                t, m = c.recv(deadline - time.monotonic())
                k = esp.g_fixed32(m, 1)
                if t in esp.STATE_TYPES:
                    states[k] = (t, m)
                if k == esp.KEY_NEXT_BACKFILL_BLOCK:
                    if next_backfill_payload(c, states) != payload:
                        break
        assert next_backfill_payload(c, states) is None, "queue still non-empty after drain"
        # Wait for Unconfirmed Blocks sensor (0x2027, 1 s min interval) to settle to 0.
        if esp.g_float(states[esp.KEY_UNCONFIRMED_BLOCKS][1], 2) != 0.0:
            deadline = time.monotonic() + 5.0
            while time.monotonic() < deadline:
                t, m = c.recv(deadline - time.monotonic())
                if t in esp.STATE_TYPES:
                    states[esp.g_fixed32(m, 1)] = (t, m)
                    if esp.g_fixed32(m, 1) == esp.KEY_UNCONFIRMED_BLOCKS and esp.g_float(m, 2) == 0.0:
                        break
        assert esp.g_float(states[esp.KEY_UNCONFIRMED_BLOCKS][1], 2) == 0.0
    finally:
        c.close()
    return seen_blocks


class TestBackfillUnit(unittest.TestCase):
    def test_payload_parser(self):
        good = "v1 2026-12-02T23:30:00Z 3.500000 off-peak 0.0700 0.2450 s 12.500000 3.250000 0.8750 0.9750 GBP"
        b = bf.parse_block_payload(good)
        self.assertEqual(b.start_str, "2026-12-02T23:30:00Z")
        self.assertEqual(b.band, "off-peak")
        self.assertTrue(b.priced)
        self.assertEqual(b.currency, "GBP")

        unpriced = "v1 2026-12-03T12:00:00Z 1.000000 peak - - d 12.500000 4.250000 0.8750 0.9750 EUR"
        b2 = bf.parse_block_payload(unpriced)
        self.assertFalse(b2.priced)

        bad_cases = [
            "v2 2026-12-02T23:30:00Z 1.000000 off-peak - - - 1.0 0.0 0.0 0.0 GBP",
            "v1 2026-12-02T23:15:00Z 1.000000 off-peak - - - 1.000000 0.000000 0.0000 0.0000 GBP",
            "v1 2026-02-30T23:00:00Z 1.000000 off-peak - - - 1.000000 0.000000 0.0000 0.0000 GBP",
            "v1 2026-12-02T23:30:00Z 1.000000 off-peak 0.0700 - - 1.000000 0.000000 0.0000 0.0000 GBP",
            "v1 2026-12-02T23:30:00Z 1.000000 off-peak - - ds 1.000000 0.000000 0.0000 0.0000 GBP",
            "v1 2026-12-02T23:30:00Z 1.000000 off-peak - - - 1.000000 0.000000 0.0000 0.0000 gbp",
            f"v1 2026-12-02T23:30:00Z 1{'0'*400}.000000 off-peak - - - 1.000000 0.000000 0.0000 0.0000 GBP",
        ]
        for raw in bad_cases:
            with self.assertRaises(bf.BackfillError, msg=raw):
                bf.parse_block_payload(raw)

        # CLI rejects invalid timeout flags cleanly without socket non-blocking errors.
        with contextlib.redirect_stderr(io.StringIO()):
            rc = bf.main(["--block", good, "--io-timeout", "0", "--token-file", "/nonexistent"])
            self.assertEqual(rc, 1)
            rc = bf.main(["--block", good, "--io-timeout", "nan", "--token-file", "/nonexistent"])
            self.assertEqual(rc, 1)
            rc = bf.main(["--block", good, "--verify-timeout", "-1", "--token-file", "/nonexistent"])
            self.assertEqual(rc, 1)

    def test_validate_source(self):
        self.assertEqual(bf.validate_source("ev_zero"), "ev_zero")
        for bad in ("recorder", "", "EV_Zero", "ev-zero", "ev:zero"):
            with self.assertRaises(bf.BackfillError, msg=bad):
                bf.validate_source(bad)

    def test_token_loader(self):
        with tempfile.TemporaryDirectory() as d:
            yml = os.path.join(d, "secrets.yaml")
            with open(yml, "w") as f:
                f.write(
                    '# comment\n'
                    'other_secret: "foo"\n'
                    'ev_zero_ha_token: "tok_quoted_123" # inline comment\n'
                    "single_q: 'single_456#keep'\n"
                    "plain_yaml: plain_789 # comment\n"
                )
            old = os.environ.pop("EV_ZERO_HA_TOKEN", None)
            try:
                self.assertEqual(bf.load_token(yml, "ev_zero_ha_token"), "tok_quoted_123")
                self.assertEqual(bf.load_token(yml, "single_q"), "single_456#keep")
                self.assertEqual(bf.load_token(yml, "plain_yaml"), "plain_789")
                with self.assertRaises(bf.BackfillError):
                    bf.load_token(yml, "missing_key")

                plain = os.path.join(d, "token.txt")
                with open(plain, "w") as f:
                    f.write("raw_token_abc\n")
                self.assertEqual(bf.load_token(plain, "ev_zero_ha_token"), "raw_token_abc")

                bom_yml = os.path.join(d, "secrets_bom.yaml")
                with open(bom_yml, "wb") as f:
                    f.write(b"\xef\xbb\xbfev_zero_ha_token: bom_tok_999\n")
                self.assertEqual(bf.load_token(bom_yml, "ev_zero_ha_token"), "bom_tok_999")

                os.environ["EV_ZERO_HA_TOKEN"] = "env_token_xyz"
                self.assertEqual(bf.load_token("/nonexistent", "ev_zero_ha_token"), "env_token_xyz")
            finally:
                if old is not None:
                    os.environ["EV_ZERO_HA_TOKEN"] = old
                else:
                    os.environ.pop("EV_ZERO_HA_TOKEN", None)

    def test_parse_stat_start_and_prior_window(self):
        ep = datetime(2026, 12, 1, 0, 0, tzinfo=timezone.utc).timestamp()
        self.assertEqual(bf.parse_stat_start(int(ep * 1000)), ep)
        self.assertEqual(bf.parse_stat_start(int(ep)), ep)
        self.assertEqual(bf.parse_stat_start("2026-12-01T00:00:00+00:00"), ep)
        # 1st of month at 00:00Z produces a strictly smaller 3-day-overlap window_start.
        h = datetime(2026, 12, 1, 0, 0, tzinfo=timezone.utc)
        w = bf.compute_prior_window(h)
        self.assertEqual(w, datetime(2026, 11, 28, 0, 0, tzinfo=timezone.utc))
        self.assertLess(w, h)

    def test_ws_fragmented_ping_and_async_delay(self):
        ha = MockHAWebSocketServer(expected_token="tok-ws")
        ha.send_fragmented = True
        ha.send_ping = True
        ha.async_delay_s = 0.25
        try:
            with tempfile.TemporaryDirectory() as d:
                tf = os.path.join(d, "secrets.yaml")
                with open(tf, "w") as f:
                    f.write("ev_zero_ha_token: tok-ws\n")
                block = bf.parse_block_payload(
                    "v1 2026-12-01T00:00:00Z 2.500000 off-peak 0.0700 0.1750 s 2.500000 0.000000 0.1750 0.0000 GBP"
                )
                bf.backfill_block(block, ha.url, "tok-ws", "ev_zero", "EV Charger", 5.0, 5.0, False)
                self.assertEqual(ha.hourly_changes("ev_zero:off_peak_energy"), {"2026-12-01T00:00:00Z": 2.5})
                self.assertEqual(ha.hourly_changes("ev_zero:off_peak_cost"), {"2026-12-01T00:00:00Z": 0.175})
        finally:
            ha.close()

    def test_cross_month_prior_lookup(self):
        # M1: existing statistic in an earlier month (October) with empty [month_start - 3d, hour_start)
        # triggers period="month" fallback so no redundant T-1h baseline row is written in December.
        ha = MockHAWebSocketServer(expected_token="tok-month")
        try:
            oct_ep = int(datetime(2026, 10, 15, 10, 0, tzinfo=timezone.utc).timestamp())
            ha.series["ev_zero:off_peak_energy"] = {oct_ep: {"start": oct_ep * 1000, "state": 50.0, "sum": 50.0}}
            ha.series["ev_zero:off_peak_cost"] = {oct_ep: {"start": oct_ep * 1000, "state": 3.5, "sum": 3.5}}

            block = bf.parse_block_payload(
                "v1 2026-12-10T10:00:00Z 2.500000 off-peak 0.0700 0.1750 - 52.500000 0.000000 3.6750 0.0000 GBP"
            )
            bf.backfill_block(block, ha.url, "tok-month", "ev_zero", "EV Charger", 5.0, 5.0, False)

            self.assertTrue(any(q.get("period") == "month" for q in ha.query_calls))
            dec_09_ep = int(datetime(2026, 12, 10, 9, 0, tzinfo=timezone.utc).timestamp())
            self.assertNotIn(dec_09_ep, ha.series["ev_zero:off_peak_energy"])
            self.assertNotIn(dec_09_ep, ha.series["ev_zero:off_peak_cost"])
            self.assertEqual(ha.hourly_changes("ev_zero:off_peak_energy"), {"2026-12-10T10:00:00Z": 2.5})
            self.assertEqual(ha.hourly_changes("ev_zero:off_peak_cost"), {"2026-12-10T10:00:00Z": 0.175})
        finally:
            ha.close()

    def test_nonzero_upgrade_baseline(self):
        # M1: upgrading an existing charger with prior swept history inserts base_val = target_sum - delta
        # at hour_start - 1h so Energy Dashboard delta at hour_start equals block.kwh (not lifetime sum).
        ha = MockHAWebSocketServer(expected_token="tok-base")
        try:
            block = bf.parse_block_payload(
                "v1 2026-12-01T10:00:00Z 2.500000 off-peak 0.0700 0.1750 s 102.500000 0.000000 7.1750 0.0000 GBP"
            )
            bf.backfill_block(block, ha.url, "tok-base", "ev_zero", "EV Charger", 5.0, 5.0, False)

            ep_09 = int(datetime(2026, 12, 1, 9, 0, tzinfo=timezone.utc).timestamp())
            self.assertAlmostEqual(ha.series["ev_zero:off_peak_energy"][ep_09]["sum"], 100.0, places=6)
            self.assertAlmostEqual(ha.series["ev_zero:off_peak_cost"][ep_09]["sum"], 7.0, places=4)
            self.assertEqual(ha.hourly_changes("ev_zero:off_peak_energy"), {"2026-12-01T10:00:00Z": 2.5})
            self.assertEqual(ha.hourly_changes("ev_zero:off_peak_cost"), {"2026-12-01T10:00:00Z": 0.175})
        finally:
            ha.close()

    def test_verify_timeout_and_ws_errors(self):
        block = bf.parse_block_payload(
            "v1 2026-12-01T10:00:00Z 1.000000 off-peak 0.0700 0.0700 - 1.000000 0.000000 0.0700 0.0000 GBP"
        )
        # 1. Verify timeout when async recorder task exceeds verify_timeout.
        ha = MockHAWebSocketServer(expected_token="tok-err")
        ha.async_delay_s = 1.0
        try:
            with self.assertRaisesRegex(bf.BackfillError, "timed out"):
                bf.backfill_block(block, ha.url, "tok-err", "ev_zero", "EV Charger", 0.15, 5.0, False)

            # 2. Authentication rejection (auth_invalid).
            with self.assertRaisesRegex(bf.BackfillError, "auth_invalid"):
                bf.backfill_block(block, ha.url, "wrong-token", "ev_zero", "EV Charger", 1.0, 5.0, False)
        finally:
            ha.close()

        # 3. Non-101 upgrade, bad Sec-WebSocket-Accept, and oversized WS frame (> MAX_WS_MESSAGE_BYTES).
        def serve_once(handler_fn):
            srv = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
            srv.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
            srv.bind(("127.0.0.1", 0))
            srv.listen(4)
            port = srv.getsockname()[1]

            def run():
                try:
                    c, _ = srv.accept()
                    try:
                        c.settimeout(5.0)
                        handler_fn(c)
                    finally:
                        c.close()
                except OSError:
                    pass

            th = threading.Thread(target=run, daemon=True)
            th.start()
            return srv, port, th

        srv, port, th = serve_once(lambda c: c.sendall(b"HTTP/1.1 500 Internal Server Error\r\n\r\n"))
        try:
            with self.assertRaisesRegex(bf.BackfillError, "upgrade rejected"):
                bf.WSClient(f"ws://127.0.0.1:{port}/api/websocket", io_timeout=5.0)
        finally:
            srv.close()
            th.join(timeout=2)

        srv, port, th = serve_once(
            lambda c: (
                c.recv(4096),
                c.sendall(
                    b"HTTP/1.1 101 Switching Protocols\r\n"
                    b"Upgrade: websocket\r\nConnection: Upgrade\r\n"
                    b"Sec-WebSocket-Accept: invalid=\r\n\r\n"
                ),
            )
        )
        try:
            with self.assertRaisesRegex(bf.BackfillError, "Sec-WebSocket-Accept"):
                bf.WSClient(f"ws://127.0.0.1:{port}/api/websocket", io_timeout=5.0)
        finally:
            srv.close()
            th.join(timeout=2)

        def send_oversized(c):
            raw = c.recv(4096).decode("latin-1")
            key = [ln.split(":", 1)[1].strip() for ln in raw.split("\r\n") if ln.lower().startswith("sec-websocket-key:")][0]
            acc = base64.b64encode(hashlib.sha1(key.encode("ascii") + bf.WS_GUID).digest()).decode("ascii")
            c.sendall(
                f"HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: {acc}\r\n\r\n".encode("ascii")
            )
            c.sendall(bytes([0x81, 127]) + struct.pack("!Q", bf.MAX_WS_MESSAGE_BYTES + 1))

        srv, port, th = serve_once(send_oversized)
        try:
            ws = bf.WSClient(f"ws://127.0.0.1:{port}/api/websocket", io_timeout=5.0)
            try:
                with self.assertRaisesRegex(bf.BackfillError, "too large"):
                    ws.recv_text()
            finally:
                ws.close()
        finally:
            srv.close()
            th.join(timeout=2)

    def test_wss_tls_sni_and_insecure(self):
        # M1: wss:// rejects an untrusted self-signed cert by default and succeeds with --insecure.
        with tempfile.TemporaryDirectory() as d:
            cert = os.path.join(d, "cert.pem")
            key = os.path.join(d, "key.pem")
            subprocess.run(
                [
                    "openssl",
                    "req",
                    "-x509",
                    "-newkey",
                    "rsa:2048",
                    "-nodes",
                    "-keyout",
                    key,
                    "-out",
                    cert,
                    "-days",
                    "1",
                    "-subj",
                    "/CN=127.0.0.1",
                    "-addext",
                    "subjectAltName=IP:127.0.0.1",
                ],
                check=True,
                stdout=subprocess.DEVNULL,
                stderr=subprocess.DEVNULL,
            )
            ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
            ctx.load_cert_chain(certfile=cert, keyfile=key)
            ha = MockHAWebSocketServer(expected_token="tok-tls", ssl_context=ctx)
            try:
                block = bf.parse_block_payload(
                    "v1 2026-12-01T10:00:00Z 1.500000 off-peak 0.0700 0.1050 s 1.500000 0.000000 0.1050 0.0000 GBP"
                )
                with self.assertRaises(ssl.SSLError):
                    bf.backfill_block(block, ha.url, "tok-tls", "ev_zero", "EV Charger", 5.0, 5.0, insecure=False)

                bf.backfill_block(block, ha.url, "tok-tls", "ev_zero", "EV Charger", 5.0, 5.0, insecure=True)
                self.assertEqual(ha.hourly_changes("ev_zero:off_peak_energy"), {"2026-12-01T10:00:00Z": 1.5})
            finally:
                ha.close()


class TestBackfillEndToEnd(unittest.TestCase):
    def _seed(self, d: str, state_text: str, entries: list[str]) -> None:
        with open(os.path.join(d, "state"), "w") as f:
            f.write(state_text)
        if entries:
            with open(os.path.join(d, "halfhour.log"), "w") as f:
                f.write("# ev-zero half-hour log v1: start kwh band rate cost flags confirmed\n")
                for line in entries:
                    f.write(line + "\n")

    def _write_secrets(self, d: str, tok: str = "test-ha-token") -> str:
        p = os.path.join(d, "secrets.yaml")
        with open(p, "w") as f:
            f.write(f"ev_zero_ha_token: {tok}\n")
        return p

    def test_overnight_outage_and_hourly_merge(self):
        # F3-1 / A3-1: real mock daemon records an unpriced block + off-peak + peak blocks across an
        # HA outage, including :00 and :30 merging inside one HA hour.
        with tempfile.TemporaryDirectory() as d:
            ha = MockHAWebSocketServer()
            tf = self._write_secrets(d)
            dm = DaemonProcess(d, free_port(), os.urandom(32))
            try:
                dm.start("2030-01-01T22:50:00Z")
                assert run_ctrl(dm.sock, "on").startswith("OK")
                assert run_ctrl(dm.sock, "delay off").startswith("OK")
                assert run_ctrl(dm.sock, "mock charge").startswith("OK")

                # Wait past 15 s start-up hold-off so live charging accrues energy into 22:30 (unpriced).
                wait_ctrl_status(dm.sock, "applied_charging:   yes", timeout=22.0)
                wait_ctrl_status(dm.sock, "block:              2030-01-01T22:30:00Z ", timeout=8.0)

                # Step 1: close 22:30 (unpriced peak), set rates, accrue into 23:00 (priced peak).
                assert run_ctrl(dm.sock, "mock clock=2030-01-01T23:05:00Z").startswith("OK")
                wait_ctrl_status(dm.sock, "backfill_pending:   1 (oldest 2030-01-01T22:30:00Z)")

                # Set rates before 23:00 closes (HA tariff automation behavior).
                c, _ = esphome_connect_and_subscribe(dm.port, dm.psk)
                c.send(esp.NUMBER_CMD, esp.f_fixed32(1, esp.KEY_PEAK_RATE) + esp.f_float(2, 0.30))
                c.send(esp.NUMBER_CMD, esp.f_fixed32(1, 0x1081) + esp.f_float(2, 0.07))
                c.close()
                wait_ctrl_status(dm.sock, "off_peak_rate:      0.0700 GBP/kWh")
                wait_ctrl_status(dm.sock, "block:              2030-01-01T23:00:00Z ", timeout=8.0)

                # Advance across 23:30 (off-peak starts), 00:00 (:00 off-peak), 00:30 (:30 off-peak), 01:05.
                for next_wall, expected_pending, next_block in [
                    ("2030-01-01T23:35:00Z", "backfill_pending:   2", "2030-01-01T23:30:00Z "),
                    ("2030-01-02T00:05:00Z", "backfill_pending:   3", "2030-01-02T00:00:00Z "),
                    ("2030-01-02T00:35:00Z", "backfill_pending:   4", "2030-01-02T00:30:00Z "),
                ]:
                    assert run_ctrl(dm.sock, f"mock clock={next_wall}").startswith("OK")
                    wait_ctrl_status(dm.sock, expected_pending)
                    wait_ctrl_status(dm.sock, f"block:              {next_block}", timeout=8.0)

                assert run_ctrl(dm.sock, "off").startswith("OK")
                assert run_ctrl(dm.sock, "mock clock=2030-01-02T01:05:00Z").startswith("OK")
                wait_ctrl_status(dm.sock, "backfill_pending:   5 (oldest 2030-01-01T22:30:00Z)")

                # HA reconnects after outage and drains all 5 blocks.
                drained = drain_backfill_via_esphome(dm.port, dm.psk, ha.url, tf)
                self.assertEqual(len(drained), 5)
                # Compute expected hourly sums directly from drained v1 payloads (comparing exact merged hours).
                want_energy = {"off-peak": {}, "peak": {}}
                want_cost = {"off-peak": {}, "peak": {}}
                for raw in drained:
                    b = bf.parse_block_payload(raw)
                    h = b.start_dt.replace(minute=0, second=0).strftime("%Y-%m-%dT%H:%M:%SZ")
                    want_energy[b.band][h] = round(want_energy[b.band].get(h, 0.0) + b.kwh, 6)
                    if b.priced:
                        want_cost[b.band][h] = round(want_cost[b.band].get(h, 0.0) + b.cost, 4)

                def assert_changes_close(stat_id: str, want: dict[str, float], tol: float) -> None:
                    got = ha.hourly_changes(stat_id)
                    self.assertEqual(got.keys(), want.keys(), stat_id)
                    for hr in want:
                        self.assertAlmostEqual(got[hr], want[hr], delta=tol, msg=f"{stat_id} @ {hr}")

                assert_changes_close("ev_zero:off_peak_energy", want_energy["off-peak"], 2e-6)
                assert_changes_close("ev_zero:peak_energy", want_energy["peak"], 2e-6)
                assert_changes_close("ev_zero:off_peak_cost", want_cost["off-peak"], 2e-4)
                # 22:30 was unpriced: no peak_cost row at 22:00Z, only at 23:00Z.
                assert_changes_close("ev_zero:peak_cost", want_cost["peak"], 2e-4)
                self.assertNotIn("2030-01-01T22:00:00Z", want_cost["peak"])

                # Verify clean shutdown writes all confirmations and reload shows 0 pending.
                self.assertEqual(dm.stop(), 0)
                dm2 = DaemonProcess(d, free_port(), dm.psk)
                dm2.start("2030-01-02T01:10:00Z")
                wait_ctrl_status(dm2.sock, "backfill_pending:   0")
                self.assertEqual(dm2.stop(), 0)
            finally:
                dm.stop()
                ha.close()

    def test_mid_transfer_crash_retry_idempotent(self):
        # A3-2 / F3-4: crash after importing block 1 before confirming, then restart and drain all.
        with tempfile.TemporaryDirectory() as d:
            ha = MockHAWebSocketServer()
            tf = self._write_secrets(d)
            e1 = "2030-01-02T00:00:00Z 2.000000 off-peak 0.0700 0.1400 s -"
            e2 = "2030-01-02T00:30:00Z 1.500000 off-peak 0.0700 0.1050 s -"
            st = (
                "version=1\nmode=Off\ncost_off_peak_kwh=3.500000\ncost_off_peak=0.2450\n"
                "cost_last_block=1893544200\n"
            )
            self._seed(d, st, [e1, e2])
            dm = DaemonProcess(d, free_port(), os.urandom(32))
            psk = dm.psk
            try:
                dm.start("2030-01-02T01:05:00Z")
                c, states = esphome_connect_and_subscribe(dm.port, psk)
                payload1 = next_backfill_payload(c, states)
                self.assertTrue(payload1.startswith("v1 2030-01-02T00:00:00Z "))
                res = run_helper_script(payload1, ha.url, tf)
                self.assertEqual(res.returncode, 0, res.stderr)
                c.close()
                # Crash / restart WITHOUT sending confirm_blocks!
                self.assertEqual(dm.stop(), 0)

                dm2 = DaemonProcess(d, free_port(), psk)
                try:
                    dm2.start("2030-01-02T01:10:00Z")
                    drained = drain_backfill_via_esphome(dm2.port, psk, ha.url, tf)
                    self.assertEqual(len(drained), 2)
                    self.assertTrue(drained[0].startswith("v1 2030-01-02T00:00:00Z "))
                    self.assertTrue(drained[1].startswith("v1 2030-01-02T00:30:00Z "))
                    # Zero double counting: merged 00:00 + 00:30 equals exact 3.5 kWh / £0.245.
                    self.assertEqual(ha.hourly_changes("ev_zero:off_peak_energy"), {"2030-01-02T00:00:00Z": 3.5})
                    self.assertEqual(ha.hourly_changes("ev_zero:off_peak_cost"), {"2030-01-02T00:00:00Z": 0.245})
                finally:
                    dm2.stop()
            finally:
                ha.close()

    def test_second_outage_no_replay(self):
        # F3-4: confirmed blocks from outage 1 are never re-offered after outage 2 + restart.
        with tempfile.TemporaryDirectory() as d:
            ha = MockHAWebSocketServer()
            tf = self._write_secrets(d)
            e1 = "2030-01-02T00:00:00Z 2.000000 off-peak 0.0700 0.1400 s -"
            e2 = "2030-01-02T01:00:00Z 1.000000 peak 0.3000 0.3000 - -"
            st = (
                "version=1\nmode=Off\ncost_off_peak_kwh=2.000000\ncost_peak_kwh=1.000000\n"
                "cost_off_peak=0.1400\ncost_peak=0.3000\ncost_last_block=1893546000\n"
            )
            self._seed(d, st, [e1, e2])
            dm = DaemonProcess(d, free_port(), os.urandom(32))
            psk = dm.psk
            try:
                dm.start("2030-01-02T01:35:00Z")
                drained1 = drain_backfill_via_esphome(dm.port, psk, ha.url, tf)
                self.assertEqual(len(drained1), 2)
                self.assertEqual(dm.stop(), 0)

                # Simulate second outage appending 1 new unconfirmed entry to the existing log + totals.
                with open(os.path.join(d, "halfhour.log"), "a") as f:
                    f.write("2030-01-02T02:00:00Z 4.000000 off-peak 0.0700 0.2800 s -\n")
                with open(os.path.join(d, "state"), "w") as f:
                    f.write(
                        "version=1\nmode=Off\ncost_off_peak_kwh=6.000000\ncost_peak_kwh=1.000000\n"
                        "cost_off_peak=0.4200\ncost_peak=0.3000\ncost_last_block=1893549600\n"
                    )

                ha.import_calls.clear()
                dm2 = DaemonProcess(d, free_port(), psk)
                try:
                    dm2.start("2030-01-02T02:35:00Z")
                    drained2 = drain_backfill_via_esphome(dm2.port, psk, ha.url, tf)
                    self.assertEqual(len(drained2), 1)
                    self.assertTrue(drained2[0].startswith("v1 2030-01-02T02:00:00Z "))
                    self.assertEqual(len(ha.import_calls), 2)  # energy + cost for 02:00 only
                    self.assertAlmostEqual(ha.hourly_changes("ev_zero:off_peak_energy")["2030-01-02T02:00:00Z"], 4.0)
                    self.assertAlmostEqual(ha.hourly_changes("ev_zero:off_peak_cost")["2030-01-02T02:00:00Z"], 0.28)
                finally:
                    dm2.stop()
            finally:
                ha.close()

    def test_failed_ha_import_not_confirmed(self):
        # F3-2: if HA fails recorder/import_statistics, helper exits non-zero and charger keeps block.
        with tempfile.TemporaryDirectory() as d:
            ha = MockHAWebSocketServer()
            ha.fail_imports = 1
            tf = self._write_secrets(d)
            e1 = "2030-01-02T00:00:00Z 2.000000 off-peak 0.0700 0.1400 s -"
            st = "version=1\nmode=Off\ncost_off_peak_kwh=2.000000\ncost_off_peak=0.1400\ncost_last_block=1893542400\n"
            self._seed(d, st, [e1])
            dm = DaemonProcess(d, free_port(), os.urandom(32))
            try:
                dm.start("2030-01-02T00:35:00Z")
                c, states = esphome_connect_and_subscribe(dm.port, dm.psk)
                payload = next_backfill_payload(c, states)
                c.close()
                bad = run_helper_script(payload, ha.url, tf)
                self.assertNotEqual(bad.returncode, 0)
                wait_ctrl_status(dm.sock, "backfill_pending:   1 (oldest 2030-01-02T00:00:00Z)")

                # Recovery succeeds and drains queue.
                drained = drain_backfill_via_esphome(dm.port, dm.psk, ha.url, tf)
                self.assertEqual(len(drained), 1)
            finally:
                dm.stop()
                ha.close()

    def test_retention_3m_confirmed_6m_unconfirmed(self):
        # A3-3: 3-month confirmed and 6-month unconfirmed retention sweep preserves totals.
        with tempfile.TemporaryDirectory() as d:
            # Mock clock: 2026-06-01T12:00:00Z
            entries = [
                # Confirmed 1m ago, but started >6m ago (2025-11-30) -> DROPPED
                "2025-11-30T10:00:00Z 1.000000 off-peak 0.0700 0.0700 s 2026-05-01T12:00:00Z",
                # Unconfirmed >6m ago (2025-11-30T10:30Z) -> DROPPED
                "2025-11-30T10:30:00Z 1.000000 off-peak 0.0700 0.0700 s -",
                # Confirmed >3m ago (2026-02-28) before any unconfirmed entry -> DROPPED
                "2026-02-24T10:00:00Z 1.000000 off-peak 0.0700 0.0700 s 2026-02-28T12:00:00Z",
                # Unconfirmed <6m ago (2026-02-25T10:00Z) -> KEPT
                "2026-02-25T10:00:00Z 2.000000 off-peak 0.0700 0.1400 s -",
                # Confirmed <3m ago (2026-03-02) -> KEPT
                "2026-02-25T10:30:00Z 1.500000 off-peak 0.0700 0.1050 s 2026-03-02T12:00:00Z",
            ]
            st = "version=1\nmode=Off\ncost_off_peak_kwh=6.500000\ncost_off_peak=0.4550\ncost_last_block=1772015400\n"
            self._seed(d, st, entries)
            dm = DaemonProcess(d, free_port(), os.urandom(32))
            try:
                dm.start("2026-06-01T12:00:00Z")
                status = wait_ctrl_status(dm.sock, "halfhour_log:       2 entries, 0 waiting")
                self.assertIn("backfill_pending:   1 (oldest 2026-02-25T10:00:00Z)", status)
                self.assertIn("energy_off_peak:    6.500 kWh", status)
                self.assertEqual(dm.stop(), 0)
                with open(os.path.join(d, "halfhour.log")) as f:
                    lines = [ln.strip() for ln in f if ln.strip() and not ln.startswith("#")]
                self.assertEqual(len(lines), 2)
                self.assertTrue(lines[0].startswith("2026-02-25T10:00:00Z"))
                self.assertTrue(lines[1].startswith("2026-02-25T10:30:00Z"))
            finally:
                dm.stop()


def main():
    global BINARY_PATH
    ap = argparse.ArgumentParser(description=__doc__.split("\n")[0], add_help=False)
    ap.add_argument("--binary", default="build/host/ev-zero", help="Path to ev-zero host binary")
    args, rest = ap.parse_known_args()
    BINARY_PATH = args.binary
    suite = unittest.defaultTestLoader.loadTestsFromModule(sys.modules[__name__])
    runner = unittest.TextTestRunner(verbosity=2)
    res = runner.run(suite)
    sys.exit(0 if res.wasSuccessful() else 1)


if __name__ == "__main__":
    main()

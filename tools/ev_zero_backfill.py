#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Home Assistant history backfill helper for EV-Zero (SPEC §8.10.6).

Reads one v1 payload emitted by EV-Zero's Next Backfill Block entity (0x2028), connects to
Home Assistant's built-in recorder WebSocket API (/api/websocket) using only the Python 3 standard
library, writes cumulative energy (and cost when priced) into dedicated external statistics series
(source:<band>_energy, source:<band>_cost), waits for Home Assistant to persist the row, prints
the block start timestamp on stdout, and exits 0.
"""
import argparse
import base64
from dataclasses import dataclass
from datetime import datetime, timedelta, timezone
import hashlib
import json
import math
import os
import re
import socket
import ssl
import struct
import sys
import time
import urllib.parse

WS_GUID = b"258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
MAX_WS_MESSAGE_BYTES = 16 << 20
SOURCE_RE = re.compile(r"^[a-z0-9_]+$")
BLOCK_RE = re.compile(
    r"^v1 "
    r"([0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:(00|30):00Z) "
    r"([0-9]+\.[0-9]{6}) "
    r"(off-peak|peak) "
    r"(-|[0-9]+\.[0-9]{4}) "
    r"(-|[0-9]+\.[0-9]{4}) "
    r"(-|[sdcu]+) "
    r"([0-9]+\.[0-9]{6}) "
    r"([0-9]+\.[0-9]{6}) "
    r"([0-9]+\.[0-9]{4}) "
    r"([0-9]+\.[0-9]{4}) "
    r"([A-Z]{3})$"
)


class BackfillError(Exception):
    pass


@dataclass(frozen=True)
class BackfillBlock:
    start_str: str
    start_dt: datetime
    kwh: float
    band: str
    priced: bool
    rate: float
    cost: float
    flags: str
    sum_off_peak_kwh: float
    sum_peak_kwh: float
    sum_off_peak_cost: float
    sum_peak_cost: float
    currency: str


@dataclass(frozen=True)
class TargetSeries:
    statistic_id: str
    name: str
    unit_class: str | None
    unit_of_measurement: str
    decimals: int
    delta: float
    target_sum: float


def validate_flags(flags: str) -> bool:
    if flags == "-":
        return True
    order = "sdcu"
    prev = -1
    for ch in flags:
        idx = order.find(ch)
        if idx <= prev:
            return False
        prev = idx
    return True


def parse_block_payload(raw: str) -> BackfillBlock:
    m = BLOCK_RE.fullmatch(raw.strip())
    if not m:
        raise BackfillError(f"invalid v1 backfill payload: {raw!r}")
    start_str = m.group(1)
    try:
        start_dt = datetime.strptime(start_str, "%Y-%m-%dT%H:%M:%SZ").replace(tzinfo=timezone.utc)
    except ValueError as e:
        raise BackfillError(f"invalid block timestamp {start_str!r}: {e}") from e
    rate_s, cost_s, flags = m.group(5), m.group(6), m.group(7)
    if (rate_s == "-") != (cost_s == "-"):
        raise BackfillError("rate and cost must both be '-' or both be numbers")
    if not validate_flags(flags):
        raise BackfillError(f"invalid flags {flags!r}")
    priced = rate_s != "-"
    kwh = float(m.group(3))
    rate = float(rate_s) if priced else 0.0
    cost = float(cost_s) if priced else 0.0
    sum_off_peak_kwh = float(m.group(8))
    sum_peak_kwh = float(m.group(9))
    sum_off_peak_cost = float(m.group(10))
    sum_peak_cost = float(m.group(11))
    if not all(
        math.isfinite(x)
        for x in (kwh, rate, cost, sum_off_peak_kwh, sum_peak_kwh, sum_off_peak_cost, sum_peak_cost)
    ):
        raise BackfillError(f"non-finite numeric value in v1 backfill payload: {raw!r}")
    return BackfillBlock(
        start_str=start_str,
        start_dt=start_dt,
        kwh=kwh,
        band=m.group(4),
        priced=priced,
        rate=rate,
        cost=cost,
        flags=flags,
        sum_off_peak_kwh=sum_off_peak_kwh,
        sum_peak_kwh=sum_peak_kwh,
        sum_off_peak_cost=sum_off_peak_cost,
        sum_peak_cost=sum_peak_cost,
        currency=m.group(12),
    )


def validate_source(source: str) -> str:
    if not SOURCE_RE.fullmatch(source) or source == "recorder":
        raise BackfillError(f"invalid --source {source!r}: must match ^[a-z0-9_]+$ and must not be 'recorder'")
    return source


def _unquote_yaml_scalar(val: str) -> str:
    s = val.lstrip()
    if not s:
        return ""
    if s[0] in ("'", '"'):
        q = s[0]
        out = []
        i = 1
        while i < len(s):
            ch = s[i]
            if q == '"' and ch == "\\" and i + 1 < len(s):
                out.append(s[i + 1])
                i += 2
                continue
            if q == "'" and ch == "'" and i + 1 < len(s) and s[i + 1] == "'":
                out.append("'")
                i += 2
                continue
            if ch == q:
                rest = s[i + 1 :].strip()
                if rest and not rest.startswith("#"):
                    raise BackfillError(f"unexpected trailing characters after quoted token: {rest!r}")
                return "".join(out)
            out.append(ch)
            i += 1
        raise BackfillError("unterminated quoted value in token file")
    for i, ch in enumerate(s):
        if ch == "#" and (i == 0 or s[i - 1].isspace()):
            return s[:i].rstrip()
    return s.strip()


def load_token(token_file: str, token_key: str) -> str:
    env_tok = os.environ.get("EV_ZERO_HA_TOKEN", "").strip()
    if env_tok:
        return env_tok
    try:
        with open(token_file, "r", encoding="utf-8-sig") as f:
            text = f.read()
    except OSError as e:
        raise BackfillError(f"cannot read token file {token_file}: {e}") from e

    lines = text.splitlines()
    yaml_pair_re = re.compile(r"^\s*(['\"]?)([A-Za-z0-9_.-]+)\1\s*:(?:\s+(.*)|\s*)$")
    has_yaml_mapping = any(
        yaml_pair_re.match(ln)
        for ln in lines
        if ln.strip() and not ln.lstrip().startswith("#")
    )
    if has_yaml_mapping:
        for ln in lines:
            stripped = ln.strip()
            if not stripped or stripped.startswith("#"):
                continue
            m = yaml_pair_re.match(ln)
            if m and m.group(2) == token_key:
                tok = _unquote_yaml_scalar(m.group(3) or "")
                if not tok:
                    raise BackfillError(f"empty token for key {token_key!r} in {token_file}")
                return tok
        raise BackfillError(f"key {token_key!r} not found in YAML token file {token_file}")

    raw = text.strip()
    if not raw or "\n" in raw or "\r" in raw:
        raise BackfillError(f"invalid plain token file {token_file}")
    return raw


def parse_stat_start(val) -> float:
    if isinstance(val, (int, float)):
        v = float(val)
        return v / 1000.0 if v >= 1e11 else v
    if isinstance(val, str):
        s = val[:-1] + "+00:00" if val.endswith("Z") else val
        return datetime.fromisoformat(s).astimezone(timezone.utc).timestamp()
    raise BackfillError(f"unsupported statistic start value: {val!r}")


def build_target_series(block: BackfillBlock, source: str, prefix: str) -> list[TargetSeries]:
    if block.band == "off-peak":
        out = [
            TargetSeries(
                statistic_id=f"{source}:off_peak_energy",
                name=f"{prefix} Off-Peak Energy",
                unit_class="energy",
                unit_of_measurement="kWh",
                decimals=6,
                delta=block.kwh,
                target_sum=block.sum_off_peak_kwh,
            )
        ]
        if block.priced:
            out.append(
                TargetSeries(
                    statistic_id=f"{source}:off_peak_cost",
                    name=f"{prefix} Off-Peak Cost",
                    unit_class=None,
                    unit_of_measurement=block.currency,
                    decimals=4,
                    delta=block.cost,
                    target_sum=block.sum_off_peak_cost,
                )
            )
        return out

    out = [
        TargetSeries(
            statistic_id=f"{source}:peak_energy",
            name=f"{prefix} Peak Energy",
            unit_class="energy",
            unit_of_measurement="kWh",
            decimals=6,
            delta=block.kwh,
            target_sum=block.sum_peak_kwh,
        )
    ]
    if block.priced:
        out.append(
            TargetSeries(
                statistic_id=f"{source}:peak_cost",
                name=f"{prefix} Peak Cost",
                unit_class=None,
                unit_of_measurement=block.currency,
                decimals=4,
                delta=block.cost,
                target_sum=block.sum_peak_cost,
            )
        )
    return out


class WSClient:
    """Minimal RFC 6455 WebSocket client over stdlib socket/ssl."""

    def __init__(self, url: str, io_timeout: float = 10.0, insecure: bool = False):
        parsed = urllib.parse.urlparse(url)
        scheme = parsed.scheme.lower()
        if scheme in ("http", "ws"):
            use_tls = False
            default_port = 80
        elif scheme in ("https", "wss"):
            use_tls = True
            default_port = 443
        else:
            raise BackfillError(f"unsupported URL scheme in {url!r}")
        if not parsed.hostname:
            raise BackfillError(f"missing host in URL {url!r}")
        host = parsed.hostname
        port = parsed.port or default_port
        path = parsed.path or "/api/websocket"
        if parsed.query:
            path += "?" + parsed.query

        raw_sock = socket.create_connection((host, port), timeout=io_timeout)
        self.sock = raw_sock
        self._buf = bytearray()
        self._closed = False
        self._next_id = 1
        try:
            raw_sock.settimeout(io_timeout)
            if use_tls:
                ctx = ssl.create_default_context()
                if insecure:
                    ctx.check_hostname = False
                    ctx.verify_mode = ssl.CERT_NONE
                self.sock = ctx.wrap_socket(raw_sock, server_hostname=host)
                self.sock.settimeout(io_timeout)
            self._handshake(host, port, default_port, path)
        except BaseException:
            self._closed = True
            for s in (getattr(self, "sock", None), raw_sock):
                if s is not None:
                    try:
                        s.close()
                    except OSError:
                        pass
            raise

    def _handshake(self, host: str, port: int, default_port: int, path: str) -> None:
        ws_key = base64.b64encode(os.urandom(16)).decode("ascii")
        host_hdr = f"[{host}]" if ":" in host else host
        if port != default_port:
            host_hdr = f"{host_hdr}:{port}"
        req = (
            f"GET {path} HTTP/1.1\r\n"
            f"Host: {host_hdr}\r\n"
            f"Upgrade: websocket\r\n"
            f"Connection: Upgrade\r\n"
            f"Sec-WebSocket-Key: {ws_key}\r\n"
            f"Sec-WebSocket-Version: 13\r\n\r\n"
        ).encode("ascii")
        self.sock.sendall(req)

        raw = bytearray()
        while b"\r\n\r\n" not in raw:
            chunk = self.sock.recv(4096)
            if not chunk:
                raise BackfillError("connection closed during WebSocket upgrade")
            raw.extend(chunk)
            if len(raw) > 65536:
                raise BackfillError("HTTP upgrade response too large")
        sep = raw.index(b"\r\n\r\n")
        head = raw[:sep].decode("latin-1")
        self._buf.extend(raw[sep + 4 :])

        lines = head.split("\r\n")
        status_parts = lines[0].split(None, 2) if lines else []
        if len(status_parts) < 2 or not status_parts[0].startswith("HTTP/1.") or status_parts[1] != "101":
            raise BackfillError(f"WebSocket upgrade rejected: {lines[0] if lines else ''!r}")
        headers = {}
        for ln in lines[1:]:
            if ":" in ln:
                k, v = ln.split(":", 1)
                headers[k.strip().lower()] = v.strip()
        expected = base64.b64encode(hashlib.sha1(ws_key.encode("ascii") + WS_GUID).digest()).decode("ascii")
        if headers.get("sec-websocket-accept") != expected:
            raise BackfillError("invalid Sec-WebSocket-Accept from server")

    def close(self) -> None:
        if not self._closed:
            self._closed = True
            try:
                self._send_frame(0x8, struct.pack("!H", 1000))
            except OSError:
                pass
        try:
            self.sock.close()
        except OSError:
            pass

    def _recv_exact(self, n: int) -> bytes:
        while len(self._buf) < n:
            chunk = self.sock.recv(max(4096, n - len(self._buf)))
            if not chunk:
                raise BackfillError("unexpected EOF from WebSocket server")
            self._buf.extend(chunk)
        out = bytes(self._buf[:n])
        del self._buf[:n]
        return out

    def _send_frame(self, opcode: int, payload: bytes) -> None:
        mask = os.urandom(4)
        length = len(payload)
        hdr = bytearray([0x80 | (opcode & 0x0F)])
        if length < 126:
            hdr.append(0x80 | length)
        elif length <= 0xFFFF:
            hdr.append(0x80 | 126)
            hdr.extend(struct.pack("!H", length))
        else:
            hdr.append(0x80 | 127)
            hdr.extend(struct.pack("!Q", length))
        hdr.extend(mask)
        masked = bytes(b ^ mask[i % 4] for i, b in enumerate(payload))
        self.sock.sendall(bytes(hdr) + masked)

    def _recv_frame(self) -> tuple[bool, int, bytes]:
        b1, b2 = self._recv_exact(2)
        fin = bool(b1 & 0x80)
        opcode = b1 & 0x0F
        masked = bool(b2 & 0x80)
        length = b2 & 0x7F
        if length == 126:
            length = struct.unpack("!H", self._recv_exact(2))[0]
        elif length == 127:
            length = struct.unpack("!Q", self._recv_exact(8))[0]
        if length > MAX_WS_MESSAGE_BYTES:
            raise BackfillError(f"WebSocket frame too large ({length} bytes)")
        mask_key = self._recv_exact(4) if masked else b""
        payload = self._recv_exact(length)
        if masked:
            payload = bytes(b ^ mask_key[i % 4] for i, b in enumerate(payload))
        return fin, opcode, payload

    def send_text(self, text: str) -> None:
        self._send_frame(0x1, text.encode("utf-8"))

    def recv_text(self) -> str:
        fragments: list[bytes] = []
        total = 0
        in_message = False
        while True:
            fin, opcode, payload = self._recv_frame()
            if opcode == 0x9:  # Ping
                self._send_frame(0xA, payload[:125])
                continue
            if opcode == 0xA:  # Pong
                continue
            if opcode == 0x8:  # Close
                self._closed = True
                raise BackfillError("WebSocket server closed connection")
            if opcode == 0x0:
                if not in_message:
                    raise BackfillError("unexpected WebSocket continuation frame")
            elif opcode in (0x1, 0x2):
                if in_message:
                    raise BackfillError("interleaved WebSocket data frame")
                in_message = True
            else:
                raise BackfillError(f"unsupported WebSocket opcode 0x{opcode:x}")

            total += len(payload)
            if total > MAX_WS_MESSAGE_BYTES:
                raise BackfillError(f"WebSocket message exceeds {MAX_WS_MESSAGE_BYTES} bytes")
            fragments.append(payload)
            if fin:
                return b"".join(fragments).decode("utf-8")

    def recv_json(self) -> dict:
        return json.loads(self.recv_text())

    def send_json(self, obj: dict) -> None:
        self.send_text(json.dumps(obj, separators=(",", ":")))

    def authenticate(self, token: str) -> None:
        msg = self.recv_json()
        if msg.get("type") != "auth_required":
            raise BackfillError(f"expected auth_required, got {msg!r}")
        self.send_json({"type": "auth", "access_token": token})
        reply = self.recv_json()
        if reply.get("type") != "auth_ok":
            raise BackfillError(f"Home Assistant WebSocket auth failed: {reply!r}")

    def call(self, msg_type: str, **fields):
        mid = self._next_id
        self._next_id += 1
        req = {"id": mid, "type": msg_type, **fields}
        self.send_json(req)
        while True:
            msg = self.recv_json()
            if msg.get("id") != mid:
                continue
            if not msg.get("success", False):
                raise BackfillError(f"{msg_type} failed: {msg.get('error') or msg}")
            return msg.get("result")


def compute_prior_window(hour_start: datetime) -> datetime:
    """Returns month start minus 3 days so hourly queries cover current month & all TZ boundaries."""
    return hour_start.replace(day=1, hour=0, minute=0, second=0, microsecond=0) - timedelta(days=3)


def has_prior_statistics(ws: WSClient, stat_id: str, hour_start: datetime) -> bool:
    hour_epoch = hour_start.timestamp()
    window_start = compute_prior_window(hour_start)
    window_epoch = window_start.timestamp()

    res = ws.call(
        "recorder/statistics_during_period",
        start_time=window_start.isoformat(),
        end_time=hour_start.isoformat(),
        statistic_ids=[stat_id],
        period="hour",
        types=["sum"],
    ) or {}
    for row in res.get(stat_id) or []:
        if row.get("start") is not None and parse_stat_start(row["start"]) < hour_epoch - 1e-6:
            return True

    epoch = datetime(1970, 1, 1, tzinfo=timezone.utc)
    if window_start > epoch:
        res_m = ws.call(
            "recorder/statistics_during_period",
            start_time=epoch.isoformat(),
            end_time=window_start.isoformat(),
            statistic_ids=[stat_id],
            period="month",
            types=["sum"],
        ) or {}
        for row in res_m.get(stat_id) or []:
            if row.get("start") is not None and parse_stat_start(row["start"]) < window_epoch - 1e-6:
                return True
    return False


def backfill_block(
    block: BackfillBlock,
    url: str,
    token: str,
    source: str,
    name_prefix: str,
    verify_timeout: float,
    io_timeout: float,
    insecure: bool,
) -> None:
    targets = build_target_series(block, source, name_prefix)
    hour_start = block.start_dt.replace(minute=0, second=0, microsecond=0)
    hour_end = hour_start + timedelta(hours=1)
    hour_epoch = hour_start.timestamp()

    ws = WSClient(url, io_timeout=io_timeout, insecure=insecure)
    try:
        ws.authenticate(token)
        for s in targets:
            stats = []
            if not has_prior_statistics(ws, s.statistic_id, hour_start):
                base_val = round(max(0.0, s.target_sum - s.delta), s.decimals)
                stats.append(
                    {
                        "start": (hour_start - timedelta(hours=1)).isoformat(),
                        "state": base_val,
                        "sum": base_val,
                    }
                )
            val = round(s.target_sum, s.decimals)
            stats.append({"start": hour_start.isoformat(), "state": val, "sum": val})

            ws.call(
                "recorder/import_statistics",
                metadata={
                    "has_sum": True,
                    "mean_type": 0,
                    "name": s.name,
                    "source": source,
                    "statistic_id": s.statistic_id,
                    "unit_class": s.unit_class,
                    "unit_of_measurement": s.unit_of_measurement,
                },
                stats=stats,
            )

        # Wait until Home Assistant's asynchronous ImportStatisticsTask persists all target rows.
        stat_ids = [s.statistic_id for s in targets]
        deadline = time.monotonic() + max(0.0, verify_timeout)
        while True:
            res = ws.call(
                "recorder/statistics_during_period",
                start_time=hour_start.isoformat(),
                end_time=hour_end.isoformat(),
                statistic_ids=stat_ids,
                period="hour",
                types=["sum"],
            ) or {}
            verified = True
            for s in targets:
                tol = 1.5 * (10.0 ** (-s.decimals))
                rows = res.get(s.statistic_id) or []
                matched = False
                for row in rows:
                    if row.get("start") is None or row.get("sum") is None:
                        continue
                    if abs(parse_stat_start(row["start"]) - hour_epoch) <= 1.0:
                        if abs(float(row["sum"]) - s.target_sum) <= tol:
                            matched = True
                            break
                if not matched:
                    verified = False
                    break
            if verified:
                return
            if time.monotonic() >= deadline:
                raise BackfillError(
                    f"timed out after {verify_timeout:.1f}s waiting for Home Assistant recorder persistence at {hour_start.isoformat()}"
                )
            time.sleep(min(0.1, max(0.01, deadline - time.monotonic())))
    finally:
        ws.close()


def main(argv=None) -> int:
    ap = argparse.ArgumentParser(description=__doc__.split("\n")[0])
    ap.add_argument("--block", required=True, help="v1 payload line from Next Backfill Block")
    ap.add_argument("--url", default="ws://127.0.0.1:8123/api/websocket", help="Home Assistant WebSocket URL")
    ap.add_argument("--token-file", default="/config/secrets.yaml", help="YAML secrets file or plain token file")
    ap.add_argument("--token-key", default="ev_zero_ha_token", help="YAML key inside --token-file")
    ap.add_argument("--source", default="ev_zero", help="External statistic source prefix (default: ev_zero)")
    ap.add_argument("--name-prefix", default="EV Charger", help="Statistic display name prefix")
    ap.add_argument("--verify-timeout", type=float, default=10.0, help="Seconds to wait for recorder persistence")
    ap.add_argument("--io-timeout", type=float, default=10.0, help="WebSocket connect/read timeout in seconds")
    ap.add_argument("--insecure", action="store_true", help="Disable TLS certificate validation for wss://")
    args = ap.parse_args(argv)
    try:
        if not math.isfinite(args.io_timeout) or args.io_timeout <= 0:
            raise BackfillError(f"invalid --io-timeout {args.io_timeout!r}: must be > 0")
        if not math.isfinite(args.verify_timeout) or args.verify_timeout < 0:
            raise BackfillError(f"invalid --verify-timeout {args.verify_timeout!r}: must be >= 0")
        source = validate_source(args.source)
        block = parse_block_payload(args.block)
        token = load_token(args.token_file, args.token_key)
        backfill_block(
            block=block,
            url=args.url,
            token=token,
            source=source,
            name_prefix=args.name_prefix,
            verify_timeout=args.verify_timeout,
            io_timeout=args.io_timeout,
            insecure=args.insecure,
        )
    except (BackfillError, OSError, ValueError, TimeoutError) as e:
        print(f"ev_zero_backfill: {e}", file=sys.stderr)
        return 1
    print(block.start_str, flush=True)
    return 0


if __name__ == "__main__":
    sys.exit(main())

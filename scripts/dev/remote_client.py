#!/usr/bin/env python3
"""Minimal stdlib HTTP client over a local SOCKS5 proxy for testing IPv6-entry servers.

Used by dev smoke/benchmark scripts when the developer machine lacks IPv6 routing.
No third-party packages required.
"""
from __future__ import annotations

import json
import socket
import sys
import time
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
from socks5_stdio import socks5_connect  # noqa: E402


class RawResponse:
    def __init__(self, status: int, headers: dict, body: bytes, elapsed: float, truncated: bool):
        self.status = status
        self.headers = headers
        self.body = body
        self.elapsed = elapsed
        self.truncated = truncated

    def json(self):
        return json.loads(self.body.decode("utf-8"))


def raw_http(
    host: str,
    port: int,
    method: str,
    path: str,
    headers: dict | None = None,
    body: bytes | str | None = None,
    proxy: str = "127.0.0.1:10808",
    timeout: float = 30,
    read_max: int = 8 << 20,
    max_time: float | None = None,
    stream_cb=None,
) -> RawResponse:
    s = socks5_connect(proxy, host, port, timeout=timeout) if proxy and proxy.lower() != "none" else socket.create_connection((host, port), timeout=timeout)
    s.settimeout(timeout)
    hdrs = {"Host": f"[{host}]:{port}" if ":" in host else f"{host}:{port}", "Connection": "close", "User-Agent": "NanoDevTest/1.0"}
    if headers:
        hdrs.update(headers)
    body_bytes = body if isinstance(body, bytes) else (body.encode("utf-8") if isinstance(body, str) else None)
    if body_bytes is not None and "Content-Length" not in hdrs:
        hdrs["Content-Length"] = str(len(body_bytes))
    req = f"{method} {path} HTTP/1.1\r\n" + "".join(f"{k}: {v}\r\n" for k, v in hdrs.items()) + "\r\n"
    s.sendall(req.encode() + (body_bytes or b""))

    t0 = time.time()
    raw = bytearray()
    header_end = -1
    status = 0
    resp_hdrs: dict[str, str] = {}
    resp_body = bytearray()
    truncated = False
    header_sent = False

    def parse_headers() -> bool:
        nonlocal header_end, status, resp_hdrs, header_sent
        idx = raw.find(b"\r\n\r\n")
        if idx < 0:
            return False
        header_end = idx
        head = bytes(raw[:idx]).decode("latin1")
        line = head.split("\r\n")[0].split()
        status = int(line[1]) if len(line) > 1 else 0
        resp_hdrs = {}
        for ln in head.split("\r\n")[1:]:
            if ":" in ln:
                k, v = ln.split(":", 1)
                resp_hdrs[k.strip().lower()] = v.strip()
        header_sent = True
        return True

    # Read until headers available.
    try:
        while not header_sent:
            chunk = s.recv(65536)
            if not chunk:
                break
            raw.extend(chunk)
            if not parse_headers():
                if len(raw) > 256 * 1024:
                    raise RuntimeError("response header too large")
    except socket.timeout:
        pass

    if not header_sent:
        s.close()
        return RawResponse(status, resp_hdrs, bytes(raw), time.time() - t0, False)

    chunked = "chunked" in resp_hdrs.get("transfer-encoding", "").lower()
    content_length = None
    if "content-length" in resp_hdrs:
        try:
            content_length = int(resp_hdrs["content-length"])
        except ValueError:
            content_length = None

    # Seed body from bytes already read past headers, then stream remainder.
    pending = bytearray(raw[header_end + 4 :])
    out_total = 0
    chunk_buf = bytearray()

    def emit(data: bytes) -> None:
        nonlocal out_total, truncated
        if not data:
            return
        out_total += len(data)
        if stream_cb is not None:
            stream_cb(data)
        if out_total <= read_max:
            resp_body.extend(data)
        else:
            keep = max(0, read_max - (out_total - len(data)))
            resp_body.extend(data[:keep])
            truncated = True

    def consume_pending_chunked(final: bool) -> bool:
        """Process complete chunks in chunk_buf. Returns True when terminal chunk seen."""
        while True:
            eol = chunk_buf.find(b"\r\n")
            if eol < 0:
                return False
            try:
                n = int(bytes(chunk_buf[:eol]).split(b";")[0], 16)
            except ValueError:
                return False
            if len(chunk_buf) < eol + 2 + n + 2:
                return False
            if n == 0:
                # consume final CRLF
                return True
            emit(bytes(chunk_buf[eol + 2 : eol + 2 + n]))
            del chunk_buf[: eol + 2 + n + 2]
            if out_total >= read_max and read_max > 0 and max_time is None:
                # caller wants bounded read for quick test
                return True

    try:
        while True:
            if chunked:
                if pending:
                    chunk_buf.extend(pending)
                    pending.clear()
                done = consume_pending_chunked(False)
                if done:
                    break
            elif content_length is not None:
                if pending:
                    emit(bytes(pending[: max(0, content_length - out_total)]))
                    pending.clear()
                if out_total >= content_length:
                    break
            else:
                if pending:
                    emit(bytes(pending))
                    pending.clear()

            if read_max > 0 and out_total >= read_max:
                truncated = True
                break
            if max_time is not None and (time.time() - t0) > max_time:
                truncated = True
                break

            try:
                chunk = s.recv(65536)
            except socket.timeout:
                if max_time is not None:
                    truncated = True
                    break
                raise
            if not chunk:
                break
            if chunked:
                chunk_buf.extend(chunk)
            else:
                pending.extend(chunk)
    finally:
        s.close()

    if not chunked and content_length is None and max_time is None and not truncated:
        # close-delimited body fully collected
        pass
    return RawResponse(status, resp_hdrs, bytes(resp_body), time.time() - t0, truncated)


class PanelClient:
    def __init__(self, host: str, port: int, password: str, proxy: str = "127.0.0.1:10808"):
        self.host = host
        self.port = port
        self.password = password
        self.proxy = proxy
        self.cookie = ""

    def request(self, method: str, path: str, obj=None, raw_body=None, headers=None, **kw):
        hdrs = dict(headers or {})
        if self.cookie:
            hdrs["Cookie"] = f"nano_sess={self.cookie}"
        body = raw_body
        if obj is not None:
            body = json.dumps(obj, ensure_ascii=False)
            hdrs["Content-Type"] = "application/json"
        r = raw_http(self.host, self.port, method, path, headers=hdrs, body=body, proxy=self.proxy, **kw)
        return r

    def login(self) -> None:
        r = self.request("POST", "/api/login", obj={"password": self.password})
        if r.status != 200:
            raise RuntimeError(f"login failed: {r.status} {r.body[:200]}")
        # raw_http closes connection, need set-cookie from headers
        ck = r.headers.get("set-cookie", "")
        # set-cookie value may contain attributes; extract first pair
        first = ck.split(";")[0]
        if first.startswith("nano_sess="):
            self.cookie = first[len("nano_sess=") :]
        if not self.cookie:
            raise RuntimeError("login response missing nano_sess cookie")
        # Modular mode: the always-on hub has no business APIs; exec into the
        # full panel once so existing smoke/e2e suites run unchanged.
        try:
            h = self.request("GET", "/api/health", timeout=3)
            if h.status == 200 and h.json().get("mode") == "hub":
                r = self.request("POST", "/api/hub/start", obj={"module": "full"})
                if r.status != 200:
                    raise RuntimeError(f"hub start failed: {r.status} {r.body[:200]}")
                for _ in range(60):
                    time.sleep(0.5)
                    h2 = self.request("GET", "/api/health", timeout=3)
                    if h2.status == 200 and h2.json().get("mode") != "hub":
                        break
        except Exception:
            pass

    def call(self, method: str, path: str, obj=None, expect_ok: bool = True):
        r = self.request(method, path, obj=obj)
        if r.status == 401 and path != "/api/login" and self.password:
            self.login()
            r = self.request(method, path, obj=obj)
        data = {}
        try:
            data = r.json()
        except Exception:
            pass
        if expect_ok and r.status >= 400:
            raise RuntimeError(f"{method} {path} -> {r.status}: {data.get('error', r.body[:200])}")
        return r.status, data

#!/usr/bin/env python3
"""OpenSSH ProxyCommand bridge through a local SOCKS5 proxy.

Usage in ~/.ssh/config:
    ProxyCommand python /path/to/socks5_stdio.py %h %p

Environment:
    NANO_SOCKS5   SOCKS5 address in host:port form, or "none"/"off" for direct connect.
                  Defaults to 127.0.0.1:10808 (only when connecting to IPv6 targets,
                  pass NANO_SOCKS5=none if direct IPv6 works on your machine).
"""
from __future__ import annotations

import os
import socket
import struct
import sys


def socks5_connect(proxy: str, host: str, port: int, timeout: float = 15.0) -> socket.socket:
    if ":" not in proxy and not proxy.startswith("["):
        proxy = proxy + ":1080"
    phost, _, pport = proxy.rpartition(":")
    phost = phost.strip("[]")
    sock = socket.create_connection((phost, int(pport)), timeout=timeout)
    sock.settimeout(timeout)
    sock.sendall(b"\x05\x01\x00")
    resp = sock.recv(2)
    if resp != b"\x05\x00":
        raise RuntimeError(f"SOCKS5 handshake failed: {resp.hex()}")

    if ":" in host:
        atyp, addr_bytes = 4, socket.inet_pton(socket.AF_INET6, host.strip("[]"))
    else:
        try:
            addr_bytes = socket.inet_pton(socket.AF_INET, host)
            atyp = 1
        except OSError:
            atyp = 3
            addr_bytes = bytes([len(host.encode())]) + host.encode()

    sock.sendall(b"\x05\x01\x00" + bytes([atyp]) + addr_bytes + struct.pack("!H", port))
    header = sock.recv(4)
    if len(header) != 4 or header[1] != 0:
        raise RuntimeError(f"SOCKS5 CONNECT failed: {header.hex()}")
    atyp = header[3]
    if atyp == 1:
        to_read = 4
    elif atyp == 4:
        to_read = 16
    elif atyp == 3:
        to_read = sock.recv(1)[0]
    else:
        raise RuntimeError(f"SOCKS5 bad ATYP: {atyp}")
    remaining = to_read + 2
    while remaining:
        chunk = sock.recv(remaining)
        if not chunk:
            raise RuntimeError("SOCKS5 proxy closed during reply")
        remaining -= len(chunk)
    sock.settimeout(None)
    return sock


def main() -> int:
    if len(sys.argv) != 3:
        print("usage: socks5_stdio.py <host> <port>", file=sys.stderr)
        return 2
    host, port = sys.argv[1], int(sys.argv[2])
    proxy = os.environ.get("NANO_SOCKS5", "127.0.0.1:10808")
    if proxy.lower() in ("none", "off", ""):
        sock = socket.create_connection((host, port), timeout=15)
        sock.settimeout(None)
    else:
        sock = socks5_connect(proxy, host, port)

    # Use unbuffered binary streams; thread stdout copy while main loop copies stdin -> socket.
    import threading

    stdin = sys.stdin.buffer
    stdout = sys.stdout.buffer

    def pump_in() -> None:
        try:
            while True:
                data = os.read(stdin.fileno(), 65536)
                if not data:
                    break
                sock.sendall(data)
        except OSError:
            pass
        finally:
            try:
                sock.shutdown(socket.SHUT_WR)
            except OSError:
                pass

    threading.Thread(target=pump_in, daemon=True).start()
    try:
        while True:
            data = sock.recv(65536)
            if not data:
                break
            stdout.write(data)
            stdout.flush()
    except OSError:
        pass
    finally:
        sock.close()
    return 0


if __name__ == "__main__":
    raise SystemExit(main())

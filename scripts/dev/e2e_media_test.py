#!/usr/bin/env python3
"""Real-world end-to-end media test against the deployed 64MB target via public IPv6 entry.

- Parses Bilibili and YouTube through the authenticated panel API (via local SOCKS5).
- Downloads a complete live-muxed MP4 for each site to a local temp file and validates its
  MP4 container structure (ftyp/moov/track IDs/moof+mdat/mvhd duration).
- Tests partial download abort + upstream cancellation cleanup.
- Tests background save task (child process), downloads listing, Range streaming and delete.
"""
from __future__ import annotations

import json
import os
import struct
import subprocess
import sys
import tempfile
import time
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
from remote_client import PanelClient, raw_http  # noqa: E402

ENTRY = "2602:fdb7:0:aa3::2c"
PORT = 8745


class AbortDownload(Exception):
    pass


def ssh(cmd: str) -> str:
    return subprocess.check_output(["ssh", "-o", "BatchMode=yes", "nano-dal", cmd], timeout=60).decode("utf-8", "replace")


def parse_top_boxes(data: bytes, start: int = 0, end: int | None = None):
    if end is None:
        end = len(data)
    out = []
    pos = start
    while pos + 8 <= end:
        size, typ = struct.unpack(">I4s", data[pos : pos + 8])
        hdr = 8
        if size == 1:
            size = struct.unpack(">Q", data[pos + 8 : pos + 16])[0]
            hdr = 16
        elif size == 0:
            size = end - pos
        if size < hdr or pos + size > end:
            break
        out.append((typ.decode("latin1"), pos, pos + size, hdr))
        pos += size
    return out


def box_children(data: bytes, box):
    _, s, e, hdr = box
    return parse_top_boxes(data, s + hdr, e)


def validate_mp4(path: str, expect_tracks=(1, 2), expect_duration_s: float | None = None):
    data = Path(path).read_bytes()
    top = parse_top_boxes(data)
    types = [b[0] for b in top]
    assert len(top) >= 4, f"too few top-level boxes: {types}"
    assert top[0][0] == "ftyp", f"first box is {top[0][0]}"
    assert top[1][0] == "moov", f"second box is {top[1][0]}"
    moov = top[1]
    # track IDs + mvhd duration
    track_ids = []
    mvhd_dur_s = None
    mvhd_ts = None
    for ch in box_children(data, moov):
        if ch[0] == "mvhd":
            p = data[ch[1] + ch[3] : ch[2]]
            ver = p[0]
            if ver == 1:
                mvhd_ts = struct.unpack(">I", p[20:24])[0]
                dur = struct.unpack(">Q", p[24:32])[0]
            else:
                mvhd_ts = struct.unpack(">I", p[12:16])[0]
                dur = struct.unpack(">I", p[16:20])[0]
            if mvhd_ts:
                mvhd_dur_s = dur / mvhd_ts
        if ch[0] == "trak":
            for sub in box_children(data, ch):
                if sub[0] == "tkhd":
                    p = data[sub[1] + sub[3] : sub[2]]
                    if p[0] == 1:
                        tid = struct.unpack(">I", p[20:24])[0]
                    else:
                        tid = struct.unpack(">I", p[12:16])[0]
                    track_ids.append(tid)
    # fragment pairs
    pairs = 0
    mdat_bytes = 0
    i = 2
    while i < len(top):
        assert top[i][0] == "moof", f"expected moof at index {i}, got {top[i][0]}"
        assert i + 1 < len(top) and top[i + 1][0] == "mdat", "moof without following mdat"
        pairs += 1
        mdat_bytes += top[i + 1][2] - top[i + 1][1] - top[i + 1][3]
        i += 2
    info = {
        "size": len(data),
        "top_boxes": len(top),
        "tracks": track_ids,
        "mvhd_duration_s": round(mvhd_dur_s, 2) if mvhd_dur_s else None,
        "moof_mdat_pairs": pairs,
        "mdat_payload_bytes": mdat_bytes,
    }
    if expect_tracks is not None:
        assert sorted(track_ids) == sorted(expect_tracks), f"track ids {track_ids} != {list(expect_tracks)}"
    if expect_duration_s is not None and mvhd_dur_s is not None:
        assert abs(mvhd_dur_s - expect_duration_s) <= 2.5, f"duration {mvhd_dur_s}s vs expected ~{expect_duration_s}s"
    return info


def stream_to_file(c: PanelClient, page_url: str, opt_id: str, out_path: str, max_bytes: int | None = None, timeout: float = 120):
    """Download /api/dl/stream through the panel; optional max_bytes aborts mid-stream."""
    path = f"/api/dl/stream?url={_q(page_url)}&id={_q(opt_id)}"
    total = [0]
    t0 = time.time()
    f = open(out_path, "wb")

    def cb(chunk: bytes):
        f.write(chunk)
        total[0] += len(chunk)
        if max_bytes is not None and total[0] >= max_bytes:
            raise AbortDownload()

    status = 0
    hdrs = {}
    err = None
    try:
        r = raw_http(c.host, c.port, "GET", path, headers={"Cookie": f"nano_sess={c.cookie}"}, proxy=c.proxy,
                     timeout=timeout, read_max=0, stream_cb=cb)
        status, hdrs = r.status, r.headers
    except AbortDownload:
        status = 200  # aborted by us after receiving bytes
    except Exception as e:
        err = e
    finally:
        f.close()
    dt = time.time() - t0
    if err:
        raise err
    return {"status": status, "bytes": total[0], "seconds": round(dt, 2), "mbps": round(total[0] / dt / (1 << 20), 2) if dt > 0 else 0, "headers": {k: hdrs.get(k) for k in ("content-type", "content-disposition", "transfer-encoding", "content-length")}}


def _q(s: str) -> str:
    from urllib.parse import quote
    return quote(s, safe="")


def main() -> int:
    pw = ssh("sed -n 's/^NANO_ADMIN_PASSWORD=//p' /etc/nano.env | tr -d '\\r'").strip()
    c = PanelClient(ENTRY, PORT, pw)
    c.login()
    results = []
    tmpdir = tempfile.mkdtemp(prefix="nano_media_", dir=str(Path(__file__).resolve().parents[2] / "build"))

    def record(name, ok, detail):
        results.append({"test": name, "ok": bool(ok), "detail": detail})
        print(f"[{'PASS' if ok else 'FAIL'}] {name}: {json.dumps(detail, ensure_ascii=False)}")

    try:
        # ---------- Bilibili ----------
        _, bi = c.call("POST", "/api/dl/parse", obj={"url": "https://www.bilibili.com/video/BV1sFUtzoErg"})
        opts = bi.get("options", [])
        record("bilibili_parse", bool(opts), {"title": bi.get("title"), "duration": bi.get("duration_sec"), "options": [o["id"] + " | " + o["label"] for o in opts[:8]]})

        # Full mux download at lowest available mux quality (small, validates full container end-to-end)
        mux_opts = [o for o in opts if o.get("kind") == "mux"]
        if mux_opts:
            low = sorted(mux_opts, key=lambda o: o.get("quality", 0))[0]
            p = os.path.join(tmpdir, "bili_full.mp4")
            st = stream_to_file(c, bi["page_url"], low["id"], p, timeout=180)
            info = validate_mp4(p, expect_tracks=(1, 2), expect_duration_s=float(bi.get("duration_sec") or 0) or None)
            info.update(st)
            record("bilibili_live_mux_full_download", st["status"] == 200 and info["moof_mdat_pairs"] >= 2 and info["size"] > 500_000, info)

            # Highest mux quality: partial 8MB download to measure throughput, then abort -> upstream cancellation
            high = sorted(mux_opts, key=lambda o: o.get("quality", 0))[-1]
            p2 = os.path.join(tmpdir, "bili_partial.mp4")
            st2 = stream_to_file(c, bi["page_url"], high["id"], p2, max_bytes=8 << 20, timeout=90)
            time.sleep(1.5)
            _, ov = c.call("GET", "/api/overview")
            # First 512KB must already contain ftyp+moov (streaming-friendly header-first output)
            head = Path(p2).read_bytes()[:65536]
            record("bilibili_high_quality_partial_abort_cleanup",
                   st2["bytes"] >= 8 << 20 and b"ftyp" in head[:64] and b"moov" in head[:65536] and ov.get("active_jobs") == 0,
                   {**st2, "quality": high["id"], "active_jobs_after_abort": ov.get("active_jobs"), "first_64k_has_moov": b"moov" in head})

        # ---------- YouTube ----------
        _, yi = c.call("POST", "/api/dl/parse", obj={"url": "https://www.youtube.com/watch?v=dQw4w9WgXcQ"})
        yopts = yi.get("options", [])
        record("youtube_parse", bool(yopts), {"title": yi.get("title"), "duration": yi.get("duration_sec"), "options": [o["id"] + " | " + o["label"] for o in yopts[:10]]})

        # Full mux download at 144p (mux:160 ~2MB video + 3.4MB audio) -> validate complete merged MP4
        low_mux = None
        for o in yopts:
            if o.get("id") == "mux:160":
                low_mux = o
                break
        if low_mux is None:
            muxes = [o for o in yopts if o.get("kind") == "mux"]
            low_mux = sorted(muxes, key=lambda o: o.get("quality", 0))[0] if muxes else None
        if low_mux:
            p = os.path.join(tmpdir, "yt_full.mp4")
            st = stream_to_file(c, yi["page_url"], low_mux["id"], p, timeout=180)
            info = validate_mp4(p, expect_tracks=(1, 2), expect_duration_s=float(yi.get("duration_sec") or 0) or None)
            info.update(st)
            record("youtube_live_mux_full_download_144p", st["status"] == 200 and info["moof_mdat_pairs"] >= 2 and info["size"] > 1_000_000, info)

        # Highest mux quality partial 12MB -> measure throughput, abort cleanup
        y_mux = sorted([o for o in yopts if o.get("kind") == "mux"], key=lambda o: o.get("quality", 0))
        if y_mux:
            high = y_mux[-1]
            p2 = os.path.join(tmpdir, "yt_partial.mp4")
            st2 = stream_to_file(c, yi["page_url"], high["id"], p2, max_bytes=12 << 20, timeout=90)
            time.sleep(1.5)
            _, ov = c.call("GET", "/api/overview")
            head = Path(p2).read_bytes()[:65536]
            record("youtube_1080p_partial_throughput_and_abort_cleanup",
                   st2["bytes"] >= 12 << 20 and b"ftyp" in head[:64] and b"moov" in head[:65536] and ov.get("active_jobs") == 0,
                   {**st2, "quality": high["id"], "active_jobs_after_abort": ov.get("active_jobs")})

        # ---------- Background save task (child process) ----------
        if yopts:
            audio = next((o for o in yopts if o.get("kind") == "aonly"), None)
            if audio:
                _, sr = c.call("POST", "/api/dl/save", obj={"url": yi["page_url"], "opt_id": audio["id"]})
                rid = sr["run_id"]
                deadline = time.time() + 300
                st = "unknown"
                while time.time() < deadline:
                    _, rd = c.call("GET", f"/api/runs/{rid}")
                    st = rd["run"]["status"]
                    if st not in ("queued", "running"):
                        break
                    time.sleep(0.8)
                _, dl = c.call("GET", "/api/downloads")
                files = dl.get("files", [])
                m4a = next((f for f in files if f["name"].endswith(".m4a") and not f["partial"]), None)
                ok = st == "success" and m4a is not None and m4a["size"] > 500_000
                detail = {"run_status": st, "file": m4a, "peak_rss_kb": rd["run"].get("peak_rss_kb"), "duration_ms": rd["run"].get("duration_ms")}
                if m4a:
                    # Range request through downloads endpoint (206 partial)
                    r = raw_http(ENTRY, PORT, "GET", f"/api/downloads/file?name={_q(m4a['name'])}", headers={"Cookie": f"nano_sess={c.cookie}", "Range": "bytes=0-1023"}, proxy=c.proxy, read_max=4096)
                    detail["range_status"] = r.status
                    detail["range_len"] = len(r.body)
                    ok = ok and r.status == 206 and len(r.body) == 1024
                    c.call("DELETE", f"/api/downloads/file?name={_q(m4a['name'])}")
                record("youtube_background_save_child_process_and_range_download", ok, detail)
    except Exception as e:
        import traceback
        record("media_suite_exception", False, f"{type(e).__name__}: {e}\n{traceback.format_exc()}")
    finally:
        try:
            for f in os.listdir(tmpdir):
                os.remove(os.path.join(tmpdir, f))
            os.rmdir(tmpdir)
        except Exception:
            pass

    out = Path(__file__).resolve().parents[2] / "docs" / "media_e2e_result.json"
    out.write_text(json.dumps({"time": time.strftime("%Y-%m-%d %H:%M:%S"), "results": results}, ensure_ascii=False, indent=2), encoding="utf-8")
    failed = sum(1 for r in results if not r["ok"])
    print(f"\nSummary: {len(results) - failed}/{len(results)} passed -> {out}")
    return 1 if failed else 0


if __name__ == "__main__":
    sys.exit(main())

#!/usr/bin/env python3
"""Deploy & verify the C hub over the IPv6 panel (SSH is disabled on target).

Usage:
  python scripts/dev/deploy_hub_c.py --test     # upload to .hub_c.test and run port 18085 checks
  python scripts/dev/deploy_hub_c.py --install  # replace /opt/nano/nano after --test passed
"""
import argparse
import base64
import json
import os
import sys
import time
import urllib.request
from pathlib import Path

ENTRY = "http://[2602:fdb7:0:aa3::2c]:8745"
PROXY = "http://127.0.0.1:10808"
ROOT = Path(__file__).resolve().parents[2]
B64 = ROOT / "build" / "hub_c.b64"

opener = urllib.request.build_opener(urllib.request.ProxyHandler({"http": PROXY, "https": PROXY}))
COOKIE = ""


def req(method, path, obj=None, timeout=30, **kw):
    global COOKIE
    data = json.dumps(obj).encode() if obj is not None else None
    headers = {"Content-Type": "application/json", "Origin": ENTRY}
    if COOKIE:
        headers["Cookie"] = f"nano_sess={COOKIE}"
    r = urllib.request.Request(ENTRY + path, data=data, headers=headers, method=method)
    with opener.open(r, timeout=timeout) as resp:
        sc = resp.getheader("Set-Cookie", "")
        if sc.startswith("nano_sess="):
            COOKIE = sc.split(";")[0].split("=", 1)[1]
        return json.loads(resp.read().decode("utf-8", "replace"))


def term(cmd, wait=2.0, timeout=90):
    r = req("POST", "/api/terminal", {"command": cmd + "; echo ===DONE===", "timeout_sec": timeout})
    rid = r["run_id"]
    time.sleep(wait)
    log = ""
    for _ in range(30):
        lr = req("GET", f"/api/runs/{rid}/log")
        log = lr.get("text", "") if isinstance(lr, dict) else str(lr)
        if "===DONE===" in log:
            return log.replace("===DONE===", "")
        time.sleep(0.5)
    return log


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--test", action="store_true")
    ap.add_argument("--install", action="store_true")
    args = ap.parse_args()
    if not args.test and not args.install:
        ap.error("choose --test or --install")

    pw = os.environ.get("NANO_ADMIN_PASSWORD", "")
    if not pw:
        sys.exit("set NANO_ADMIN_PASSWORD in environment")
    req("POST", "/api/login", {"password": pw})
    h = req("GET", "/api/health")
    if h.get("mode") == "hub":
        req("POST", "/api/hub/start", {"module": "full"})
        time.sleep(1)
        req("POST", "/api/login", {"password": pw})

    if args.test:
        term("pkill -x hub_c.test 2>/dev/null", wait=0.5)
        data = B64.read_text().strip()
        chunks = [data[i:i+20000] for i in range(0, len(data), 20000)]
        print(f"uploading {len(data)} b64 chars in {len(chunks)} chunks ...")
        term("rm -f /opt/nano/.hub_c.b64")
        for i, c in enumerate(chunks):
            op = ">" if i == 0 else ">>"
            term(f"printf '%s' '{c}' {op} /opt/nano/.hub_c.b64", wait=1.0)
        out = term("base64 -d /opt/nano/.hub_c.b64 > /opt/nano/.hub_c.test && "
                   "chmod 755 /opt/nano/.hub_c.test && "
                   "stat -c %s /opt/nano/.hub_c.test && echo ===DONE===", wait=2.0)
        print("binary size:", out.strip())
        out = term("/opt/nano/.hub_c.test --addr 127.0.0.1:18085 --data /opt/nano/data "
                   ">/opt/nano/data/tmp/hubc.log 2>&1 & sleep 1; "
                   "curl -s http://127.0.0.1:18085/api/health; echo; echo ===DONE===", wait=2.0)
        print("health:", out.strip())
        out = term(f"curl -s -c /opt/nano/data/tmp/hubc.ck -H 'Origin: http://127.0.0.1:18085' "
                   f"-H 'Content-Type: application/json' -d '{{\"password\":\"{pw}\"}}' "
                   "http://127.0.0.1:18085/api/login; echo; "
                   "curl -s -b /opt/nano/data/tmp/hubc.ck http://127.0.0.1:18085/api/hub/state; "
                   "echo; cat /opt/nano/data/tmp/hubc.log; echo ===DONE===", wait=2.0)
        print("login+state:", out.strip())

    if args.install:
        # The terminal runner kills its process group when the command exits, and
        # rc-service restart stops the supervisor that is the terminal's parent —
        # so the restart must run detached in its own session via setsid.
        out = term("cp /opt/nano/nano /opt/nano/.nano-hub.prev && "
                   "cp /opt/nano/.hub_c.test /opt/nano/.hub_c.new && "
                   "chmod 755 /opt/nano/.hub_c.new && "
                   "setsid sh -c 'sleep 2; mv -f /opt/nano/.hub_c.new /opt/nano/nano; "
                   "rc-service nano restart >/dev/null 2>&1' </dev/null >/dev/null 2>&1 & "
                   "echo SCHEDULED", wait=1.0)
        print("install:", out.strip())
        for i in range(20):
            time.sleep(2)
            try:
                h = req("GET", "/api/health", timeout=5)
                print(f"health t+{(i+1)*2}s:", h)
                if h.get("mode") == "hub":
                    break
            except Exception as e:
                print(f"health t+{(i+1)*2}s:", type(e).__name__)
        try:
            d = req("GET", "/api/hub/state")
            print("state:", {k: d[k] for k in ("hub_rss_bytes", "cgroup_current", "cgroup_max", "active")})
        except Exception as e:
            print("state err:", e)


if __name__ == "__main__":
    main()

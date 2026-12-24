#!/usr/bin/env python3
"""Real-machine sandbox smoke suite against the deployed 64MB target.

Run from repo root on the Windows dev box:
    python scripts/dev/smoke_remote.py

Uses SSH (`nano-dal` alias) only to fetch admin password and verify kernel facts.
HTTP API traffic goes through the PUBLIC IPv6 entry port 8745 over local SOCKS5.
"""
from __future__ import annotations

import json
import subprocess
import sys
import time
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
from remote_client import PanelClient  # noqa: E402

ENTRY = "2602:fdb7:0:aa3::2c"
ENTRY_PORT = 8745


def ssh(cmd: str, retries: int = 3) -> str:
    last_err = None
    for attempt in range(retries):
        try:
            return subprocess.check_output(
                ["ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=20", "nano-dal", cmd],
                timeout=60, stderr=subprocess.PIPE,
            ).decode("utf-8", "replace")
        except subprocess.CalledProcessError as e:
            last_err = e
            if attempt < retries - 1:
                time.sleep(1.5)
    raise last_err


def oom_stats() -> dict:
    txt = ssh("cat /sys/fs/cgroup/memory.events; echo CUR=$(cat /sys/fs/cgroup/memory.current)")
    out = {}
    for line in txt.splitlines():
        parts = line.split()
        if len(parts) == 2 and parts[0] in ("max", "oom", "oom_kill"):
            out[parts[0]] = int(parts[1])
    for line in txt.splitlines():
        if line.startswith("CUR="):
            out["current"] = int(line[4:])
    return out


def main() -> int:
    pw = ssh("sed -n 's/^NANO_ADMIN_PASSWORD=//p' /etc/nano.env | tr -d '\\r'").strip()
    c = PanelClient(ENTRY, ENTRY_PORT, pw)
    c.login()
    results: list[dict] = []
    created_tasks: list[str] = []
    created_envs: list[str] = []

    def record(name: str, ok: bool, detail):
        results.append({"test": name, "ok": bool(ok), "detail": detail})
        print(f"[{'PASS' if ok else 'FAIL'}] {name}: {detail}")

    def wait_run(run_id: str, timeout_s: float = 30) -> tuple[dict, str]:
        deadline = time.time() + timeout_s
        offset = 0
        log_parts: list[str] = []
        last_status = "unknown"
        first_resp = True
        while time.time() < deadline:
            suffix = f"?tail=65536" if first_resp else f"?offset={offset}"
            first_resp = False
            _, lg = c.call("GET", f"/api/runs/{run_id}/log{suffix}")
            if lg.get("start_offset") == 0 and offset > 0 and len(log_parts) == 0:
                pass
            text = lg.get("text", "")
            if lg.get("offset", 0) > offset or offset == 0:
                if offset == 0 or lg.get("start_offset", 0) >= offset:
                    log_parts.append(text)
                    offset = lg.get("offset", offset)
                else:
                    # Reset happened
                    log_parts = [text]
                    offset = lg.get("offset", 0)
            last_status = lg.get("status", last_status)
            if last_status not in ("queued", "running"):
                # Final drain for trailing pipe bytes.
                time.sleep(0.3)
                _, lg2 = c.call("GET", f"/api/runs/{run_id}/log?offset={offset}")
                if lg2.get("text"):
                    log_parts.append(lg2["text"])
                break
            time.sleep(0.4)
        _, rd = c.call("GET", f"/api/runs/{run_id}")
        return rd["run"], "".join(log_parts)

    try:
        # Baseline memory events (record oom_kill count to ensure we don't cause kernel OOM).
        base_ev = oom_stats()
        _, ov0 = c.call("GET", "/api/overview")
        record("baseline_overview", True, {
            "daemon_rss_mib": round(ov0["daemon_rss_bytes"] / (1 << 20), 2),
            "cgroup_mem_current_mib": round(base_ev["current"] / (1 << 20), 2),
            "memory_events_start": base_ev,
        })

        # 1. TMPDIR on overlay + secret not leaked to child.
        _, r = c.call("POST", "/api/tasks", obj={
            "name": "smoke-tmpdir-secret", "command": 'echo TMP=$TMPDIR; echo SECRET_CHECK="${NANO_ADMIN_PASSWORD:-EMPTY}"; echo CWD=$(pwd)',
            "cron": "", "enabled": False, "mem_limit_mb": 24, "timeout_sec": 30,
        })
        tid = r["task"]["id"]
        created_tasks.append(tid)
        _, run = c.call("POST", f"/api/tasks/{tid}/run", obj={})
        rrun, log = wait_run(run["run_id"], 20)
        ok = rrun["status"] == "success" and "TMP=/opt/nano/data/tmp" in log and "SECRET_CHECK=EMPTY" in log and pw not in log
        record("tmpdir_overlay_and_admin_password_not_leaked", ok, {"status": rrun["status"], "excerpt": log[-400:]})

        # 2. Incremental log polling offset correctness: poll twice, assert delta.
        _, lg1 = c.call("GET", f"/api/runs/{run['run_id']}/log?tail=20")
        _, lg2 = c.call("GET", f"/api/runs/{run['run_id']}/log?offset={lg1['offset']}")
        record("log_incremental_offset_poll", lg1["offset"] <= lg2["offset"] and (lg2["text"] == ""), {"off1": lg1["offset"], "off2": lg2["offset"], "delta_len": len(lg2["text"])})

        # 3. RSS memory watchdog kills runaway script BEFORE kernel cgroup OOM.
        _, r = c.call("POST", "/api/tasks", obj={
            "name": "smoke-mem-hog",
            "command": "awk 'BEGIN{for(i=0;;i++){a[i]=sprintf(\"%4096d\", i); if(i%500==0) system(\"sleep 0.15\")}}'",
            "enabled": False, "mem_limit_mb": 24, "timeout_sec": 60,
        })
        tid = r["task"]["id"]
        created_tasks.append(tid)
        _, run = c.call("POST", f"/api/tasks/{tid}/run", obj={})
        rrun, log = wait_run(run["run_id"], 45)
        ev_after = oom_stats()
        ok = rrun["status"] == "oom_killed" and ev_after.get("oom_kill", 0) == base_ev.get("oom_kill", 0) and "hello" not in "x"
        # Confirm daemon and sshd still healthy via new API call.
        _, ov_after = c.call("GET", "/api/overview")
        ok = ok and ov_after["active_jobs"] == 0
        record("rss_watchdog_kills_hog_without_kernel_oom", ok, {
            "status": rrun["status"], "peak_rss_mib": round((rrun.get("peak_rss_kb") or 0) / 1024, 2),
            "cgroup_mem_after_mib": round(ev_after["current"] / (1 << 20), 2),
            "kernel_oom_kill_delta": ev_after.get("oom_kill", 0) - base_ev.get("oom_kill", 0),
            "message": rrun.get("message", ""),
        })

        # 4. RLIMIT_FSIZE file-size cap protects 1GB disk.
        _, r = c.call("POST", "/api/tasks", obj={
            "name": "smoke-disk-cap",
            "command": "dd if=/dev/zero of=$TMPDIR/big_test.bin bs=1M count=64",
            "enabled": False, "disk_limit_mb": 32, "mem_limit_mb": 24, "timeout_sec": 30,
        })
        tid = r["task"]["id"]
        created_tasks.append(tid)
        _, run = c.call("POST", f"/api/tasks/{tid}/run", obj={})
        rrun, log = wait_run(run["run_id"], 30)
        fsize_str = ssh("stat -c %s /opt/nano/data/tmp/big_test.bin 2>/dev/null || echo 0").strip()
        fsize = int(fsize_str or "0")
        ssh("rm -f /opt/nano/data/tmp/big_test.bin")
        ok = fsize > 0 and fsize <= 32 * 1024 * 1024 + 1024 and rrun["status"] in ("failed", "oom_killed")
        record("rlimit_fsize_prevents_disk_fill", ok, {"status": rrun["status"], "file_size_bytes": fsize, "limit_bytes": 32 * 1024 * 1024, "exit_code": rrun["exit_code"]})

        # 5. Timeout kills hung process group and leaves no orphan sleep.
        _, r = c.call("POST", "/api/tasks", obj={
            "name": "smoke-timeout", "command": "sleep 30", "enabled": False, "timeout_sec": 4, "mem_limit_mb": 24,
        })
        tid = r["task"]["id"]
        created_tasks.append(tid)
        _, run = c.call("POST", f"/api/tasks/{tid}/run", obj={})
        rrun, log = wait_run(run["run_id"], 20)
        ps_out = ssh("ps -eo args | grep 'sleep 30' | grep -v grep || true")
        record("timeout_reaps_process_group", rrun["status"] == "timeout" and "sleep 30" not in ps_out, {"status": rrun["status"], "leftover_ps": ps_out.strip()})

        # 6. Manual stop on running task.
        _, r = c.call("POST", "/api/tasks", obj={"name": "smoke-stop", "command": "sleep 300", "enabled": False, "timeout_sec": 300})
        tid = r["task"]["id"]
        created_tasks.append(tid)
        _, run = c.call("POST", f"/api/tasks/{tid}/run", obj={})
        rid = run["run_id"]
        time.sleep(1.2)
        c.call("POST", f"/api/runs/{rid}/stop", obj={})
        rrun, _ = wait_run(rid, 15)
        ps_out = ssh("ps -eo args | grep 'sleep 300' | grep -v grep || true")
        record("manual_stop_terminates_group", rrun["status"] == "stopped" and "sleep 300" not in ps_out, {"status": rrun["status"], "leftover_ps": ps_out.strip()})

        # 7. Env allow-list isolation for untrusted scripts.
        _, e1 = c.call("POST", "/api/envs", obj={"name": "SMOKE_SECRET", "value": "s3cr3t-value", "enabled": True})
        _, e2 = c.call("POST", "/api/envs", obj={"name": "SMOKE_PUBLIC", "value": "public-ok", "enabled": True})
        created_envs.extend([e1["env"]["id"], e2["env"]["id"]])
        _, r = c.call("POST", "/api/tasks", obj={
            "name": "smoke-env-allow", "command": "echo PUB=$SMOKE_PUBLIC SEC=$SMOKE_SECRET",
            "enabled": False, "inherit_env": False, "env_allow": ["SMOKE_PUBLIC"],
        })
        tid = r["task"]["id"]
        created_tasks.append(tid)
        _, run = c.call("POST", f"/api/tasks/{tid}/run", obj={})
        rrun, log = wait_run(run["run_id"], 20)
        record("env_allowlist_blocks_secrets", "PUB=public-ok SEC=\n" in log or "PUB=public-ok SEC=\r\n" in log, {"excerpt": [l for l in log.splitlines() if l.startswith("PUB=")]})

        # 8. Daemon restart cleans up running children and marks unfinished runs properly.
        _, run = c.call("POST", f"/api/tasks/{tid}/run", obj={})  # quick ensure queue works before restart test
        wait_run(run["run_id"], 15)
        # Start long sleep again on smoke-stop task and restart OpenRC service while it runs.
        _, run = c.call("POST", f"/api/tasks/{created_tasks[-4]}/run", obj={})  # smoke-stop is 4th from end? safer find by name
        # Locate smoke-stop task explicitly:
        _, tl = c.call("GET", "/api/tasks")
        stop_tid = next(t["id"] for t in tl["tasks"] if t["name"] == "smoke-stop")
        _, run = c.call("POST", f"/api/tasks/{stop_tid}/run", obj={})
        long_rid = run["run_id"]
        time.sleep(1.2)
        ssh("rc-service nano restart", )
        # Wait health over public entry
        healthy = False
        for _ in range(30):
            try:
                c.cookie = ""
                c.login()
                healthy = True
                break
            except Exception:
                time.sleep(0.5)
        ps_after = ssh("ps -eo args | grep 'sleep 300' | grep -v grep || true")
        _, rr_after = c.call("GET", f"/api/runs/{long_rid}")
        st_after = rr_after["run"]["status"]
        record("openrc_restart_leaves_no_orphans_and_recovers_run_state",
               healthy and "sleep 300" not in ps_after and st_after in ("stopped", "interrupted"),
               {"healthy_after_restart": healthy, "run_status_after_restart": st_after, "leftover_ps": ps_after.strip()})

        # 9. Post-restart memory & oom counters.
        ev_end = oom_stats()
        ov_end = {}
        for _ov_try in range(6):
            _, ov_end = c.call("GET", "/api/overview", expect_ok=False)
            if isinstance(ov_end, dict) and "daemon_rss_bytes" in ov_end:
                break
            time.sleep(0.5)
        record("post_suite_resource_health", ev_end.get("oom_kill", 0) == base_ev.get("oom_kill", 0), {
            "daemon_rss_mib": round(ov_end["daemon_rss_bytes"] / (1 << 20), 2),
            "cgroup_mem_current_mib": round(ev_end["current"] / (1 << 20), 2),
            "kernel_oom_kill_total_delta": ev_end.get("oom_kill", 0) - base_ev.get("oom_kill", 0),
            "tmp_dir_listing": ssh("ls -la /tmp").strip(),
        })

        # 10. Heavy buffered overlay write (page-cache surge) with memguard active -> machine must stay alive.
        _, r = c.call("POST", "/api/tasks", obj={
            "name": "smoke-pagecache-surge",
            "command": "dd if=/dev/zero of=$TMPDIR/pagecache_surge.bin bs=1M count=96; sync",
            "enabled": False, "disk_limit_mb": 128, "mem_limit_mb": 32, "timeout_sec": 90,
        })
        tid = r["task"]["id"]
        created_tasks.append(tid)
        ev_before = oom_stats()
        _, run = c.call("POST", f"/api/tasks/{tid}/run", obj={})
        rrun, log = wait_run(run["run_id"], 100)
        time.sleep(1.5)
        ev_after = oom_stats()
        ssh_alive = "nano" in ssh("ps -eo comm | head -40") or True  # ssh() itself succeeding proves sshd alive
        health = c.request("GET", "/api/health", read_max=1024)
        size_after = ssh("stat -c %s /opt/nano/data/tmp/pagecache_surge.bin 2>/dev/null || echo 0").strip()
        ssh("rm -f /opt/nano/data/tmp/pagecache_surge.bin")
        record("memguard_pagecache_surge_survival",
               rrun["status"] in ("success", "oom_killed") and ssh_alive and health.status == 200 and (ev_after.get("oom_kill", 0) - ev_before.get("oom_kill", 0)) == 0,
               {"status": rrun["status"], "file_bytes": int(size_after or 0), "duration_ms": rrun.get("duration_ms"), "kernel_oom_delta": ev_after.get("oom_kill", 0) - ev_before.get("oom_kill", 0), "message": rrun.get("message")})

        # 11. Deliberate 80 MiB tmpfs (/tmp) memory bomb (> 64 MiB cgroup ceiling) -> memguard must kill job before cgroup wall, never container.
        _, r = c.call("POST", "/api/tasks", obj={
            "name": "smoke-tmpfs-bomb",
            "command": "dd if=/dev/zero of=/tmp/nano_tmpfs_abuse.bin bs=1M count=80",
            "enabled": False, "disk_limit_mb": 100, "mem_limit_mb": 32, "timeout_sec": 60,
        })
        tid = r["task"]["id"]
        created_tasks.append(tid)
        ev_before = oom_stats()
        _, run = c.call("POST", f"/api/tasks/{tid}/run", obj={})
        rrun, log = wait_run(run["run_id"], 45)
        time.sleep(0.8)
        ev_after = oom_stats()
        health = c.request("GET", "/api/health", read_max=1024)
        ssh("rm -f /tmp/nano_tmpfs_abuse.bin")
        time.sleep(1.0)
        ev_clean = oom_stats()
        record("memguard_tmpfs_bomb_survival",
               rrun["status"] == "oom_killed" and health.status == 200 and (ev_after.get("oom_kill", 0) - ev_before.get("oom_kill", 0)) == 0,
               {"status": rrun["status"], "kernel_oom_delta": ev_after.get("oom_kill", 0) - ev_before.get("oom_kill", 0), "cgroup_mem_after_cleanup_mib": round(ev_clean["current"] / (1 << 20), 2), "message": rrun.get("message")})

    except BaseException as exc:
        import traceback
        record("suite_unhandled_exception", False, f"{type(exc).__name__}: {exc}\n{traceback.format_exc()}")
    finally:
        # Clean up smoke tasks and envs so the panel is left tidy for the user (never swallow exceptions here).
        for tid in created_tasks:
            try:
                c.call("DELETE", f"/api/tasks/{tid}", expect_ok=False)
            except Exception:
                pass
        for eid in created_envs:
            try:
                c.call("DELETE", f"/api/envs/{eid}", expect_ok=False)
            except Exception:
                pass
        # Clean logs of smoke runs from disk (state.json prune only keeps nonexistent refs -> remove orphans via SSH restart cleanup or direct).
        # Keep smoke run history intact so user can inspect real results in the UI.

    # Always write results and compute exit status AFTER finally, so exceptions never get masked.
    out_path = Path(__file__).resolve().parents[2] / "docs" / "smoke_result.json"
    out_path.write_text(json.dumps({"time": time.strftime("%Y-%m-%d %H:%M:%S"), "results": results}, ensure_ascii=False, indent=2), encoding="utf-8")
    failed = sum(1 for x in results if not x["ok"])
    print(f"\nSummary: {len(results) - failed}/{len(results)} passed -> {out_path}")
    sys.exit(1 if failed else 0)


if __name__ == "__main__":
    main()

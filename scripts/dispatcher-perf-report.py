#!/usr/bin/env python3
# Copyright 2026 Jam & Tea Studios, Inc.
# SPDX-License-Identifier: Apache-2.0
"""Dispatcher performance data collector.

Collects the deterministic slice of an RCA: bento job events, dispatcher
warmup logs, pod/node inventory, Prometheus VRAM timeseries — emits a
markdown "overview" report plus machine-readable artifacts.

Run it first in an incident review, then layer analysis on top of the
bundle it produces.

Usage:
    ./scripts/dispatcher-perf-report.py \
        --start 2026-04-23T16:40:00Z \
        --end   2026-04-23T17:05:00Z \
        --out   /tmp/rca-2026-04-23/ \
        --events-bucket s3://your-bucket-events \
        --grafana-url https://<stack>.grafana.net --prom-datasource-id 3

    ./scripts/dispatcher-perf-report.py --since 1h --out /tmp/rca-latest/

Environment assumptions:
    - AWS credentials (for the events bucket), a kubeconfig for the cluster,
      and GRAFANA_API_KEY are in the environment, or `--wrap` names a command
      prefix that injects them (e.g. `--wrap "aws-vault exec prod --"`)
    - `duckdb`, `kubectl`, `aws`, `curl` are on PATH (provided by `nix develop`)
    - Settings can also come from env: EVENTS_BUCKET, GRAFANA_URL,
      PROM_DATASOURCE_ID, CRED_WRAP
"""
from __future__ import annotations

import argparse
import csv
import json
import os
import shlex
import subprocess
import sys
from dataclasses import dataclass
from datetime import datetime, timedelta, timezone
from pathlib import Path
from textwrap import dedent

# Deployment-specific settings; set from flags or env in main().
EVENTS_BUCKET = os.environ.get("EVENTS_BUCKET", "")  # s3://... written by the event sink
EVENTS_LOCAL = Path("/tmp/bento-events")
GRAFANA_URL = os.environ.get("GRAFANA_URL", "")  # Grafana with a Prometheus datasource
PROM_DS_ID = os.environ.get("PROM_DATASOURCE_ID", "")  # that datasource's numeric ID
NAMESPACE = "comfyui"
DISPATCHER_LABEL = "comfyui.jamandtea.net/type=dispatcher"


@dataclass
class Window:
    start: datetime
    end: datetime

    @property
    def start_epoch(self) -> int:
        return int(self.start.timestamp())

    @property
    def end_epoch(self) -> int:
        return int(self.end.timestamp())

    @property
    def date_partition(self) -> str:
        return self.start.strftime("%Y/%m/%d")


def run(cmd: list[str], *, check: bool = True, capture: bool = True, input_: str | None = None) -> subprocess.CompletedProcess:
    """Run a subprocess with consistent defaults."""
    return subprocess.run(
        cmd,
        check=check,
        capture_output=capture,
        text=True,
        input=input_,
    )


def wrapped_run(wrap: str, inner_cmd: list[str]) -> subprocess.CompletedProcess:
    """Run a command, optionally behind a credential-injecting prefix
    (e.g. "aws-vault exec prod --")."""
    prefix = shlex.split(wrap) if wrap else []
    return run([*prefix, *inner_cmd])


def parse_window(args: argparse.Namespace) -> Window:
    if args.since:
        end = datetime.now(timezone.utc)
        unit = args.since[-1].lower()
        num = int(args.since[:-1])
        delta = {"h": timedelta(hours=num), "m": timedelta(minutes=num), "d": timedelta(days=num)}[unit]
        start = end - delta
        return Window(start=start, end=end)
    if not args.start or not args.end:
        sys.exit("--start and --end are required (or use --since 1h)")
    return Window(
        start=datetime.fromisoformat(args.start.replace("Z", "+00:00")),
        end=datetime.fromisoformat(args.end.replace("Z", "+00:00")),
    )


# ---------------------------------------------------------------------------
# Step 1: sync bento events, query jobs via DuckDB
# ---------------------------------------------------------------------------


def sync_comfyui_events(wrap: str) -> None:
    local = EVENTS_LOCAL / "comfyui-dispatcher"
    local.mkdir(parents=True, exist_ok=True)
    print(f"[sync] aws s3 sync {EVENTS_BUCKET}/comfyui-dispatcher/ -> {local}/", file=sys.stderr)
    wrapped_run(
        wrap,
        ["aws", "s3", "sync", f"{EVENTS_BUCKET}/comfyui-dispatcher/", f"{local}/", "--quiet"],
    )


def duckdb_query(sql: str) -> str:
    """Run a DuckDB query and return the box-drawn textual result."""
    p = run(["duckdb", "-c", sql])
    return p.stdout


def duckdb_csv(sql: str) -> list[dict]:
    """Run a DuckDB query and return rows as dicts (JSON output)."""
    p = run(["duckdb", "-json", "-c", sql])
    try:
        return json.loads(p.stdout or "[]")
    except json.JSONDecodeError:
        return []


def collect_jobs(window: Window) -> list[dict]:
    pattern = f"/tmp/bento-events/comfyui-dispatcher/{window.date_partition}/*.ndjson"
    sql = dedent(
        f"""
        WITH events AS (
          SELECT * FROM read_json_auto('{pattern}',
                                        union_by_name=true, format='newline_delimited')
          WHERE timestamp::timestamp >= TIMESTAMP '{window.start.strftime("%Y-%m-%d %H:%M:%S")}'
            AND timestamp::timestamp <= TIMESTAMP '{window.end.strftime("%Y-%m-%d %H:%M:%S")}'
        ),
        created AS (
          SELECT job_id::varchar AS job_id, workflow, timestamp::timestamp AS t_created
          FROM events WHERE event_type='comfyui/job_created'
        ),
        pod AS (
          SELECT job_id::varchar AS job_id, data->>'pod_ip' AS pod_ip, data->>'pool_name' AS pool
          FROM events WHERE event_type='comfyui/job_pod_assigned'
        ),
        submitted AS (
          SELECT job_id::varchar AS job_id, timestamp::timestamp AS t_submitted
          FROM events WHERE event_type='comfyui/job_submitted'
        ),
        terminal AS (
          SELECT job_id::varchar AS job_id, event_type,
                 timestamp::timestamp AS t_terminal
          FROM events WHERE event_type IN (
            'comfyui/job_completed','comfyui/job_failed',
            'comfyui/job_timeout','comfyui/job_cancelled')
        )
        SELECT
          substr(c.job_id, 1, 8) AS job,
          c.workflow, p.pool, p.pod_ip,
          strftime(c.t_created, '%H:%M:%S') AS created,
          round((epoch_ms(s.t_submitted) - epoch_ms(c.t_created)) / 1000.0, 1) AS queue_s,
          round((epoch_ms(tr.t_terminal) - epoch_ms(s.t_submitted)) / 1000.0, 1) AS gen_s,
          round((epoch_ms(tr.t_terminal) - epoch_ms(c.t_created)) / 1000.0, 1) AS total_s,
          tr.event_type AS terminal_event
        FROM created c
        LEFT JOIN pod p USING(job_id)
        LEFT JOIN submitted s USING(job_id)
        LEFT JOIN terminal tr USING(job_id)
        ORDER BY c.t_created;
        """
    )
    return duckdb_csv(sql)


def collect_event_counts(window: Window) -> list[dict]:
    pattern = f"/tmp/bento-events/comfyui-dispatcher/{window.date_partition}/*.ndjson"
    sql = dedent(
        f"""
        SELECT event_type, count(*) AS n
        FROM read_json_auto('{pattern}', union_by_name=true, format='newline_delimited')
        WHERE timestamp::timestamp >= TIMESTAMP '{window.start.strftime("%Y-%m-%d %H:%M:%S")}'
          AND timestamp::timestamp <= TIMESTAMP '{window.end.strftime("%Y-%m-%d %H:%M:%S")}'
        GROUP BY event_type
        ORDER BY event_type;
        """
    )
    return duckdb_csv(sql)


# ---------------------------------------------------------------------------
# Step 2: kubectl inventory (pods, nodes, warmup logs)
# ---------------------------------------------------------------------------


def collect_pods(wrap: str) -> list[dict]:
    p = wrapped_run(wrap, ["kubectl", "get", "pods", "-n", NAMESPACE, "-o", "json"])
    pods = json.loads(p.stdout)["items"]
    out = []
    for pod in pods:
        name = pod["metadata"]["name"]
        if not name.startswith("cfy-"):
            continue
        labels = pod["metadata"].get("labels", {})
        status = pod.get("status", {})
        out.append({
            "name": name,
            "short": name.rsplit("-", 1)[-1],
            "pool": labels.get("comfyui.jamandtea.net/pool", "?"),
            "pod_ip": status.get("podIP", "?"),
            "node": status.get("hostIP", "?"),
            "node_name": pod.get("spec", {}).get("nodeName", "?"),
            "phase": status.get("phase", "?"),
            "created": pod["metadata"].get("creationTimestamp", "?"),
        })
    return out


def collect_nodes(wrap: str) -> list[dict]:
    p = wrapped_run(wrap, ["kubectl", "get", "nodes", "-o", "json"])
    nodes = json.loads(p.stdout)["items"]
    out = []
    for n in nodes:
        labels = n["metadata"].get("labels", {})
        out.append({
            "name": n["metadata"]["name"],
            "instance_type": labels.get("node.kubernetes.io/instance-type", "?"),
            "capacity_type": labels.get("eks.amazonaws.com/capacityType", "?"),
            "created": n["metadata"].get("creationTimestamp", "?"),
        })
    return out


def collect_warmup_log(wrap: str, window: Window) -> str:
    p = wrapped_run(wrap, [
        "kubectl", "logs", "-n", NAMESPACE, "-l", DISPATCHER_LABEL,
        "--tail=20000",
    ])
    matched = []
    for line in p.stdout.splitlines():
        low = line.lower()
        if "warm" in low or "discovered new pod" in low:
            matched.append(line)
    return "\n".join(matched)


# ---------------------------------------------------------------------------
# Step 3: Prometheus VRAM + GPU util timeseries
# ---------------------------------------------------------------------------


def prom_query_range(wrap: str, query: str, window: Window, step: int = 15) -> dict:
    url = f"{GRAFANA_URL}/api/datasources/proxy/{PROM_DS_ID}/api/v1/query_range"
    bash_cmd = dedent(
        f"""
        curl -s -G -H "Authorization: Bearer $GRAFANA_API_KEY" "{url}" \\
          --data-urlencode 'query={query}' \\
          --data-urlencode 'start={window.start_epoch}' \\
          --data-urlencode 'end={window.end_epoch}' \\
          --data-urlencode 'step={step}'
        """
    ).strip()
    p = wrapped_run(wrap, ["bash", "-c", bash_cmd])
    return json.loads(p.stdout)


def summarize_vram(prom_data: dict) -> list[dict]:
    """Compute min/avg/max per pod (MiB) from FB_USED series."""
    out = []
    for series in prom_data.get("data", {}).get("result", []):
        pod = series["metric"].get("exported_pod", "?")
        vals = [float(v[1]) for v in series["values"]]
        if not vals:
            continue
        out.append({
            "pod": pod,
            "samples": len(vals),
            "min_mib": round(min(vals)),
            "avg_mib": round(sum(vals) / len(vals)),
            "max_mib": round(max(vals)),
        })
    out.sort(key=lambda r: r["pod"])
    return out


# ---------------------------------------------------------------------------
# Emit artifacts + overview markdown
# ---------------------------------------------------------------------------


def write_csv(path: Path, rows: list[dict]) -> None:
    if not rows:
        path.write_text("")
        return
    with path.open("w", newline="") as f:
        w = csv.DictWriter(f, fieldnames=list(rows[0].keys()))
        w.writeheader()
        w.writerows(rows)


def fmt_table(rows: list[dict], columns: list[str] | None = None) -> str:
    if not rows:
        return "_(no rows)_\n"
    cols = columns or list(rows[0].keys())
    header = "| " + " | ".join(cols) + " |"
    sep = "| " + " | ".join("---" for _ in cols) + " |"
    body = "\n".join("| " + " | ".join(str(r.get(c, "")) for c in cols) + " |" for r in rows)
    return "\n".join([header, sep, body]) + "\n"


def pod_age_at(pod: dict, ref: datetime) -> str:
    try:
        created = datetime.fromisoformat(pod["created"].replace("Z", "+00:00"))
    except (KeyError, ValueError):
        return "?"
    delta = ref - created
    hours = delta.total_seconds() / 3600
    if hours < 48:
        return f"{hours:.1f} h"
    return f"{hours / 24:.1f} d"


def write_overview(out: Path, window: Window, jobs: list[dict], pods: list[dict],
                   nodes: list[dict], vram_summary: list[dict], event_counts: list[dict],
                   warmup_by_pool: dict) -> None:
    n_jobs = len(jobs)
    n_failed = sum(1 for j in jobs if (j.get("terminal_event") or "").endswith("failed"))
    n_timeout = sum(1 for j in jobs if (j.get("terminal_event") or "").endswith("timeout"))

    by_wf: dict[str, list[float]] = {}
    for j in jobs:
        by_wf.setdefault(j["workflow"] or "?", []).append(float(j.get("gen_s") or 0))
    wf_rows = [
        {
            "workflow": wf,
            "n": len(g),
            "min_gen_s": round(min(g), 1),
            "avg_gen_s": round(sum(g) / len(g), 1),
            "max_gen_s": round(max(g), 1),
        }
        for wf, g in sorted(by_wf.items())
    ]

    # Node/pod inventory filtered to comfyui pool
    pool_nodes = {p["node_name"] for p in pods}
    relevant_nodes = [n for n in nodes if n["name"] in pool_nodes]

    md = []
    md.append(f"# Dispatcher performance overview — {window.start.date()} ({n_jobs} jobs)\n")
    md.append(f"**Window:** {window.start.isoformat()} → {window.end.isoformat()}\n")
    md.append(f"**Jobs:** {n_jobs} total | {n_failed} failed | {n_timeout} timed out\n")
    md.append("\n_This file is produced by `scripts/dispatcher-perf-report.py`. "
              "It reports observed data only — analysis lives in the companion RCA._\n")

    md.append("\n## Warmup outcomes (all recent dispatcher log lines, by pool)\n")
    wm_rows = [{"pool": p, **v} for p, v in sorted(warmup_by_pool.items())]
    md.append(fmt_table(wm_rows, ["pool", "successes", "failures"]))
    md.append("_Warmup runs on pod discovery (startup or post-preemption), "
              "so counts reflect pod churn history, not the test window itself. "
              "Check `warmup.log` for timestamps and per-pod detail._\n")

    md.append("\n## Job timings\n")
    md.append(fmt_table(jobs, ["job", "workflow", "pool", "pod_ip", "created",
                               "queue_s", "gen_s", "total_s", "terminal_event"]))

    md.append("\n## Aggregates by workflow\n")
    md.append(fmt_table(wf_rows, ["workflow", "n", "min_gen_s", "avg_gen_s", "max_gen_s"]))

    md.append("\n## Event-type counts\n")
    md.append(fmt_table(event_counts, ["event_type", "n"]))

    md.append("\n## Pool pod inventory\n")
    pods_aug = [{**p, "age_at_test": pod_age_at(p, window.start)} for p in pods]
    md.append(fmt_table(pods_aug, ["short", "pool", "pod_ip", "node_name", "age_at_test"]))

    md.append("\n## Node capacity types (pool-hosting nodes)\n")
    md.append(fmt_table(relevant_nodes, ["name", "instance_type", "capacity_type", "created"]))

    md.append("\n## VRAM summary (DCGM_FI_DEV_FB_USED, MiB)\n")
    md.append(fmt_table(vram_summary, ["pod", "samples", "min_mib", "avg_mib", "max_mib"]))

    md.append("\n## Artifacts in this bundle\n")
    md.append("- `jobs.csv` — one row per job\n")
    md.append("- `events.csv` — event-type counts\n")
    md.append("- `pods.csv`, `nodes.csv` — kubectl inventory\n")
    md.append("- `vram.json` — raw Prometheus query_range response (for plotting)\n")
    md.append("- `warmup.log` — dispatcher warmup lines since pod start\n")

    (out / "overview.md").write_text("".join(md))


def count_warmup(log: str) -> dict:
    """Count warmup outcomes across the entire log. Warmup runs when pods are
    first discovered via DNS, typically at dispatcher startup or after a pod
    replacement (preemption, rolling update), NOT during job execution. Scope
    to the whole log so the count reflects pod-replacement history.
    Returns per-pool success/failure counts."""
    out: dict[str, dict[str, int]] = {}
    current_pool = None
    for line in log.splitlines():
        if '"pool":"' in line:
            current_pool = line.split('"pool":"', 1)[1].split('"', 1)[0]
        pool = current_pool or "?"
        out.setdefault(pool, {"successes": 0, "failures": 0})
        if "warmup prompt completed" in line:
            out[pool]["successes"] += 1
        elif "warmup prompt submission failed" in line:
            out[pool]["failures"] += 1
    return out


def main() -> int:
    global EVENTS_BUCKET, GRAFANA_URL, PROM_DS_ID
    ap = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    ap.add_argument("--start", help="ISO8601 start, e.g. 2026-04-23T16:40:00Z")
    ap.add_argument("--end", help="ISO8601 end, e.g. 2026-04-23T17:05:00Z")
    ap.add_argument("--since", help="relative window, e.g. 1h, 30m, 2d (exclusive with --start/--end)")
    ap.add_argument("--out", required=True, help="output directory for artifacts")
    ap.add_argument("--wrap", default=os.environ.get("CRED_WRAP", ""),
                    help="command prefix that injects credentials, e.g. 'aws-vault exec prod --' (default: none)")
    ap.add_argument("--events-bucket", default=EVENTS_BUCKET, help="s3:// URI of the dispatcher event archive (env EVENTS_BUCKET)")
    ap.add_argument("--grafana-url", default=GRAFANA_URL, help="Grafana base URL, e.g. https://<stack>.grafana.net (env GRAFANA_URL)")
    ap.add_argument("--prom-datasource-id", default=PROM_DS_ID, help="numeric ID of the Prometheus datasource in Grafana (env PROM_DATASOURCE_ID)")
    ap.add_argument("--skip-sync", action="store_true", help="skip S3 event sync (use cached)")
    args = ap.parse_args()

    EVENTS_BUCKET, GRAFANA_URL, PROM_DS_ID = args.events_bucket, args.grafana_url, args.prom_datasource_id
    if not args.skip_sync and not EVENTS_BUCKET:
        sys.exit("--events-bucket (or EVENTS_BUCKET) is required unless --skip-sync")
    if not GRAFANA_URL or not PROM_DS_ID:
        sys.exit("--grafana-url and --prom-datasource-id (or GRAFANA_URL, PROM_DATASOURCE_ID) are required")

    window = parse_window(args)
    out = Path(args.out)
    out.mkdir(parents=True, exist_ok=True)

    print(f"[window] {window.start.isoformat()} -> {window.end.isoformat()}", file=sys.stderr)

    if not args.skip_sync:
        sync_comfyui_events(args.wrap)

    print("[query] jobs", file=sys.stderr)
    jobs = collect_jobs(window)
    write_csv(out / "jobs.csv", jobs)

    print("[query] event counts", file=sys.stderr)
    event_counts = collect_event_counts(window)
    write_csv(out / "events.csv", event_counts)

    print("[kubectl] pods", file=sys.stderr)
    pods = collect_pods(args.wrap)
    write_csv(out / "pods.csv", pods)

    print("[kubectl] nodes", file=sys.stderr)
    nodes = collect_nodes(args.wrap)
    write_csv(out / "nodes.csv", nodes)

    print("[kubectl] warmup log", file=sys.stderr)
    warmup_log = collect_warmup_log(args.wrap, window)
    (out / "warmup.log").write_text(warmup_log + "\n")
    warmup_by_pool = count_warmup(warmup_log)

    print("[prometheus] FB_USED", file=sys.stderr)
    vram_raw = prom_query_range(
        args.wrap,
        'DCGM_FI_DEV_FB_USED{exported_pod=~"cfy-.*"}',
        window,
    )
    (out / "vram.json").write_text(json.dumps(vram_raw, indent=2))
    vram_summary = summarize_vram(vram_raw)

    write_overview(out, window, jobs, pods, nodes, vram_summary, event_counts, warmup_by_pool)

    print(f"[done] artifacts in {out}/", file=sys.stderr)
    print(out / "overview.md")
    return 0


if __name__ == "__main__":
    sys.exit(main())

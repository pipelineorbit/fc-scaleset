#!/usr/bin/env python3
"""How many GitHub Actions jobs run at once, and for how long.

Reads the jobs of every workflow run in the last N days, for an
organization's private and internal repositories or for named repositories,
and prints, for the jobs whose runs-on labels match a pattern:

- billed minutes (each job rounded up to a whole minute, as GitHub bills);
- the most jobs running at once, and the median and 95th percentile during
  working hours;
- for each concurrency level, the hours per 30 days that at least that many
  jobs were running. A runner slot of your own pays off at a level that is
  busy for more hours than your break-even (docs/guide/fit.md).

Only the standard library is needed. The token comes from GH_TOKEN or
GITHUB_TOKEN, or from `gh auth token`; it needs read access to Actions on
the repositories. Each run costs one API request for its jobs, so a busy
organization can use a good part of the 5,000 requests an hour a token gets.

    python3 tools/actions_concurrency.py --org acme --days 60
    python3 tools/actions_concurrency.py --repo acme/app --labels 'ubuntu|linux'
"""

import argparse
import bisect
import datetime as dt
import json
import math
import os
import re
import subprocess
import sys
import time
import urllib.error
import urllib.request
from zoneinfo import ZoneInfo

API = "https://api.github.com"


def token():
    for name in ("GH_TOKEN", "GITHUB_TOKEN"):
        if os.environ.get(name):
            return os.environ[name]
    try:
        return subprocess.run(["gh", "auth", "token"], check=True, capture_output=True, text=True).stdout.strip()
    except (OSError, subprocess.CalledProcessError):
        sys.exit("actions_concurrency: set GH_TOKEN, or sign in with gh auth login")


def get(url, tok):
    """Returns the JSON at url and the next page's URL, waiting out rate limits."""
    while True:
        req = urllib.request.Request(url, headers={
            "Authorization": f"Bearer {tok}",
            "Accept": "application/vnd.github+json",
            "X-GitHub-Api-Version": "2022-11-28",
        })
        try:
            with urllib.request.urlopen(req, timeout=60) as resp:
                m = re.search(r'<([^>]+)>;\s*rel="next"', resp.headers.get("Link", ""))
                return json.load(resp), (m.group(1) if m else None)
        except urllib.error.HTTPError as err:
            if err.code in (403, 429) and err.headers.get("X-RateLimit-Remaining") == "0":
                reset = int(err.headers.get("X-RateLimit-Reset", time.time() + 60))
                wait = max(reset - time.time(), 1) + 1
                print(f"rate limited; waiting {wait:.0f}s", file=sys.stderr)
                time.sleep(wait)
                continue
            sys.exit(f"actions_concurrency: GET {url.split('?')[0]}: HTTP {err.code}")


def pages(url, tok, key):
    while url:
        data, url = get(url, tok)
        yield from (data[key] if key else data)


def repos(org, tok):
    for r in pages(f"{API}/orgs/{org}/repos?type=all&per_page=100", tok, None):
        if r.get("visibility") in ("private", "internal") and not r.get("archived"):
            yield r["full_name"]


def parse(ts):
    return dt.datetime.fromisoformat(ts.replace("Z", "+00:00"))


def jobs(repo, since, until, tok):
    """Yields (start, end, labels) for completed jobs that started in [since, until)."""
    day = since.date()
    while day <= until.date():
        # One day at a time: a query returns at most 1,000 runs.
        url = f"{API}/repos/{repo}/actions/runs?created={day.isoformat()}&per_page=100"
        for i, run in enumerate(pages(url, tok, "workflow_runs")):
            if i == 1000:
                print(f"warning: {repo} has more than 1,000 runs on {day}; the rest are missed", file=sys.stderr)
            for job in pages(f"{API}/repos/{repo}/actions/runs/{run['id']}/jobs?filter=all&per_page=100", tok, "jobs"):
                if job.get("status") != "completed" or job.get("conclusion") == "skipped":
                    continue
                if not job.get("started_at") or not job.get("completed_at"):
                    continue
                start, end = parse(job["started_at"]), parse(job["completed_at"])
                if since <= start < until and end > start:
                    yield start, min(end, until), job.get("labels") or []
        day += dt.timedelta(days=1)


def percentile(values, p):
    if not values:
        return 0
    values = sorted(values)
    return values[max(0, math.ceil(p / 100 * len(values)) - 1)]


def report(intervals, since, until, tz, work_days, work_hours):
    minutes = int((until - since).total_seconds() // 60)
    diff = [0] * (minutes + 1)
    events = []
    billed = 0
    for start, end in intervals:
        billed += math.ceil((end - start).total_seconds() / 60)
        # Every minute a job overlaps counts it.
        diff[int((start - since).total_seconds() // 60)] += 1
        diff[min(math.ceil((end - since).total_seconds() / 60), minutes)] -= 1
        events += [(start, 1), (end, -1)]
    # The exact peak, from start and end times; at the same instant, ends first.
    peak = running = 0
    for _, delta in sorted(events):
        running += delta
        peak = max(peak, running)
    per_minute, running = [], 0
    for d in diff[:minutes]:
        running += d
        per_minute.append(running)
    working = [n for i, n in enumerate(per_minute)
               if (lambda t: t.isoweekday() in work_days and work_hours[0] <= t.hour < work_hours[1])(
                   (since + dt.timedelta(minutes=i)).astimezone(tz))]
    scale = 30 * 24 * 60 / minutes
    ordered = sorted(per_minute)
    levels = sorted({1, 2, 5, 10, 15, 20, 30, 40, 50, 60, 80, 100, 150, 200, 300, 500, peak} - {0})
    hours_at_least = {k: (len(ordered) - bisect.bisect_left(ordered, k)) / 60 * scale
                      for k in levels if k <= max(ordered, default=0)}
    return {
        "jobs": len(intervals),
        "billed_minutes": billed,
        "peak": peak,
        "working_median": percentile(working, 50),
        "working_p95": percentile(working, 95),
        "hours_at_least": hours_at_least,
    }


def main():
    ap = argparse.ArgumentParser(description=__doc__.split("\n\n")[0])
    where = ap.add_mutually_exclusive_group(required=True)
    where.add_argument("--org", help="every private and internal repository of this organization")
    where.add_argument("--repo", action="append", help="owner/name; repeat for more")
    ap.add_argument("--days", type=int, default=60, help="how far back (default 60)")
    ap.add_argument("--labels", default="ubuntu|linux",
                    help="regular expression one of a job's runs-on labels must match (default: ubuntu|linux)")
    ap.add_argument("--tz", default="UTC", help="time zone for working hours (default UTC)")
    ap.add_argument("--work-hours", default="9-18", help="working hours, local (default 9-18)")
    ap.add_argument("--work-days", default="1-5", help="working days, 1 is Monday (default 1-5)")
    args = ap.parse_args()

    tok = token()
    tz = ZoneInfo(args.tz)
    h0, h1 = (int(x) for x in args.work_hours.split("-"))
    d0, d1 = (int(x) for x in args.work_days.split("-"))
    labels = re.compile(args.labels, re.IGNORECASE)
    until = dt.datetime.now(dt.timezone.utc).replace(second=0, microsecond=0)
    since = until - dt.timedelta(days=args.days)

    targets = args.repo or list(repos(args.org, tok))
    intervals = []
    for repo in targets:
        n = 0
        for start, end, job_labels in jobs(repo, since, until, tok):
            if any(labels.search(label) for label in job_labels):
                intervals.append((start, end))
                n += 1
        print(f"{repo}: {n} matching jobs", file=sys.stderr)

    r = report(intervals, since, until, tz, range(d0, d1 + 1), (h0, h1))
    print(f"Jobs matching /{args.labels}/ in {len(targets)} repositories, "
          f"{since:%Y-%m-%d} to {until:%Y-%m-%d} ({args.days} days)")
    print(f"  jobs:            {r['jobs']}")
    print(f"  billed minutes:  {r['billed_minutes']} ({r['billed_minutes'] * 30 / args.days:.0f} per 30 days)")
    print(f"  most at once:    {r['peak']}")
    print(f"  working hours ({args.tz} {args.work_hours}, days {args.work_days}): "
          f"median {r['working_median']}, 95th percentile {r['working_p95']} at once")
    print("  hours per 30 days with at least N jobs running:")
    for k, hours in r["hours_at_least"].items():
        print(f"    {k:>5}  {hours:8.1f} h")


if __name__ == "__main__":
    main()

#!/usr/bin/env python3
"""How many GitHub Actions jobs run at once, and for how long.

Reads the jobs of every workflow run in the last N days, for an
organization's private and internal repositories or for named repositories,
and prints, for the jobs whose runs-on labels match a pattern (arm64 jobs
are skipped by default, since fc-scaleset runs x86_64 only):

- billed minutes of finished jobs (each rounded up to a whole minute, as
  GitHub bills); jobs still running count only towards concurrency;
- the most jobs running at once, and the median and 95th percentile of
  how many ran at once during working hours, weighted by time;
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
from collections import defaultdict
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
            wait = rate_limit_wait(err)
            if wait is not None:
                print(f"rate limited; waiting {wait:.0f}s", file=sys.stderr)
                time.sleep(wait)
                continue
            sys.exit(f"actions_concurrency: GET {url.split('?')[0]}: HTTP {err.code}")


def rate_limit_wait(err):
    """Seconds to wait before retrying, if err is a rate limit, per GitHub's
    docs: Retry-After if given, the reset time if no requests are left, and
    otherwise a minute for a secondary rate limit."""
    if err.code not in (403, 429):
        return None
    if err.headers.get("Retry-After"):
        return int(err.headers["Retry-After"]) + 1
    if err.headers.get("X-RateLimit-Remaining") == "0":
        reset = int(err.headers.get("X-RateLimit-Reset", time.time() + 60))
        return max(reset - time.time(), 1) + 1
    if err.code == 429 or b"secondary rate limit" in err.read().lower():
        return 60
    return None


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


def fmt(t):
    return t.strftime("%Y-%m-%dT%H:%M:%SZ")


def runs(repo, start, end, tok):
    """Yields the runs created in [start, end). A query returns at most 1,000
    runs, so a range with more is split in half until each part fits."""
    url = f"{API}/repos/{repo}/actions/runs?created={fmt(start)}..{fmt(end - dt.timedelta(seconds=1))}&per_page=100"
    first, after = get(url, tok)
    if first.get("total_count", 0) > 1000:
        if end - start > dt.timedelta(minutes=1):
            middle = start + (end - start) / 2
            middle = middle.replace(microsecond=0)
            yield from runs(repo, start, middle, tok)
            yield from runs(repo, middle, end, tok)
            return
        print(f"warning: {repo} has more than 1,000 runs created at {fmt(start)}; the rest are missed", file=sys.stderr)
    yield from first.get("workflow_runs", [])
    if after:
        yield from pages(after, tok, "workflow_runs")


def jobs(repo, since, until, lookback, tok):
    """Yields (start, end, labels, done) for jobs that started in [since, until).
    A job still running (done is False) ends at until.

    Runs created up to lookback before since are read too: a rerun, or a job
    that waited for approval, can start long after its run was created.
    """
    day = (since - lookback).replace(hour=0, minute=0, second=0, microsecond=0)
    while day < until:
        for run in runs(repo, day, min(day + dt.timedelta(days=1), until), tok):
            for job in pages(f"{API}/repos/{repo}/actions/runs/{run['id']}/jobs?filter=all&per_page=100", tok, "jobs"):
                done = job.get("status") == "completed"
                if not job.get("started_at") or job.get("conclusion") == "skipped":
                    continue
                if done and job.get("completed_at"):
                    end = parse(job["completed_at"])
                elif job.get("status") == "in_progress":
                    end = until
                else:
                    continue
                start = parse(job["started_at"])
                if since <= start < until and end > start:
                    yield start, min(end, until), job.get("labels") or [], done
        day += dt.timedelta(days=1)


def matches(job_labels, labels, exclude):
    """Whether a job counts: a label matches labels, and none matches exclude."""
    if exclude and any(exclude.search(label) for label in job_labels):
        return False
    return any(labels.search(label) for label in job_labels)


def percentile(durations, p):
    """The smallest level at which p% of the time is at or below it, from
    {level: seconds}."""
    total = sum(durations.values())
    if not total:
        return 0
    seen = 0
    for level in sorted(durations):
        seen += durations[level]
        if seen >= p / 100 * total:
            return level
    return max(durations)


def report(intervals, since, until, tz, work_days, work_hours, running_now=()):
    """Exact, time-weighted statistics: how long each number of jobs ran at once.
    Jobs in running_now, still running at until, count towards concurrency
    but not jobs or billed minutes."""
    billed = sum(math.ceil((end - start).total_seconds() / 60) for start, end in intervals)
    finished = len(intervals)
    intervals = list(intervals) + list(running_now)
    # At the same instant, ends come before starts: a job that starts as
    # another ends doesn't overlap it.
    events = sorted([(start, 1) for start, _ in intervals] + [(end, -1) for _, end in intervals],
                    key=lambda e: (e[0], e[1]))
    # Split time at every local hour too, so each piece is inside or outside
    # working hours. Time zone offsets are whole quarter hours, so stepping
    # through UTC quarter hours finds every local hour, across DST changes too.
    marks = set()
    t = since.replace(minute=since.minute - since.minute % 15, second=0, microsecond=0)
    while t < until:
        if t > since and t.astimezone(tz).minute == 0:
            marks.add(t)
        t += dt.timedelta(minutes=15)
    boundaries = sorted(marks | {e[0] for e in events if since < e[0] < until} | {since, until})

    total, working = defaultdict(float), defaultdict(float)
    peak = running = i = 0
    for a, b in zip(boundaries, boundaries[1:]):
        while i < len(events) and events[i][0] <= a:
            running += events[i][1]
            peak = max(peak, running)
            i += 1
        seconds = (b - a).total_seconds()
        total[running] += seconds
        local = a.astimezone(tz)
        if local.isoweekday() in work_days and work_hours[0] <= local.hour < work_hours[1]:
            working[running] += seconds
    while i < len(events):
        running += events[i][1]
        peak = max(peak, running)
        i += 1

    scale = 30 * 24 * 3600 / (until - since).total_seconds()
    levels = sorted({1, 2, 5, 10, 15, 20, 30, 40, 50, 60, 80, 100, 150, 200, 300, 500, peak} - {0})
    hours_at_least = {k: sum(sec for level, sec in total.items() if level >= k) / 3600 * scale
                      for k in levels if k <= peak}
    return {
        "jobs": finished,
        "running_now": len(running_now),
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
    ap.add_argument("--lookback", type=int, default=7,
                    help="also read runs created this many days earlier, for reruns and delayed jobs (default 7)")
    ap.add_argument("--labels", default="ubuntu|linux",
                    help="regular expression one of a job's runs-on labels must match (default: ubuntu|linux)")
    ap.add_argument("--exclude", default=r"\barm|aarch64",
                    help="skip jobs with a runs-on label matching this regular expression; the default skips "
                         "arm64 jobs, which fc-scaleset can't run (default: \\barm|aarch64; '' skips none)")
    ap.add_argument("--tz", default="UTC", help="time zone for working hours (default UTC)")
    ap.add_argument("--work-hours", default="9-18", help="working hours, local (default 9-18)")
    ap.add_argument("--work-days", default="1-5", help="working days, 1 is Monday (default 1-5)")
    args = ap.parse_args()

    if args.days < 1 or args.lookback < 0:
        ap.error("--days must be at least 1, and --lookback at least 0")
    tok = token()
    tz = ZoneInfo(args.tz)
    h0, h1 = (int(x) for x in args.work_hours.split("-"))
    d0, d1 = (int(x) for x in args.work_days.split("-"))
    labels = re.compile(args.labels, re.IGNORECASE)
    exclude = re.compile(args.exclude, re.IGNORECASE) if args.exclude else None
    until = dt.datetime.now(dt.timezone.utc).replace(second=0, microsecond=0)
    since = until - dt.timedelta(days=args.days)

    targets = args.repo or list(repos(args.org, tok))
    intervals, running_now = [], []
    for repo in targets:
        n = 0
        for start, end, job_labels, done in jobs(repo, since, until, dt.timedelta(days=args.lookback), tok):
            if matches(job_labels, labels, exclude):
                (intervals if done else running_now).append((start, end))
                n += 1
        print(f"{repo}: {n} matching jobs", file=sys.stderr)

    r = report(intervals, since, until, tz, range(d0, d1 + 1), (h0, h1), running_now)
    skipped = f", not /{args.exclude}/" if args.exclude else ""
    print(f"Jobs matching /{args.labels}/{skipped} in {len(targets)} repositories, "
          f"{since:%Y-%m-%d} to {until:%Y-%m-%d} ({args.days} days)")
    print(f"  jobs:            {r['jobs']}, and {r['running_now']} still running")
    print(f"  billed minutes:  {r['billed_minutes']} ({r['billed_minutes'] * 30 / args.days:.0f} per 30 days)")
    print(f"  most at once:    {r['peak']}")
    print(f"  working hours ({args.tz} {args.work_hours}, days {args.work_days}): "
          f"median {r['working_median']}, 95th percentile {r['working_p95']} at once")
    print("  hours per 30 days with at least N jobs running:")
    for k, hours in r["hours_at_least"].items():
        print(f"    {k:>5}  {hours:8.1f} h")


if __name__ == "__main__":
    main()

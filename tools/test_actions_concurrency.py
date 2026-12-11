import datetime as dt
import email.message
import io
import re
import unittest
import urllib.error
from contextlib import redirect_stderr
from unittest import mock
from zoneinfo import ZoneInfo

import actions_concurrency as ac

UTC = dt.timezone.utc
# A Monday.
SINCE = dt.datetime(2026, 12, 7, 0, 0, tzinfo=UTC)
UNTIL = SINCE + dt.timedelta(days=1)


def at(hour, minute=0, second=0):
    return SINCE.replace(hour=hour, minute=minute, second=second)


def run(intervals, work_hours=(9, 18)):
    return ac.report(intervals, SINCE, UNTIL, ZoneInfo("UTC"), range(1, 6), work_hours)


class ReportTest(unittest.TestCase):
    def test_peak_counts_only_jobs_running_at_the_same_instant(self):
        r = run([(at(10), at(10, 30)), (at(10, 10), at(10, 20)), (at(10, 30), at(11))])
        # The third starts as the first ends, so at most 2 run at once.
        self.assertEqual(r["peak"], 2)
        self.assertEqual(r["jobs"], 3)

    def test_serial_short_jobs_are_never_counted_as_overlapping(self):
        # 30-second jobs one after another through working hours.
        jobs, t = [], at(9)
        while t < at(18):
            jobs.append((t, t + dt.timedelta(seconds=30)))
            t += dt.timedelta(seconds=30)
        r = run(jobs)
        self.assertEqual((r["peak"], r["working_median"], r["working_p95"]), (1, 1, 1))
        self.assertAlmostEqual(r["hours_at_least"][1], 9 * 30)

    def test_billed_minutes_round_each_job_up(self):
        r = run([(at(10), at(10, 0, 1)), (at(11), at(11, 2, 30))])
        self.assertEqual(r["billed_minutes"], 1 + 3)

    def test_hours_at_least_scale_to_30_days(self):
        # Two jobs side by side for one hour, then one for another hour.
        r = run([(at(10), at(12)), (at(10), at(11))])
        self.assertAlmostEqual(r["hours_at_least"][1], 2 * 30)
        self.assertAlmostEqual(r["hours_at_least"][2], 1 * 30)

    def test_working_hours_statistics_are_weighted_by_time(self):
        r = run([(at(9), at(18)), (at(9), at(18))])
        self.assertEqual((r["working_median"], r["working_p95"]), (2, 2))
        # 2 jobs for the first 30 minutes of 9 working hours: mostly idle.
        r = run([(at(9), at(9, 30)), (at(9), at(9, 30))])
        self.assertEqual((r["working_median"], r["working_p95"]), (0, 2))
        r = run([(at(19), at(20))])
        self.assertEqual((r["working_median"], r["working_p95"]), (0, 0))

    def test_working_hours_follow_local_hours_in_fractional_time_zones(self):
        # 08:00-09:29 in Kolkata (UTC+5:30) is 02:30-03:59 UTC: 29 working minutes.
        r = ac.report([(at(2, 30), at(3, 59))], SINCE, UNTIL, ZoneInfo("Asia/Kolkata"),
                      range(1, 6), (9, 18))
        self.assertEqual((r["working_median"], r["working_p95"]), (0, 1))
        r = ac.report([(at(2, 30), at(3, 30))], SINCE, UNTIL, ZoneInfo("Asia/Kolkata"),
                      range(1, 6), (9, 18))
        self.assertEqual(r["working_p95"], 0)

    def test_jobs_still_running_count_towards_concurrency_but_not_minutes(self):
        r = ac.report([(at(22), at(23))], SINCE, UNTIL, ZoneInfo("UTC"), range(1, 6), (9, 18),
                      running_now=[(at(22, 30), UNTIL)])
        self.assertEqual((r["peak"], r["jobs"], r["running_now"], r["billed_minutes"]), (2, 1, 1, 60))
        self.assertAlmostEqual(r["hours_at_least"][1], 2 * 30)

    def test_no_jobs(self):
        r = run([])
        self.assertEqual((r["peak"], r["billed_minutes"], r["hours_at_least"]), (0, 0, {}))

    def test_arm64_jobs_are_skipped_by_default(self):
        labels, exclude = re.compile("ubuntu|linux", re.I), re.compile(r"\barm|aarch64", re.I)
        for job in (["ubuntu-24.04"], ["self-hosted", "Linux", "X64"], ["ubuntu-latest"]):
            self.assertTrue(ac.matches(job, labels, exclude), job)
        for job in (["ubuntu-24.04-arm"], ["self-hosted", "Linux", "ARM64"], ["linux-aarch64"],
                    ["windows-latest"], ["macos-15"]):
            self.assertFalse(ac.matches(job, labels, exclude), job)
        self.assertTrue(ac.matches(["ubuntu-24.04-arm"], labels, None))

    def test_percentile(self):
        self.assertEqual(ac.percentile({}, 50), 0)
        self.assertEqual(ac.percentile({0: 30, 3: 70}, 50), 3)
        self.assertEqual(ac.percentile({0: 96, 4: 4}, 95), 0)
        self.assertEqual(ac.percentile({0: 94, 4: 6}, 95), 4)


class ArgsTest(unittest.TestCase):
    def test_days_must_be_positive(self):
        for days in ("0", "-3"):
            err = io.StringIO()
            with mock.patch("sys.argv", ["x", "--repo", "a/b", "--days", days]), \
                    mock.patch.object(ac, "token", side_effect=AssertionError("read a token")), \
                    redirect_stderr(err), self.assertRaises(SystemExit):
                ac.main()
            self.assertIn("--days must be at least 1", err.getvalue())


class RateLimitTest(unittest.TestCase):
    def error(self, code, headers, body=b""):
        msg = email.message.Message()
        for k, v in headers.items():
            msg[k] = v
        return urllib.error.HTTPError("https://api.github.com/x", code, "", msg, io.BytesIO(body))

    def test_waits_for_primary_and_secondary_rate_limits(self):
        self.assertEqual(ac.rate_limit_wait(self.error(403, {"Retry-After": "30", "X-RateLimit-Remaining": "4000"})), 31)
        self.assertEqual(ac.rate_limit_wait(self.error(429, {})), 60)
        self.assertEqual(ac.rate_limit_wait(self.error(
            403, {"X-RateLimit-Remaining": "12"}, b'{"message":"You have exceeded a secondary rate limit."}')), 60)
        with mock.patch("time.time", return_value=1000):
            self.assertEqual(ac.rate_limit_wait(self.error(
                403, {"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": "1100"})), 101)

    def test_other_errors_are_not_retried(self):
        self.assertIsNone(ac.rate_limit_wait(self.error(403, {"X-RateLimit-Remaining": "12"}, b"Resource not accessible")))
        self.assertIsNone(ac.rate_limit_wait(self.error(404, {"Retry-After": "5"})))


class RunsTest(unittest.TestCase):
    """A fake API with 3,000 runs spread evenly over one day."""

    def fake(self, per_second):
        def count(url):
            span = url.split("created=")[1].split("&")[0]
            a, b = (ac.parse(x) for x in span.split(".."))
            return int(((b - a).total_seconds() + 1) * per_second)

        self.requests = 0

        # One page holds up to 1,000 runs here, so a range that fits is one request.
        def get(url, tok):
            self.requests += 1
            return {"total_count": count(url), "workflow_runs": [{"id": url}] * min(count(url), 1000)}, None

        return mock.patch.object(ac, "get", get)

    def test_a_range_over_1000_runs_is_split_until_each_part_fits(self):
        with self.fake(3000 / 86400):
            got = list(ac.runs("acme/app", SINCE, UNTIL, "tok"))
        self.assertAlmostEqual(len(got), 3000, delta=10)

    def test_a_range_that_fits_takes_one_request(self):
        with self.fake(500 / 86400):
            got = list(ac.runs("acme/app", SINCE, UNTIL, "tok"))
        self.assertAlmostEqual(len(got), 500, delta=1)
        self.assertEqual(self.requests, 1)

    def test_warns_when_a_minute_has_more_than_1000(self):
        err = io.StringIO()
        with self.fake(100), redirect_stderr(err):
            list(ac.runs("acme/app", SINCE, SINCE + dt.timedelta(minutes=1), "tok"))
        self.assertIn("more than 1,000 runs", err.getvalue())


if __name__ == "__main__":
    unittest.main()

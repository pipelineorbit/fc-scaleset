import datetime as dt
import unittest
from zoneinfo import ZoneInfo

from actions_concurrency import percentile, report

UTC = dt.timezone.utc
# A Monday.
SINCE = dt.datetime(2026, 12, 7, 0, 0, tzinfo=UTC)
UNTIL = SINCE + dt.timedelta(days=1)


def at(hour, minute=0, second=0):
    return SINCE.replace(hour=hour, minute=minute, second=second)


def run(intervals, work_hours=(9, 18)):
    return report(intervals, SINCE, UNTIL, ZoneInfo("UTC"), range(1, 6), work_hours)


class ReportTest(unittest.TestCase):
    def test_peak_counts_only_jobs_running_at_the_same_instant(self):
        r = run([(at(10), at(10, 30)), (at(10, 10), at(10, 20)), (at(10, 30), at(11))])
        # The third starts as the first ends, so at most 2 run at once.
        self.assertEqual(r["peak"], 2)
        self.assertEqual(r["jobs"], 3)

    def test_billed_minutes_round_each_job_up(self):
        r = run([(at(10), at(10, 0, 1)), (at(11), at(11, 2, 30))])
        self.assertEqual(r["billed_minutes"], 1 + 3)

    def test_hours_at_least_scale_to_30_days(self):
        # Two jobs side by side for one hour, then one for another hour.
        r = run([(at(10), at(12)), (at(10), at(11))])
        self.assertAlmostEqual(r["hours_at_least"][1], 2 * 30)
        self.assertAlmostEqual(r["hours_at_least"][2], 1 * 30)

    def test_working_hours_statistics(self):
        # 2 jobs all through working hours (9 h), nothing outside them.
        r = run([(at(9), at(18)), (at(9), at(18))])
        self.assertEqual(r["working_median"], 2)
        self.assertEqual(r["working_p95"], 2)
        r = run([(at(19), at(20))])
        self.assertEqual(r["working_median"], 0)

    def test_no_jobs(self):
        r = run([])
        self.assertEqual((r["peak"], r["billed_minutes"], r["hours_at_least"]), (0, 0, {}))

    def test_percentile(self):
        self.assertEqual(percentile([], 50), 0)
        self.assertEqual(percentile([5, 1, 3], 50), 3)
        self.assertEqual(percentile(list(range(1, 101)), 95), 95)


if __name__ == "__main__":
    unittest.main()

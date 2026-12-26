"""Check that an uninterrupted benchmark cannot be reported as a reconnect trial."""
import unittest

import idle_report


class BenchmarkReport(unittest.TestCase):
    def setUp(self):
        rows = [f"idle_result n={n} mode={mode} round={r} sec=9 cpu=1 sql=1 read=3 write=3 other=2 ms=[1 2 3 4 5 6 7 8]"
                for n in (1, 10, 50) for mode in idle_report.MODES for r in (1, 2, 3)]
        self.log = "\n".join(rows + ["246 distinct queries and receipts. Returned to fixed polling.",
                                     "--- PASS: TestFileIdleRedirected (185.00s)"])

    def test_bench_label_survives_missing_initial_line(self):
        for marker in ("PC ready. BENCH ONLY.", "redirected fixed control without disconnect 124.00 ms"):
            with self.subTest(marker=marker):
                text = idle_report.summary(marker + "\n" + self.log)
                self.assertIn("BENCH ONLY", text)
                self.assertIn("Восстановление связи не проверялось", text)

    def test_mixed_modes_are_rejected(self):
        with self.assertRaises(ValueError):
            idle_report.summary("BENCH ONLY\nDisconnect mstsc without signing out\n" + self.log)
        with self.assertRaises(ValueError):
            idle_report.summary("BENCH ONLY\nredirected first response after reconnect 105 ms\n" + self.log)

    def test_original_mode_keeps_original_output(self):
        self.assertNotIn("BENCH ONLY", idle_report.summary("Disconnect mstsc\n" + self.log))


if __name__ == "__main__":
    unittest.main()

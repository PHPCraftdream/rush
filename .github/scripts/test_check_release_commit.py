"""Test gate_runs parses newline separated JSON records from gh api output."""

import json
import unittest
from unittest import mock

import check_release_commit as guard


class GateRunsTest(unittest.TestCase):
    def test_parses_two_records_from_one_stdout(self):
        stdout = (
            json.dumps({"name": "checks", "conclusion": "success",
                        "app": "github-actions", "suite": 111}) + "\n"
            + json.dumps({"name": "ci-gate", "conclusion": "success",
                          "app": "github-actions", "suite": 111})
        )
        with mock.patch.object(
            guard.subprocess, "run",
            return_value=mock.Mock(stdout=stdout, returncode=0),
        ) as run:
            runs = guard.gate_runs("o/r", "abc")

        self.assertEqual(len(runs), 2)
        self.assertEqual(runs[0]["name"], "checks")
        self.assertEqual(runs[1]["name"], "ci-gate")

        cmd = run.call_args[0][0]
        self.assertIn("--paginate", cmd)
        self.assertIn("filter=all", cmd[3])
        self.assertNotIn("check_name=", cmd[3])
        self.assertIn(".check_suite.id", cmd[5])


if __name__ == "__main__":
    unittest.main()

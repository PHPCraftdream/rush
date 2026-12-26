"""Release CI input regressions: pnpm integrity pin, env-passed package lists,
Windows release-test discovery."""

import json
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]

PNPM_SPEC = "pnpm@10.28.2+sha512.41872f037ad22f7348e3b1debbaf7e867cfd448f2726d9cf74c08f19507c31d2c8e7a11525b983febc2df640b5438dee6023ebb1f84ed43cc2d654d2bc326264"

STEPS = [
    ("linux", ".github/workflows/ci-tests.yml",
     "resolve plan selection into the former build workflow's named groups",
     "LINUX_PACKAGES", "inputs.linux_packages", "$LINUX_PACKAGES"),
    ("race", ".github/workflows/ci-tests.yml",
     "resolve race selection into the former build workflow's race groups",
     "RACE_PACKAGES", "inputs.race_packages", "$RACE_PACKAGES"),
    ("darwin", ".github/workflows/ci-tests.yml",
     "resolve plan selection into the former build workflow's named groups",
     "DARWIN_PACKAGES", "inputs.darwin_packages", "$DARWIN_PACKAGES"),
]


def step_blocks(workflow, name):
    text = (ROOT / workflow).read_text()
    parts = text.split("\n      - " + name if not name.startswith("- ") else name)
    return parts[1:]


class PnpmIntegrityPinTests(unittest.TestCase):
    def test_package_manager_pins_exact_registry_digest(self):
        package_json = json.loads((ROOT / "web/package.json").read_text())
        self.assertEqual(package_json["packageManager"], PNPM_SPEC)


class PackageListStepEnvTests(unittest.TestCase):
    def test_inputs_reach_run_blocks_only_via_step_env(self):
        for label, workflow, step, var, expr, quoted in STEPS:
            with self.subTest(step=label):
                text = (ROOT / workflow).read_text()
                if label == "darwin":
                    text = text.split("test-native:", 1)[1]
                after = text.split("- name: " + step, 1)[1]
                block = after.split("\n      - ")[0]
                run_body = block.partition("run: |")[2]
                self.assertIn(var + ": ${{ " + expr + " }}", block)
                self.assertIn(quoted, run_body)
                self.assertNotIn("${{ " + expr + " }}", run_body)


class WindowsReleaseTestDiscoveryTests(unittest.TestCase):
    def test_native_lint_windows_discovers_release_tests(self):
        text = (ROOT / ".github/workflows/ci.yml").read_text()
        after = text.split("native-lint:", 1)[1]
        after = after.split("- uses: actions/checkout@", 1)[1]
        block = after.split("- name: self-test run_capped wrapper", 1)[0]
        self.assertIn("if: runner.os == 'Windows'", block)
        self.assertIn(
            "python -I -X utf8 -m unittest discover -s .github/scripts -p 'test*release*.py'",
            block,
        )


if __name__ == "__main__":
    unittest.main()

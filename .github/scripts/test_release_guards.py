"""Tests for the publish guard and the license notices collector."""

import pathlib
import subprocess
import tempfile
import unittest

import check_release_commit as guard
import collect_notices as notices


class ReleaseCommitTests(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.repo = tmp.name
        self.git("init", "-q")
        self.base = self.commit("base")
        self.git("update-ref", "refs/remotes/origin/main", self.base)
        self.side = self.commit("side")

    def git(self, *args):
        return subprocess.run(
            ["git", "-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "commit.gpgsign=false", *args],
            cwd=self.repo, check=True, capture_output=True, text=True,
        ).stdout.strip()

    def commit(self, message):
        self.git("commit", "-q", "--allow-empty", "-m", message)
        return self.git("rev-parse", "HEAD")

    def refusal(self, sha, runs):
        return guard.refusal(sha, "origin/main", ["o/a", "o/b"], fetch=lambda repo, _: runs.get(repo, []), cwd=self.repo)

    def test_commit_outside_main_is_refused(self):
        green = {"o/a": self.full(1)}
        self.assertIn("is not on origin/main", self.refusal(self.side, green))

    def test_green_gate_in_any_listed_repository_passes(self):
        runs = {
            "o/a": [{"name": "ci-gate", "app": "github-actions", "conclusion": "failure", "suite": 1}],
            "o/b": self.full(2),
        }
        self.assertIsNone(self.refusal(self.base, runs))

    def test_missing_failed_or_foreign_gate_is_refused(self):
        for run in (
            None,
            {"name": "ci-gate", "app": "github-actions", "conclusion": "failure", "suite": 1},
            {"name": "ci-gate", "app": "github-actions", "conclusion": None, "suite": 1},
            {"name": "ci-gate", "app": "other", "conclusion": "success", "suite": 1},
        ):
            with self.subTest(run=run):
                runs = {"o/a": [run]} if run else {}
                self.assertIn("no successful full CI run", self.refusal(self.base, runs))

    def gate(self, name, conclusion="success", suite=1, app="github-actions"):
        return {"name": name, "app": app, "conclusion": conclusion, "suite": suite}

    def full(self, suite):
        return [self.gate(name, suite=suite) for name in sorted(guard.REQUIRED)]

    # Fails if REQUIRED drops the jobs only a full run has.
    def test_quick_run_is_refused(self):
        for name in ("web-e2e", "tests / windows-full-shards / shards-summary"):
            for conclusion in ("skipped", None):
                with self.subTest(name=name, conclusion=conclusion):
                    runs = [r for r in self.full(1) if r["name"] != name]
                    if conclusion:
                        runs.append(self.gate(name, conclusion=conclusion))
                    self.assertIn("no successful full CI run", self.refusal(self.base, {"o/a": runs}))

    def test_required_jobs_exist_in_the_workflows(self):
        root = pathlib.Path(__file__).parents[1] / "workflows"
        ci = (root / "ci.yml").read_text(encoding="utf-8")
        for job in ("checks", "ci-gate", "web-e2e", "tests"):
            self.assertIn(f"\n  {job}:\n", ci)
        self.assertIn("\n  windows-full-shards:\n", (root / "ci-tests.yml").read_text(encoding="utf-8"))
        self.assertIn("\n  shards-summary:\n", (root / "ci-windows-shards.yml").read_text(encoding="utf-8"))

    def test_gate_alone_is_refused(self):
        self.assertIn("no successful full CI run",
                      self.refusal(self.base, {"o/a": [self.gate("ci-gate")]}))

    def test_gate_with_skipped_checks_is_refused(self):
        runs = {"o/a": [self.gate("ci-gate"), self.gate("checks", conclusion="skipped")]}
        self.assertIn("no successful full CI run", self.refusal(self.base, runs))

    def test_foreign_app_is_refused(self):
        runs = {"o/a": [self.gate("ci-gate", app="other"), self.gate("checks")]}
        self.assertIn("no successful full CI run", self.refusal(self.base, runs))

    def test_gate_and_checks_in_different_suites_are_refused(self):
        runs = {"o/a": [self.gate("ci-gate", suite=1), self.gate("checks", suite=2)]}
        self.assertIn("no successful full CI run", self.refusal(self.base, runs))

    def test_unrelated_success_is_refused(self):
        for runs in (
            {"o/a": [self.gate("checks")]},
            {"o/a": [self.gate("ci-gate"), self.gate("lint")]},
        ):
            with self.subTest(runs=runs):
                self.assertIn("no successful full CI run", self.refusal(self.base, runs))

    def merge(self, change):
        """main = a --no-ff merge of a branch; `change` also edits main first."""
        self.git("checkout", "-q", "-B", "work", self.base)
        head = self.commit_file("feature", "f")
        self.git("checkout", "-q", "-B", "line", self.base)
        if change:
            self.commit_file("other", "o")
        self.git("merge", "-q", "--no-ff", "-m", "merge", head)
        merged = self.git("rev-parse", "HEAD")
        self.git("update-ref", "refs/remotes/origin/main", merged)
        return head, merged

    def commit_file(self, name, text):
        (pathlib.Path(self.repo) / name).write_text(text, encoding="utf-8")
        self.git("add", name)
        return self.commit(name)

    def gate_on(self, green_sha, sha):
        green = self.full(1)
        return guard.refusal(sha, "origin/main", ["o/a"], cwd=self.repo,
                             fetch=lambda _, commit: green if commit == green_sha else [])

    def test_merge_of_a_green_head_passes(self):
        head, merged = self.merge(change=False)
        self.assertIsNone(self.gate_on(head, merged))

    def test_green_head_does_not_cover_a_merge_with_other_content(self):
        head, merged = self.merge(change=True)
        self.assertIn("no successful full CI run", self.gate_on(head, merged))

    def test_lookup_error_is_refused(self):
        def fetch(repo, sha):
            raise subprocess.CalledProcessError(1, "gh", stderr="HTTP 403")

        reason = guard.refusal(self.base, "origin/main", ["o/a"], fetch=fetch, cwd=self.repo)
        self.assertIn("HTTP 403", reason)


class NoticesTests(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = pathlib.Path(tmp.name)

    def write(self, name, text):
        path = self.root / name
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(text, encoding="utf-8")
        return path.parent

    def test_go_and_npm_license_texts_are_included(self):
        goroot = self.write("go/LICENSE", "stdlib text").resolve()
        module = self.write("mod/LICENSE", "module text")
        self.write("mod/NOTICE", "module notice")
        package = self.write("mod/third_party/x/COPYING", "vendored text")
        self.write("mod/license.go", "package source")
        npm = self.write("react/license", "npm text")
        self.write("react/package.json", '{"version": "1.2.3"}')
        out = notices.render(
            [f"example.com/m\tv1.0.0\t{module}\t{package}"], goroot,
            {"MIT": [{"name": "react", "paths": [str(npm)]}]},
        )
        for want in ("stdlib text", "example.com/m v1.0.0", "module text", "module notice",
                     "third_party/x/COPYING", "vendored text", "react 1.2.3 (MIT)", "npm text"):
            self.assertIn(want, out)
        self.assertNotIn("package source", out)
        self.assertNotIn(str(self.root), out)

    def test_go_module_without_license_fails(self):
        module = self.write("mod/readme.txt", "x")
        with self.assertRaisesRegex(ValueError, "example.com/m"):
            notices.go_sections([f"example.com/m\tv1.0.0\t{module}\t{module}"])

    def test_npm_package_without_license_file_names_its_license(self):
        npm = self.write("p/package.json", '{"version": "2.0.0"}')
        out = notices.npm_sections({"ISC": [{"name": "p", "author": "A", "paths": [str(npm)]}]})
        self.assertIn("declared license: ISC", out[0])


if __name__ == "__main__":
    unittest.main()

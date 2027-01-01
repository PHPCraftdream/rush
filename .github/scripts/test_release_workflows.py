from pathlib import Path
import re
import unittest

ROOT = Path(__file__).resolve().parents[2]


class ReleaseWorkflowRegressionTests(unittest.TestCase):
    def test_build_commit_comes_from_checked_out_tree(self):
        workflow = (ROOT / ".github/workflows/publish-fork-npm.yml").read_text()
        build = workflow.split("- name: Build binaries and assemble npm packages", 1)[1]
        build = build.split("- name: Verify binary reports the expected version", 1)[0]
        self.assertIn('git rev-parse HEAD', build)
        self.assertNotIn('GITHUB_SHA', build)

    def test_publish_loop_skips_existing_packages_and_fails_closed(self):
        workflow = (ROOT / ".github/workflows/publish-fork-npm.yml").read_text()
        publish = workflow.split('- name: Publish to npm', 1)[1]
        self.assertIn('for pkg in $PACKAGES; do', publish)
        self.assertIn('PACKAGE="${PACKAGE_NAME}@${VERSION}"', publish)
        self.assertIn('npm view "$PACKAGE" version --json', publish)
        self.assertIn('Skipping already-published ${PACKAGE}', publish)
        self.assertIn('continue', publish)
        self.assertIn('npm publish "./dist/$pkg.tgz" --ignore-scripts $FLAGS', publish)
        self.assertIn('DRY_RUN: ${{ github.event_name != \'push\' }}', publish)
        self.assertIn('Dry-run packaging already-published ${PACKAGE}', publish)
        self.assertIn('FLAGS="$FLAGS --dry-run"', publish)
        self.assertRegex(publish, r'E404\|404 Not Found\|is not in this registry')
        self.assertIn('not a not-found response', publish)
        self.assertNotIn('already exists in the npm registry', publish)

    def test_publisher_is_isolated_from_build_job(self):
        workflow = (ROOT / ".github/workflows/publish-fork-npm.yml").read_text()
        build, publisher = workflow.split("\n  publish-npm:\n", 1)
        self.assertIn("  publish:\n", build)
        self.assertNotIn("secrets.NPM_TOKEN", build)
        self.assertIn("package-manager-cache: false", build)
        go_step = build.split("uses: actions/setup-go@", 1)[1].split("\n      - ", 1)[0]
        self.assertIn("\n          cache: false", go_step)
        self.assertNotIn("actions/cache", workflow)
        self.assertIn("npm pack --ignore-scripts", build)
        self.assertIn("upload-artifact", build)

        self.assertIn("needs: publish", publisher)
        self.assertIn("download-artifact", publisher)
        publish_step = publisher.split("- name: Publish to npm", 1)[1]
        integrity = publisher.split("- name: Publish to npm", 1)[0]
        self.assertIn("cmp - SHA256SUMS", integrity)
        self.assertIn('has("publishConfig")', integrity)
        self.assertNotIn("actions/checkout", publisher)
        self.assertNotIn("setup-go", publisher)
        self.assertNotIn("pnpm", publisher)
        self.assertNotIn("go build", publisher)
        self.assertEqual(workflow.count("secrets.NPM_TOKEN"), 1)
        step_head = publish_step.split("run:", 1)[0]
        self.assertIn("github.event_name == 'push'", step_head)

    def test_prerelease_with_build_metadata_does_not_use_latest(self):
        workflow = (ROOT / ".github/workflows/publish-fork-npm.yml").read_text()
        publish = workflow.split('- name: Publish to npm', 1)[1]
        self.assertIn('([.+]|$)', publish)
        match = re.match(r"^[0-9]+\.[0-9]+\.[0-9]+-([0-9A-Za-z-]+)([.+]|$)", "1.2.3-1+foo")
        self.assertIsNotNone(match)
        self.assertEqual(match.group(1), "1")
        self.assertIn('PUBLISH_TAG="${BASH_REMATCH[1]}"', publish)
        self.assertIn('PUBLISH_TAG="prerelease"', publish)

    def test_release_output_uses_injected_version_for_guard(self):
        version = (ROOT / "internal/kit/diag/version/version.go").read_text()
        test = (ROOT / "internal/kit/diag/version/version_test.go").read_text()
        workflow = (ROOT / ".github/workflows/publish-fork-npm.yml").read_text()
        self.assertIn('return "release " + releaseVersion', version)
        self.assertIn('injectedReleaseVersion("v0.2.0-alpha.1")', test)
        self.assertIn('[ "$previous" = "release" ] && [ "$tok" = "$EXPECTED" ]', workflow)
        self.assertIn('EXPECTED="${VERSION}"', workflow)
        self.assertNotIn('forkBaseVersion plus a', workflow)

    def test_publish_is_guarded_before_any_build(self):
        workflow = (ROOT / ".github/workflows/publish-fork-npm.yml").read_text()
        guard = workflow.index("check_release_commit.py")
        self.assertIn("fetch-depth: 0", workflow[:guard])
        self.assertIn("checks: read", workflow[:guard])
        step = workflow[workflow.index("- name: Require a commit on main"):guard]
        self.assertIn("if: github.event_name == 'push'", step)
        self.assertLess(guard, workflow.index("go build "))

    def test_license_notices_cover_every_built_target(self):
        workflow = (ROOT / ".github/workflows/publish-fork-npm.yml").read_text()
        table = workflow.split('TARGETS="', 1)[1].split('"', 1)[0]
        built = {f"{row.split()[2]}/{row.split()[3]}" for row in table.splitlines() if row.strip()}
        collect = workflow.split("- name: Collect third-party license texts", 1)[1]
        collect = collect.split("- name: Verify binary", 1)[0]
        listed = set(collect.split("for target in ", 1)[1].split(";", 1)[0].split())
        self.assertEqual(built, listed)
        template = (ROOT / "npm/platform/package.json.tmpl").read_text()
        self.assertIn('"THIRD_PARTY_NOTICES.txt"', template)

    def test_license_cache_includes_go_import_graph_after_setup_go(self):
        workflow = (ROOT / ".github/workflows/licenses.yml").read_text()
        setup = workflow.index('uses: actions/setup-go@')
        graph = workflow.index('Go import graph fingerprint')
        fingerprint = workflow.index('name: dependency fingerprint')
        restore = workflow.index('name: already verified since the last run?')
        scan = workflow.index('go-licenses" report ./...')
        self.assertLess(setup, graph)
        self.assertLess(graph, fingerprint)
        self.assertLess(fingerprint, restore)
        self.assertLess(restore, scan)
        self.assertIn('go list -deps', workflow)
        self.assertIn('GOOS="$goos"', workflow)
        self.assertIn('license-ok-v2-', workflow)


class CoverageWorkflowTests(unittest.TestCase):
    def read(self, name):
        return (ROOT / ".github/workflows" / name).read_text(encoding="utf-8")

    # Revert-check: dropping -count=1 from any Windows test command fails this.
    def test_windows_tests_skip_the_result_cache(self):
        commands = [
            line for line in self.read("ci-windows-shards.yml").splitlines()
            if line.strip().startswith(("go test ", "run: go test "))
        ]
        self.assertTrue(commands)
        for line in commands:
            self.assertIn("-count=1", line)

    # Revert-check: restoring `if: inputs.mode == 'full'` alone fails this.
    def test_lock_suites_run_in_the_quick_tier_when_selected(self):
        for name, source in (("ci-tests.yml", "inputs.linux_packages"),
                             ("ci-windows-shards.yml", "inputs.selection")):
            workflow = self.read(name)
            for package in ("internal/session/proc/sessionlock", "internal/serve/cmd/sessions/live",
                            "internal/serve/cmd/sessions/live/locks", "internal/serve/cmd/sessions/state"):
                self.assertIn(
                    f"contains(format(' {{0}} ', {source}), ' github.com/PHPCraftdream/rush/{package} ')",
                    workflow, name)

    # Revert-check: deleting the darwin step from ci.yml fails this.
    def test_darwin_is_cross_compiled_and_vetted(self):
        ci = self.read("ci.yml")
        self.assertIn('GOOS=darwin GOARCH="$arch" go build ./...', ci)
        self.assertIn('GOOS=darwin GOARCH="$arch" go vet ./...', ci)
        self.assertIn("for arch in amd64 arm64; do", ci)

    # Revert-check: removing the agent `continue` from test-ubuntu fails this.
    def test_ubuntu_groups_leave_agent_to_its_job(self):
        job = self.read("ci-tests.yml").split("\n  test-ubuntu:\n", 1)[1]
        job = job.split("\n  agent-ubuntu:\n", 1)[0]
        self.assertIn('if p == "github.com/PHPCraftdream/rush/internal/agent":', job)

    # Revert-check: renaming a matrix part without the gate fails this.
    def test_race_matrix_matches_gate_job_names(self):
        self.assertIn("part: [core, app, app-config]", self.read("ci-tests.yml"))
        gate = (ROOT / ".github/scripts/ci_gate_decide.py").read_text(encoding="utf-8")
        self.assertIn('for part in ("core", "app", "app-config")', gate)

    # Revert-check: giving both parts -run leaves tests unrun and fails this.
    def test_race_halves_of_app_cover_every_test(self):
        job = self.read("ci-tests.yml").split("\n  race-ubuntu:\n", 1)[1]
        self.assertIn("SELECT: ${{ matrix.part == 'app' && '-run' || '-skip' }}", job)
        self.assertIn('-timeout 30m "$SELECT" "^($(paste', job)

    # Revert-check: deleting any of these steps fails this.
    def test_hook_selftests_run_in_ci(self):
        ci = self.read("ci.yml")
        for script in ("check_list_test_packages.sh", "check_run_test_segment_retry_flags.sh",
                       "check_pre_push_fast_selftest.sh", "run_capped.ps1"):
            self.assertIn(f".githooks/{script}", ci)


if __name__ == "__main__":
    unittest.main()

"""Regression checks for the fork npm publish workflow wiring."""

import base64
import hashlib
import os
import pathlib
import re
import subprocess
import sys
import tempfile
import textwrap
import unittest

WORKFLOW = pathlib.Path(__file__).parents[1] / "workflows" / "publish-fork-npm.yml"


class PublishWorkflowTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.workflow = WORKFLOW.read_text(encoding="utf-8")

    def test_checkout_uses_the_validated_tag_output(self):
        validation = self.workflow.index("      - name: Validate requested release tag")
        emitted_tag = self.workflow.index('echo "tag=$TAG" >> "$GITHUB_OUTPUT"', validation)
        checkout = self.workflow.index("ref: ${{ steps.ver.outputs.tag }}")
        self.assertLess(validation, emitted_tag)
        self.assertLess(emitted_tag, checkout)
        self.assertIn('if [ "$EVENT_NAME" = "workflow_dispatch" ]; then\n            TAG="$INPUT_TAG"', self.workflow[validation:emitted_tag])
        self.assertIn('TAG="$REF_NAME"', self.workflow[validation:emitted_tag])
        self.assertIn(
            "grep -Eq '^npm-v[0-9]+\\.[0-9]+\\.[0-9]+(-[0-9A-Za-z.-]+)?(\\+[0-9A-Za-z.-]+)?$'",
            self.workflow[validation:emitted_tag],
        )

    def test_numeric_prerelease_uses_non_latest_channel(self):
        publish_start = self.workflow.index("# A prerelease is anything after the first hyphen")
        publish_end = self.workflow.index('echo "Publishing under dist-tag:', publish_start)
        logic = self.workflow[publish_start:publish_end]
        self.assertIn('if [[ "$VERSION" =~ ^[0-9]+\\.[0-9]+\\.[0-9]+-([0-9A-Za-z-]+)([.+]|$) ]]; then', logic)
        self.assertIn('if [[ "$PUBLISH_TAG" =~ ^[0-9]+$ ]]; then', logic)
        self.assertIn('PUBLISH_TAG="prerelease"', logic)
        self.assertIn('PUBLISH_TAG="latest"', logic)
        self.assertLess(logic.index('PUBLISH_TAG="prerelease"'), logic.index('PUBLISH_TAG="latest"'))

    def test_build_id_is_injected_from_the_tag_commit(self):
        build_start = self.workflow.index('BUILD_COMMIT="$(git rev-parse HEAD)"')
        build_end = self.workflow.index("# target triples:", build_start)
        build = self.workflow[build_start:build_end]
        self.assertRegex(build, r'BUILD_COMMIT="\$\(git rev-parse HEAD\)"')
        self.assertIn('BUILD_COMMIT="${BUILD_COMMIT:0:8}"', build)
        self.assertRegex(build, r'-X github\.com/PHPCraftdream/rush/internal/kit/diag/version\.Commit=\$\{BUILD_COMMIT\}')
        self.assertRegex(build, r'-X github\.com/PHPCraftdream/rush/internal/kit/diag/version\.BuildID=\$\{BUILD_COMMIT\}')
        self.assertEqual(
            re.findall(r'-X github\.com/PHPCraftdream/rush/internal/kit/diag/version\.(?:Commit|BuildID)=\$\{([^}]+)\}', build),
            ["BUILD_COMMIT", "BUILD_COMMIT"],
        )

    # Runs the real step with a fake npm. Fails without the integrity check: the
    # other platforms are then published next to a package of another build.
    @unittest.skipIf(sys.platform == "win32", "the step runs on Linux")
    def test_a_version_published_from_another_build_stops_the_release(self):
        step = self.workflow.split("      - name: Publish to npm\n", 1)[1].split("        run: |\n", 1)[1]
        packages = re.search(r'PACKAGES: "([^"]+)"', self.workflow).group(1).split()
        for published, code, sent in (("other", 1, 0), ("same", 0, 5), ("error", 1, 0)):
            with self.subTest(published=published), tempfile.TemporaryDirectory() as tmp:
                root = pathlib.Path(tmp)
                (root / "dist").mkdir()
                for pkg in packages:
                    (root / "dist" / f"{pkg}.tgz").write_bytes(pkg.encode())
                digest = hashlib.sha512(packages[0].encode() if published == "same" else b"other").digest()
                integrity = "sha512-" + base64.b64encode(digest).decode()
                present = "echo E500 >&2; exit 1" if published == "error" else f"echo {integrity}; exit 0"
                npm = root / "npm"
                npm.write_text(textwrap.dedent(f"""\
                    #!/usr/bin/env bash
                    if [ "$1" = publish ]; then echo "$2" >> "{root}/sent"; exit 0; fi
                    case "$2" in */{packages[0]}@*) {present};; esac
                    echo E404 >&2; exit 1
                    """), encoding="utf-8")
                npm.chmod(0o755)
                env = {**os.environ, "PATH": f"{root}:{os.environ['PATH']}", "RUNNER_TEMP": tmp, "SCOPE": "@s",
                       "PACKAGES": " ".join(packages), "VERSION": "npm-v1.2.3", "DRY_RUN": "false", "NODE_AUTH_TOKEN": "x"}
                run = subprocess.run(["bash", "-c", textwrap.dedent(step)], cwd=root, env=env, capture_output=True, text=True)
                self.assertEqual(run.returncode, code, run.stdout + run.stderr)
                log = root / "sent"
                self.assertEqual(len(log.read_text().splitlines()) if log.exists() else 0, sent)


if __name__ == "__main__":
    unittest.main()

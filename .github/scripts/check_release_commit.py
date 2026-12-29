"""Refuse to publish a commit that is not on main or has no green full CI run.

A guard against mistakes, not against someone who can push tags: the workflow
and this script come from the tagged commit.
"""

import argparse
import json
import subprocess
import sys

GATE = "ci-gate"
# The last two run only in a full CI run; a skipped job does not count.
REQUIRED = frozenset({GATE, "checks", "web-e2e", "tests / windows-full-shards / shards-summary"})


def on_main(sha, main_ref, cwd=None):
    code = subprocess.run(["git", "merge-base", "--is-ancestor", sha, main_ref], cwd=cwd).returncode
    if code not in (0, 1):
        raise RuntimeError(f"git merge-base failed with exit code {code}")
    return code == 0


def same_content(sha, cwd=None):
    """`sha` and its parents with the identical tree: a merge that changed nothing."""
    def git(*args):
        return subprocess.run(["git", *args], cwd=cwd, check=True, capture_output=True, text=True).stdout.split()

    tree = git("rev-parse", f"{sha}^{{tree}}")
    parents = git("rev-list", "--parents", "-n", "1", sha)[1:]
    return [sha] + [p for p in parents if git("rev-parse", f"{p}^{{tree}}") == tree]


def gate_runs(repo, sha):
    out = subprocess.run(
        [
            "gh", "api", "--paginate",
            f"repos/{repo}/commits/{sha}/check-runs?filter=all&per_page=100",
            "--jq",
            ".check_runs[] | {name, conclusion, app: .app.slug, suite: .check_suite.id}",
        ],
        check=True, capture_output=True, text=True,
    ).stdout
    return [json.loads(line) for line in out.splitlines() if line.strip()]


def is_green(run):
    return (
        run.get("name") in REQUIRED
        and run.get("app") == "github-actions"
        and run.get("conclusion") == "success"
    )


def green_suite(runs):
    """The one check_suite (non-null id) with every REQUIRED github-actions check
    successful, or None: runs from different suites do not combine."""
    by_suite = {}
    for run in runs:
        suite = run.get("suite")
        if suite is None or not is_green(run):
            continue
        by_suite.setdefault(suite, set()).add(run["name"])
    for suite, names in by_suite.items():
        if names == REQUIRED:
            return suite
    return None


def refusal(sha, main_ref, repos, fetch=gate_runs, cwd=None):
    """Return why `sha` must not be published, or None."""
    if not on_main(sha, main_ref, cwd):
        return f"commit {sha} is not on {main_ref}"
    errors = []
    # CI validates a branch head; the tag sits on its merge commit.
    for commit in same_content(sha, cwd):
        for repo in repos:
            try:
                runs = fetch(repo, commit)
            except (OSError, subprocess.CalledProcessError, ValueError) as exc:
                errors.append(f"{repo}: {getattr(exc, 'stderr', None) or exc}")
                continue
            # Any single suite with every required check counts:
            # cancelled runs of the same commit also end in ci-gate.
            if green_suite(runs) is not None:
                return None
    detail = f" (lookup errors: {'; '.join(errors)})" if errors else ""
    return f"commit {sha} has no successful full CI run ({GATE}) in {', '.join(repos)}{detail}"


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--sha", required=True)
    parser.add_argument("--main-ref", default="origin/main")
    parser.add_argument("--repo", action="append", required=True)
    args = parser.parse_args(argv)
    reason = refusal(args.sha, args.main_ref, args.repo)
    if reason:
        print(f"::error::refusing to publish: {reason}")
        return 1
    print(f"commit {args.sha} is on {args.main_ref} and passed {GATE}")
    return 0


if __name__ == "__main__":
    sys.exit(main())

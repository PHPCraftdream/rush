"""Fixture tests for the selector (stdlib unittest)."""

from __future__ import annotations

import os
import sys
import unittest

sys.path.insert(0, os.path.dirname(os.path.dirname(os.path.abspath(__file__))))

from ci_plan import golist, policy as pol, selector  # noqa: E402

MODULE = "github.com/PHPCraftdream/rush"


def _p(imp, imports=(), for_test=None, embeds=()):
    o = {
        "ImportPath": imp,
        "Dir": imp[len(MODULE):].lstrip("/") or ".",
        "Module": {"Path": MODULE, "Main": True},
    }
    if imports:
        o["Imports"] = list(imports)
    if for_test:
        o["ForTest"] = for_test
        o["ImportPath"] = f"{for_test} [{for_test}.test]"
    if embeds:
        o["EmbedFiles"] = list(embeds)
    return o


def _dep(imp, module):
    """Foreign-module dependency package (Module.Main absent)."""
    return {"ImportPath": imp, "Dir": "/go/pkg/mod/" + imp, "Module": {"Path": module}}


def stream(*objs):
    import json
    return "\n".join(json.dumps(o) for o in objs)


class GoListTests(unittest.TestCase):
    def test_parse_and_normalize(self):
        g = golist.parse_stream(
            stream(
                _p(MODULE, imports=[MODULE + "/internal/store/db"]),
                _p(MODULE + "/internal/store/db"),
                _p("unused", for_test=MODULE + "/internal/store/db"),
            ),
            "linux",
        )
        self.assertEqual(g.module, MODULE)
        self.assertIn(MODULE + "/internal/store/db", g.packages)
        # Synthetic variant normalized onto its owner; reverse edge built.
        self.assertEqual(
            g.reverse[MODULE + "/internal/store/db"], {MODULE}
        )

    def test_first_object_foreign_module_still_maps_main(self):
        foreign = "github.com/charmbracelet/x/ansi"
        g = golist.parse_stream(
            stream(
                _dep(foreign, foreign),
                _p(MODULE, imports=[MODULE + "/internal/kit/sys/shell"]),
                _p(MODULE + "/internal/kit/sys/shell"),
            ),
            "linux",
        )
        self.assertEqual(g.module, MODULE)
        self.assertIn(MODULE + "/internal/kit/sys/shell", g.packages)
        self.assertIn(MODULE + "/internal/kit/sys/shell", g.reverse)
        self.assertEqual(g.reverse[MODULE + "/internal/kit/sys/shell"], {MODULE})

    def test_embed_files_normalize_package_relative_and_root_paths(self):
        g = golist.parse_stream(
            stream(
                _p(MODULE + "/internal/agent/prompt/skills", embeds=["templates/prompt.md", "internal/skills/assets/icon.svg", "./nested/./diagram.svg"]),
                _p(MODULE, embeds=["web/index.html"]),
            ),
            "linux",
        )
        self.assertEqual(
            g.packages[MODULE + "/internal/agent/prompt/skills"].embeds,
            {"internal/agent/prompt/skills/templates/prompt.md", "internal/agent/prompt/skills/internal/skills/assets/icon.svg", "internal/agent/prompt/skills/nested/diagram.svg"},
        )
        self.assertEqual(g.packages[MODULE].embeds, {"web/index.html"})

    def test_no_main_module_raises(self):
        foreign = "github.com/example/dep"
        with self.assertRaises(golist.GraphError):
            golist.parse_stream(stream(_dep(foreign, foreign)), "linux")

    def test_malformed_raises(self):
        with self.assertRaises(golist.GraphError):
            golist.parse_stream("{not json", "linux")

    def test_empty_raises(self):
        with self.assertRaises(golist.GraphError):
            golist.parse_stream("  \n ", "linux")


class PolicyTests(unittest.TestCase):
    def setUp(self):
        self.pol = pol.load_policy(
            os.path.join(
                os.path.dirname(os.path.dirname(os.path.abspath(__file__))),
                "ci-policy.toml",
            )
        )

    def test_load(self):
        self.assertIn("internal/kit/sync/csync/", self.pol.core_prefixes)
        self.assertIn("internal/agent/safety/notify/", self.pol.native_required_prefixes)
        self.assertIn("cmd/tasklab", self.pol.race_roots)

    def test_glob_match_keeps_single_star_within_path_segment(self):
        self.assertTrue(pol.glob_match("internal/agent/templates/a.md", "internal/agent/templates/*.md"))
        self.assertFalse(pol.glob_match("internal/agent/templates/nested/a.md", "internal/agent/templates/*.md"))
        self.assertTrue(pol.glob_match("internal/agent/prompt/skills/nested/a.md", "internal/agent/prompt/skills/**/*.md"))
        self.assertTrue(pol.glob_match("internal/agent/prompt/skills/a.md", "internal/agent/prompt/skills/**/*.md"))
        self.assertFalse(pol.glob_match("docs/example.txt", "internal/agent/prompt/skills/**/*"))

    def test_prefix(self):
        self.assertTrue(pol.under_prefix("internal/store/db/x.sql", ["internal/store/db/"]))
        self.assertTrue(pol.under_prefix("internal/kit/sync/csync/a.go", ["internal/kit/sync/csync/"]))
        self.assertFalse(pol.under_prefix("internal/dbx/a.go", ["internal/store/db/"]))
        self.assertFalse(pol.under_prefix("outside/internal/store/db/x.sql", ["internal/store/db/"]))

    # Revert-check: policy.py `inert_patterns=list(raw.get("inert_patterns", []))`
    # in load_policy, and the conservative exact set in .github/ci-policy.toml.
    # Catches re-adding the over-broad "*.md" / "docs/**" / ".gitignore" /
    # "LICENSE*" patterns (the first three DO have Go readers; "LICENSE*"
    # glob-matched Go test filenames) or emptying the inert set.
    def test_real_policy_loads_top_level_inert_patterns(self):
        exact = [
            "docs/plans/*-ledger.tsv",
            "docs/plans/*-ledger.md",
            ".editorconfig",
            "renovate.json",
            "LICENSE",
        ]
        for pattern in exact:
            self.assertIn(pattern, self.pol.inert_patterns)
        self.assertTrue(self.pol.inert_patterns)
        self.assertCountEqual(self.pol.inert_patterns, exact)
        for banned in (
            "*.md", "docs/**", ".gitignore", "README.md", "docs/api/cli.md",
            "LICENSE*", ".githooks/*allowlist*.txt",
        ):
            self.assertNotIn(banned, self.pol.inert_patterns)

    # Revert-check: the [[non_go_mappings]] entry in .github/ci-policy.toml
    # mapping the exact guard ratchet DATA paths to their ACTUAL Go readers
    # (readAllow / filepath.Join(root, ".githooks", name) in
    # internal/serve/ops/verify/static/guards.go:342-343 called at guards.go
    # :28,32,36,40; pkgnames.go:42; layers.go:96,100; fixture trees built by
    # internal/serve/ops/verify/command_test.go:26,152). Deleting the entry —
    # or dropping any exact data path or either owner — sends data-only edits
    # back to unknown ownership (full, forbidden) or to partial selection.
    def test_real_policy_maps_guard_data_files_to_reader_packages(self):
        expected = [
            ".githooks/dir_entries_allowlist.txt",
            ".githooks/dir_files_allowlist.txt",
            ".githooks/file_size_allowlist.txt",
            ".githooks/file_size_900_allowlist.txt",
            ".githooks/pkg_names_allowlist.txt",
            ".githooks/layer_exceptions.txt",
            ".githooks/layer_test_exceptions.txt",
        ]
        for path in expected:
            self.assertEqual(
                pol.map_non_go(path, self.pol.non_go_mappings),
                ["internal/serve/ops/verify", "internal/serve/ops/verify/static"],
                path,
            )
        # The mapping must not leak onto other .githooks files.
        self.assertEqual(
            pol.map_non_go(".githooks/pre-push", self.pol.non_go_mappings), []
        )
        self.assertEqual(
            pol.map_non_go(".githooks/check_file_size.sh", self.pol.non_go_mappings), []
        )

    # Revert-check: moving always_run below the first [[non_go_mappings]]
    # header in .github/ci-policy.toml. TOML then binds the keys to the last
    # mapping table entry, load_policy's raw.get("always_run", []) returns [],
    # and guard changes stop forcing full mode. The exact set equality below
    # also fails on any drift of the entry list itself — including a
    # regression back to the blanket ".githooks/" prefix, which neither the
    # endswith(".txt") nor the "allowlist" substring check can catch.
    def test_real_policy_top_level_always_run_and_native_suffixes(self):
        # Exact set equality: a blanket ".githooks/" prefix entry is neither a
        # .txt file nor contains "allowlist", so the data-file check below
        # cannot catch it — only this equality can.
        self.assertEqual(
            set(self.pol.always_run),
            {
                ".githooks/check_*.sh",
                ".githooks/*selftest*",
                ".githooks/pre-push",
                ".github/scripts/",
                ".github/workflows/ci.yml",
                ".github/ci-policy.toml",
            },
        )
        self.assertEqual(len(self.pol.always_run), 6)
        # Exact native_suffixes set from the TOML, non-empty.
        self.assertEqual(
            set(self.pol.native_suffixes),
            {
                "_windows", "_darwin", "_linux", "_unix", "_posix",
                "_amd64", "_arm64", "_386", "_mips64",
            },
        )
        self.assertTrue(self.pol.native_suffixes)

    # Revert-check: the glob entries in .github/ci-policy.toml always_run
    # (".githooks/check_*.sh" etc., matched by policy.py hit_pattern).
    # Catches enumerating allowlist data files as explicit always_run
    # entries (string ".txt"/"allowlist" entries would make allowlist DATA
    # edits force full — forbidden). Re-widening to the old blanket
    # ".githooks/" prefix is caught instead by the exact-set always_run test
    # and the real-selector allowlist behavior test; deleting the guard
    # entries (script edits slipping through as tier1) is caught by the
    # exact-set always_run policy test and test_githooks_guard_script_change_forces_full,
    # not by this method.
    def test_real_policy_allowlist_data_files_not_enumerated_in_always_run(self):
        for entry in self.pol.always_run:
            self.assertFalse(entry.endswith(".txt"), entry)
            self.assertNotIn("allowlist", entry, entry)

    # Revert-check: policy.py under_prefix trailing-slash branch
    # (`if norm.startswith(p)`). Weakening the non-trailing branch to a raw
    # startswith would let ".githooksx/a.go" match prefix ".githooks".
    # Revert-check: delete the `.endswith(".go")` guard in policy.is_inert
    # (ci_plan/policy.py). With a deliberately OVERLAPPING glob the Go path
    # then matches and is reported inert; this direct test fails, independent
    # of the selector's Go-first ordering and of the real policy's exact
    # "LICENSE" entry (which cannot match the probe name on its own).
    def test_is_inert_never_matches_go_paths_even_for_overlapping_glob(self):
        overlapping = pol.Policy(inert_patterns=["LICENSE*", "docs/**"])
        self.assertTrue(pol.is_inert("LICENSE_notes.txt", overlapping))
        self.assertTrue(pol.is_inert("docs/x/y.txt", overlapping))
        self.assertFalse(pol.is_inert("LICENSE_probe_test.go", overlapping))
        self.assertFalse(pol.is_inert("docs/x/helper.go", overlapping))
        self.assertFalse(pol.is_inert("docs\\x\\helper.go", overlapping))

    def test_under_prefix_trailing_slash_and_dir_itself_semantics(self):
        self.assertEqual(pol.under_prefix(".githooks/check.sh", [".githooks/"]), ".githooks/")
        self.assertIsNone(pol.under_prefix(".githooks", [".githooks/"]))
        self.assertEqual(pol.under_prefix(".githooks", [".githooks"]), ".githooks")
        self.assertIsNone(pol.under_prefix(".githooksx/a.go", [".githooks"]))

    # Revert-check: policy.py hit_pattern prefix-vs-glob dispatch
    # (`if p.endswith("/"): under_prefix ... else: glob_match`). Collapsing
    # both branches to glob_match (or both to prefix matching) breaks either
    # the ".github/scripts/" directory prefix or the ".githooks/check_*.sh"
    # glob used by always_run. Each named pattern is asserted to match its own
    # path and ONLY that path, so every always_run branch matters uniquely.
    def test_hit_pattern_glob_and_prefix_semantics(self):
        pats = [
            ".githooks/check_*.sh", ".githooks/*selftest*",
            ".githooks/pre-push", ".github/scripts/",
        ]
        self.assertEqual(pol.hit_pattern(".githooks/check_file_size.sh", pats), ".githooks/check_*.sh")
        # selftest scripts also match check_*.sh; first match wins, and the
        # dedicated *selftest* entry covers any future non-check_* selftests.
        self.assertIsNotNone(pol.hit_pattern(".githooks/check_layers_selftest.sh", pats))
        # The exact pre-push hook path matches ONLY the ".githooks/pre-push"
        # entry (no check_*.sh / *selftest* / scripts-prefix collision), so
        # deleting that entry uniquely fails this assertion.
        self.assertEqual(pol.hit_pattern(".githooks/pre-push", pats), ".githooks/pre-push")
        self.assertIsNone(pol.hit_pattern(".githooks/pre-push", [p for p in pats if p != ".githooks/pre-push"]))
        self.assertEqual(pol.hit_pattern(".github/scripts/ci_plan.py", pats), ".github/scripts/")
        self.assertIsNone(pol.hit_pattern(".githooks/file_size_allowlist.txt", pats))
        self.assertIsNone(pol.hit_pattern(".githooks/pre-push-fast.sh", pats))
        self.assertIsNone(pol.hit_pattern(".githooksx/check_x.sh", pats))


class SelectionTests(unittest.TestCase):
    def setUp(self):
        self.pol = pol.Policy(
            native_required_prefixes=["internal/kit/sys/shell/"],
            core_prefixes=["internal/store/db/"],
            race_roots=["internal/agent"],
            fanout_max_packages=25,
            fanout_max_ratio=0.40,
        )
        # Real production policy, loaded from the repo's ci-policy.toml (path
        # derived from this file — no machine paths). Selection acceptance
        # tests for guard/allowlist handling must run against this so a
        # regression of .github/ci-policy.toml itself (e.g. back to the
        # blanket ".githooks/" prefix) fails here, not just in PolicyTests.
        self.real_pol = pol.load_policy(
            os.path.join(
                os.path.dirname(os.path.dirname(os.path.abspath(__file__))),
                "ci-policy.toml",
            )
        )
        objs = [
            _p(MODULE),
            _p(MODULE + "/internal/agent"),
            _p(MODULE + "/internal/store/db"),
            _p(MODULE + "/internal/ui", imports=[MODULE + "/internal/store/db"]),
        ]
        self.graphs = {
            os_name: golist.parse_stream(stream(*objs), os_name)
            for os_name in golist.TARGET_OSES
        }

    def test_report_heading_identifies_active_ci_plan(self):
        from ci_plan import report
        p = selector.Plan()
        p.selected = {os_name: [] for os_name in golist.TARGET_OSES}
        p.native_required = {"required": False, "reasons": []}
        md = report.summary_md(p)
        self.assertEqual("# CI plan", md.splitlines()[0])
        self.assertNotIn("shadow mode", md)
        self.assertNotIn("nothing runs", md)
        self.assertIn("## Unselected package counts", md)
        self.assertNotIn("Not run (unselected", md)

    def test_test_only_change_selects_owner_only(self):
        class R:
            base = "b"
            head = "h"
            merge_base = "b"
            base_tree_files = []
            changes = [
                type("C", (), {"status": "M", "path": "internal/agent/x_test.go", "old_path": None})()
            ]
        p = selector.plan(".", R(), self.graphs, self.pol)
        self.assertEqual(p.mode, "tier1")
        self.assertEqual(
            [e.package for e in p.selected["linux"]],
            [MODULE + "/internal/agent"],
        )
        self.assertIn(MODULE + "/internal/agent", p.race)

    def test_production_change_pulls_reverse_deps(self):
        class R:
            base = "b"
            head = "h"
            merge_base = "b"
            base_tree_files = []
            changes = [
                type("C", (), {"status": "M", "path": "internal/store/db/db.go", "old_path": None})()
            ]
        p = selector.plan(".", R(), self.graphs, self.pol)
        names = [e.package for e in p.selected["linux"]]
        self.assertIn(MODULE + "/internal/ui", names)
        # core prefix production change -> full fallback
        self.assertEqual(p.mode, "full")
        self.assertTrue(any("core prefixes" in f for f in p.fallbacks))
        # native decision independent
        self.assertFalse(p.native_required["required"])

    def test_native_prefix_and_suffix(self):
        class R:
            base = "b"
            head = "h"
            merge_base = "b"
            base_tree_files = []
            changes = [
                type("C", (), {"status": "M", "path": "internal/kit/sys/shell/shell_windows.go", "old_path": None})()
            ]
        p = selector.plan(".", R(), self.graphs, self.pol)
        self.assertTrue(p.native_required["required"])
        self.assertEqual(p.mode, "tier1")

    def test_unknown_ownership_falls_back(self):
        class R:
            base = "b"
            head = "h"
            merge_base = "b"
            base_tree_files = []
            changes = [
                type("C", (), {"status": "M", "path": "docs/mystery.bin", "old_path": None})()
            ]
        p = selector.plan(".", R(), self.graphs, self.pol)
        self.assertEqual(p.mode, "full")
        self.assertTrue(any("unknown ownership" in f for f in p.fallbacks))

    def test_sql_mapping_selects_db(self):
        self.pol.non_go_mappings = [
            pol.NonGoMapping(["internal/store/db/sql/*.sql"], ["internal/store/db"])
        ]
        class R:
            base = "b"
            head = "h"
            merge_base = "b"
            base_tree_files = []
            changes = [
                type("C", (), {"status": "M", "path": "internal/store/db/sql/stats.sql", "old_path": None})()
            ]
        p = selector.plan(".", R(), self.graphs, self.pol)
        names = [e.package for e in p.selected["linux"]]
        self.assertIn(MODULE + "/internal/ui", names)  # reverse dep of db
        self.assertTrue(any("core prefixes" in f for f in p.fallbacks))

    def test_deleted_package_consumers(self):
        class R:
            base = "b"
            head = "h"
            merge_base = "b"
            base_tree_files = [
                "internal/store/db/dead.go",
                "internal/agent/a.go",
            ]
            changes = [
                type("C", (), {"status": "D", "path": "internal/store/db/dead.go", "old_path": None})()
            ]
        p = selector.plan(".", R(), self.graphs, self.pol)
        names = [e.package for e in p.selected["linux"]]
        self.assertIn(MODULE + "/internal/ui", names)
        self.assertTrue(any(e["reason"].startswith("deleted") for e in p.not_run))

    def test_race_root_change_requires_native_lanes(self):
        class R:
            base = "b"
            head = "h"
            merge_base = "b"
            base_tree_files = []
            changes = [
                type("C", (), {"status": "M", "path": "internal/agent/x_test.go", "old_path": None})()
            ]
        p = selector.plan(".", R(), self.graphs, self.pol)
        self.assertTrue(p.native_required["required"])
        self.assertTrue(any("race_roots" in r for r in p.native_required["reasons"]))

    def test_race_root_change_runs_native_reverse_deps(self):
        objs = [
            _p(MODULE),
            _p(MODULE + "/internal/agent"),
            _p(MODULE + "/internal/app", imports=[MODULE + "/internal/agent"]),
            _p(MODULE + "/internal/store/db"),
            _p(MODULE + "/internal/ui", imports=[MODULE + "/internal/store/db"]),
        ]
        graphs = {
            os_name: golist.parse_stream(stream(*objs), os_name)
            for os_name in golist.TARGET_OSES
        }
        class R:
            base = "b"
            head = "h"
            merge_base = "b"
            base_tree_files = []
            changes = [
                type("C", (), {"status": "M", "path": "internal/agent/supervision.go", "old_path": None})()
            ]
        p = selector.plan(".", R(), graphs, self.pol)
        self.assertTrue(p.native_required["required"])
        darwin = [e.package for e in p.selected["darwin"]]
        windows = [e.package for e in p.selected["windows"]]
        self.assertIn(MODULE + "/internal/app", darwin)
        self.assertIn(MODULE + "/internal/app", windows)

    def test_windows_file_patterns_promote_to_full(self):
        self.pol.selector_full_patterns = [
            "internal/agent/**/*_windows.go",
            "internal/agent/**/*_windows_test.go",
        ]

        def plan_for(path):
            class R:
                base = "b"
                head = "h"
                merge_base = "b"
                base_tree_files = []
                changes = [type("C", (), {"status": "M", "path": path, "old_path": None})()]

            return selector.plan(".", R(), self.graphs, self.pol)

        for path in (
            "internal/agent/platform_windows.go",
            "internal/agent/platform_windows_test.go",
        ):
            with self.subTest(path=path):
                p = plan_for(path)
                self.assertEqual(p.mode, "full")
                self.assertTrue(any("selector full patterns" in f for f in p.fallbacks))

        # The linux path belongs to a package present in the fixture graph, so
        # this checks the suffix pattern rather than an unknown-owner fallback.
        self.assertNotEqual(plan_for("internal/ui/platform_linux.go").mode, "full")

    def test_always_run_guard_change_forces_full(self):
        self.pol.always_run = [".githooks/"]
        class R:
            base = "b"
            head = "h"
            merge_base = "b"
            base_tree_files = []
            changes = [
                type("C", (), {"status": "M", "path": ".githooks/check_file_size.sh", "old_path": None})()
            ]
        p = selector.plan(".", R(), self.graphs, self.pol)
        self.assertEqual(p.mode, "full")
        self.assertTrue(any("always-run" in f for f in p.fallbacks))

    def test_rename_both_paths_considered(self):
        class R:
            base = "b"
            head = "h"
            merge_base = "b"
            base_tree_files = []
            changes = [
                type("C", (), {"status": "R100", "path": "internal/agent/new_test.go", "old_path": "internal/agent/old_test.go"})()
            ]
        p = selector.plan(".", R(), self.graphs, self.pol)
        self.assertEqual(
            [e.package for e in p.selected["linux"]],
            [MODULE + "/internal/agent"],
        )

    # Revert-check: the REAL inert_patterns in .github/ci-policy.toml plus
    # selector.py's inert skip. Deleting any entry — or re-adding the
    # over-broad "*.md" / "docs/**" / ".gitignore" / "LICENSE*" patterns —
    # changes this plan. Each changed file here has an audited "no Go reader"
    # rationale (whole-repo `git grep` over "*.go") in
    # docs/plans/2026-12-06-cipolicy-ledger.md: plan ledgers (.tsv and this
    # lane's .md — comment references only) and editor/bot/legal files. The
    # exact "LICENSE" pattern must NOT be widened back to "LICENSE*":
    # that glob also matched Go test filenames (see the root Go test test
    # below), and the guard data .txt files are mapped, not inert.
    def test_inert_change_is_neither_unknown_nor_full(self):
        class R:
            base = "b"
            head = "h"
            merge_base = "b"
            base_tree_files = []
            changes = [
                type("C", (), {"status": "M", "path": "docs/plans/2026-11-23-session-ex-ledger.tsv", "old_path": None})(),
                type("C", (), {"status": "M", "path": "docs/plans/2026-12-06-cipolicy-ledger.md", "old_path": None})(),
                type("C", (), {"status": "M", "path": "renovate.json", "old_path": None})(),
                type("C", (), {"status": "M", "path": "LICENSE", "old_path": None})(),
                type("C", (), {"status": "M", "path": ".editorconfig", "old_path": None})(),
            ]
        p = selector.plan(".", R(), self.graphs, self.real_pol)
        self.assertEqual(p.mode, "tier1")
        self.assertEqual(p.fallbacks, [])
        self.assertEqual(p.selected["linux"], [])

    # Revert-check: policy.is_inert's `endswith(".go")` guard in
    # ci_plan/policy.py (and the inert check's placement AFTER Go ownership in
    # selector.py _owner_changes). A root Go TEST file whose FILENAME carries
    # an inert prefix (LICENSE_probe_test.go matching the old "LICENSE*")
    # must be classified as a Go change of the root package, test-only —
    # never skipped as inert (which would drop the owner from selection and
    # silently reduce verification). Reverting the guard or re-widening the
    # inert pattern fails here: the root package must be selected, tier1.
    def test_root_go_test_with_inert_prefix_filename_is_go_owned(self):
        class R:
            base = "b"
            head = "h"
            merge_base = "b"
            base_tree_files = []
            changes = [
                type("C", (), {"status": "M", "path": "LICENSE_probe_test.go", "old_path": None})()
            ]
        p = selector.plan(".", R(), self.graphs, self.real_pol)
        self.assertEqual(p.mode, "tier1")
        self.assertEqual(p.fallbacks, [])
        self.assertEqual(
            [e.package for e in p.selected["linux"]], [MODULE]
        )
        self.assertTrue(any("test-only" in r for e in p.selected["linux"] for r in e.reasons))

    # Revert-check: policy.py glob_match's `*`-within-segment rule as used by
    # inert_patterns — "docs/plans/*-ledger.md" must stay segment-confined.
    def test_inert_ledger_patterns_are_segment_confined(self):
        self.assertTrue(pol.is_inert("docs/plans/2026-12-06-cipolicy-ledger.md", self.real_pol))
        self.assertFalse(pol.is_inert("docs/plans/nested/2026-12-06-cipolicy-ledger.md", self.real_pol))
        # Exact "LICENSE" (never "LICENSE*") cannot match any Go filename.
        self.assertTrue(pol.is_inert("LICENSE", self.real_pol))
        self.assertFalse(pol.is_inert("LICENSE.md", self.real_pol))
        self.assertFalse(pol.is_inert("LICENSE_probe_test.go", self.real_pol))

    # Revert-check: selector.py `if pol.is_inert(path, polobj): continue` in
    # _owner_changes (over-broad skip would drop the Go change's owner entry),
    # plus golist.reverse_closure for the reverse-dep selection. Runs the REAL
    # loaded policy; internal/ui is not under any real core prefix and the
    # fixture fan-out stays under both thresholds, so the plan must stay
    # tier1 while the ledger markdown is skipped.
    def test_inert_change_alongside_leaf_go_change_selects_owner_and_reverse_deps(self):
        objs = [
            _p(MODULE),
            _p(MODULE + "/internal/ui"),
            _p(MODULE + "/internal/ui-cli", imports=[MODULE + "/internal/ui"]),
            _p(MODULE + "/internal/store/db"),
            # filler leaves keep fan-out ratio below 40% so the fixture
            # isolates inert handling from the fan-out full fallback
            _p(MODULE + "/internal/leaf1"),
            _p(MODULE + "/internal/leaf2"),
            _p(MODULE + "/internal/leaf3"),
        ]
        graphs = {
            os_name: golist.parse_stream(stream(*objs), os_name)
            for os_name in golist.TARGET_OSES
        }
        class R:
            base = "b"
            head = "h"
            merge_base = "b"
            base_tree_files = []
            changes = [
                type("C", (), {"status": "M", "path": "docs/plans/2026-12-06-cipolicy-ledger.md", "old_path": None})(),
                type("C", (), {"status": "M", "path": "internal/ui/widget.go", "old_path": None})(),
            ]
        p = selector.plan(".", R(), graphs, self.real_pol)
        self.assertEqual(p.mode, "tier1")
        names = [e.package for e in p.selected["linux"]]
        self.assertIn(MODULE + "/internal/ui", names)
        self.assertIn(MODULE + "/internal/ui-cli", names)  # reverse dep

    # Revert-check: the glob entries in .github/ci-policy.toml always_run
    # (".githooks/check_*.sh" etc.) matched by policy.py hit_pattern from
    # selector.py's guard loop. This test runs the REAL loaded policy
    # (self.real_pol), so reverting .github/ci-policy.toml to the blanket
    # ".githooks/" prefix (which made allowlist DATA edits force full —
    # forbidden) or deleting the guard entries fails here.
    def test_githooks_guard_script_change_forces_full(self):
        class R:
            base = "b"
            head = "h"
            merge_base = "b"
            base_tree_files = []
            changes = [
                type("C", (), {"status": "M", "path": ".githooks/check_file_size.sh", "old_path": None})()
            ]
        p = selector.plan(".", R(), self.graphs, self.real_pol)
        self.assertEqual(p.mode, "full")
        self.assertTrue(any("always-run" in f for f in p.fallbacks))

    # Revert-check: the exact ".githooks/pre-push" entry in
    # .github/ci-policy.toml always_run, matched via policy.hit_pattern's glob
    # branch. The path is chosen so ONLY that entry can match it (it is not a
    # check_*.sh script, not a *selftest*, and does not match any
    # [[non_go_mappings]] data path) — deleting the pre-push entry, or
    # hit_pattern losing glob dispatch, lets pre-push hook edits slip through
    # as tier1 and fails this test.
    def test_githooks_pre_push_change_forces_full(self):
        class R:
            base = "b"
            head = "h"
            merge_base = "b"
            base_tree_files = []
            changes = [
                type("C", (), {"status": "M", "path": ".githooks/pre-push", "old_path": None})()
            ]
        p = selector.plan(".", R(), self.graphs, self.real_pol)
        self.assertEqual(p.mode, "full")
        self.assertTrue(any(
            "always-run guard files changed: .githooks/pre-push" in f
            for f in p.fallbacks
        ))

    # Revert-check: the ".githooks/*selftest*" entry in .github/ci-policy.toml
    # always_run, matched via policy.py hit_pattern's glob branch (a selftest
    # script also matches check_*.sh; this entry covers any future non-check_*
    # selftests). Runs the REAL loaded policy: deleting the *selftest* entry —
    # or hit_pattern losing its glob dispatch — lets selftest edits slip
    # through as tier1.
    def test_githooks_selftest_script_change_forces_full(self):
        class R:
            base = "b"
            head = "h"
            merge_base = "b"
            base_tree_files = []
            changes = [
                # Not a check_*.sh name, so ONLY the ".githooks/*selftest*"
                # always_run entry can match it.
                type("C", (), {"status": "M", "path": ".githooks/custom_selftest.sh", "old_path": None})()
            ]
        p = selector.plan(".", R(), self.graphs, self.real_pol)
        self.assertEqual(p.mode, "full")
        self.assertTrue(any("always-run" in f for f in p.fallbacks))

    # Revert-check: the [[non_go_mappings]] guard-data entry in
    # .github/ci-policy.toml (owners internal/serve/ops/verify and
    # internal/serve/ops/verify/static — the actual readAllow readers in
    # static/guards.go:28-40, pkgnames.go:42, layers.go:96-100 — plus
    # selector.py's production mapping branch that adds the reverse-
    # dependency closure). A data-ONLY ratchet row edit must select BOTH
    # reader packages AND their reverse deps while staying tier1 (no
    # unknown-ownership full): deleting the mapping sends the edit to unknown
    # ownership (full — forbidden), re-marking the data inert drops the
    # readers from selection, and over-widening always_run to the blanket
    # ".githooks/" prefix forces full. The exact-set assertion on the
    # selected Linux packages catches over-selection too: any package beyond
    # precisely the reader owners plus their reverse dependencies fails.
    # Runs the REAL loaded policy.
    def test_githooks_allowlist_data_edit_selects_reader_packages_and_reverse_deps(self):
        objs = [
            _p(MODULE),
            _p(MODULE + "/internal/serve/ops/verify"),
            _p(MODULE + "/internal/serve/ops/verify/static"),
            # Actual reverse dependency (imports verify): must be selected.
            _p(MODULE + "/internal/serve/cmd/cli", imports=[MODULE + "/internal/serve/ops/verify"]),
            # Unrelated leaf must NOT be selected.
            _p(MODULE + "/internal/store/db"),
            # Filler leaves keep the fan-out ratio at/below 40% so the
            # fixture isolates guard-data handling from the fan-out full
            # fallback (3 selected seeds of 10 module packages).
            _p(MODULE + "/internal/leaf1"),
            _p(MODULE + "/internal/leaf2"),
            _p(MODULE + "/internal/leaf3"),
            _p(MODULE + "/internal/leaf4"),
            _p(MODULE + "/internal/leaf5"),
        ]
        graphs = {
            os_name: golist.parse_stream(stream(*objs), os_name)
            for os_name in golist.TARGET_OSES
        }
        class R:
            base = "b"
            head = "h"
            merge_base = "b"
            base_tree_files = []
            changes = [
                # One ratchet row appended to the dir-entries guard data.
                type("C", (), {"status": "M", "path": ".githooks/dir_entries_allowlist.txt", "old_path": None})()
            ]
        p = selector.plan(".", R(), graphs, self.real_pol)
        self.assertEqual(p.mode, "tier1")
        self.assertFalse(any("unknown ownership" in f for f in p.fallbacks))
        self.assertFalse(any("always-run" in f for f in p.fallbacks))
        names = [e.package for e in p.selected["linux"]]
        self.assertEqual(
            set(names),
            {
                MODULE + "/internal/serve/ops/verify",
                MODULE + "/internal/serve/ops/verify/static",
                MODULE + "/internal/serve/cmd/cli",
            },
        )

    # Revert-check: README.md and docs/api/cli.md are deliberately NOT inert
    # (Go tests read them: internal/serve/cmd/sessions/sessions_help_text_test.go:116,
    # sessions_operator_help_contract_test.go:64,
    # internal/serve/cmd/admin/serverctl/api/api_docs_lint_test.go:15).
    # .gitignore is likewise NOT inert (internal/kit/fs/fsext/ls.go:197) but is
    # asserted separately below. Each docs path is asserted INDEPENDENTLY so
    # inert-ing only one of them cannot mask the other: re-adding the
    # over-broad "*.md" / "docs/**" inert patterns would skip these
    # test-affecting changes, drop the unknown-ownership fallback, and fail.
    def test_readme_and_api_docs_changes_still_force_full(self):
        for path in ("README.md", "docs/api/cli.md"):
            with self.subTest(path=path):
                class R:
                    base = "b"
                    head = "h"
                    merge_base = "b"
                    base_tree_files = []
                    changes = [
                        type("C", (), {"status": "M", "path": path, "old_path": None})()
                    ]
                p = selector.plan(".", R(), self.graphs, self.real_pol)
                self.assertEqual(p.mode, "full")
                self.assertTrue(any("unknown ownership" in f for f in p.fallbacks))
                self.assertTrue(any(path in f for f in p.fallbacks))

    # Revert-check: .gitignore is deliberately NOT inert — read at runtime by
    # internal/kit/fs/fsext/ls.go:197 (and wired into rg ignores by
    # internal/agent/tools/toolcore/safe.go). Adding ".gitignore" to
    # inert_patterns would skip the change silently; the unknown-ownership
    # full fallback must stay.
    def test_gitignore_change_still_forces_full(self):
        class R:
            base = "b"
            head = "h"
            merge_base = "b"
            base_tree_files = []
            changes = [
                type("C", (), {"status": "M", "path": ".gitignore", "old_path": None})()
            ]
        p = selector.plan(".", R(), self.graphs, self.real_pol)
        self.assertEqual(p.mode, "full")
        self.assertTrue(any("unknown ownership" in f for f in p.fallbacks))

    # Revert-check: selector.py unknown-ownership branch
    # (`e = entry(fdir); e.unknown = True` in _owner_changes) feeding the
    # `unknown ownership` fallback in plan(). Reverting inert-skip placement so
    # ALL non-Go files are skipped would lose this safety net.
    def test_unknown_new_non_inert_file_still_forces_full(self):
        class R:
            base = "b"
            head = "h"
            merge_base = "b"
            base_tree_files = []
            changes = [
                type("C", (), {"status": "A", "path": "tools/mystery/newfile.xyz", "old_path": None})()
            ]
        p = selector.plan(".", R(), self.graphs, self.real_pol)
        self.assertEqual(p.mode, "full")
        self.assertTrue(any("unknown ownership" in f for f in p.fallbacks))
        self.assertTrue(any("tools/mystery/newfile.xyz" in f for f in p.fallbacks))


if __name__ == "__main__":
    unittest.main()

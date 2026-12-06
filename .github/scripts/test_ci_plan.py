"""Fixture tests for the selector (stdlib unittest)."""

from __future__ import annotations

import os
import pathlib
import sys
import tempfile
import unittest

sys.path.insert(0, os.path.dirname(os.path.dirname(os.path.abspath(__file__))))

from ci_plan import golist, goreader, policy as pol, selector  # noqa: E402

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

    # Revert-check: the EXACT-FULL always_run set in .github/ci-policy.toml
    # (top-level, loaded via policy.py load_policy
    # `always_run=list(raw.get("always_run", []))`). Full mode may be forced
    # by CI machinery ONLY: ci.yml, .github/scripts/, and the policy file.
    # Exact set equality fails on any drift — including a regression that
    # re-adds the old .githooks guard-script entries (guard scripts run in
    # the tier1 checks job and must never force full) or drops one of the
    # three exact CI-machinery causes.
    def test_real_policy_top_level_always_run_and_native_suffixes(self):
        self.assertEqual(
            set(self.pol.always_run),
            {
                ".github/workflows/ci.yml",
                ".github/scripts/",
                ".github/ci-policy.toml",
            },
        )
        self.assertEqual(len(self.pol.always_run), 3)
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
    # exact-set always_run policy test and
    # test_githooks_guard_script_change_is_tier1_no_packages, not by this
    # method.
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
            native_suffixes=["_windows", "_darwin", "_linux", "_unix", "_posix",
                             "_amd64", "_arm64", "_386", "_mips64"],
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
        # Revert-check (exact-full contract): selector.py plan() no longer
        # has a core-prefix full fallback (the removed block sat between the
        # always_run guard loop and the reverse closure at selector.py:331-338
        # in the cipolicy2 edit). A production change under a core prefix
        # (internal/store/db/ in self.pol.core_prefixes) keeps owner +
        # reverse-deps and stays tier1; re-adding the fallback (mode full,
        # "core prefixes" fallback string) fails here.
        self.assertEqual(p.mode, "tier1")
        self.assertEqual(p.fallbacks, [])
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

    # Revert-check (exact-full contract): selector.py _owner_changes' static
    # Go reader branch (goreader.reader_owners call) and plan()'s unowned
    # not_run block. A non-Go change with no embed/testdata/mapping evidence,
    # no matched Go literal, and not inert selects NO Go package and stays
    # tier1; the removed "unknown ownership" full fallback (selector.py,
    # cipolicy2 edit) would return mode full here and fail.
    def test_unowned_change_selects_nothing_and_stays_tier1(self):
        class R:
            base = "b"
            head = "h"
            merge_base = "b"
            base_tree_files = []
            changes = [
                type("C", (), {"status": "M", "path": "docs/mystery.bin", "old_path": None})()
            ]
        p = selector.plan(".", R(), self.graphs, self.pol, reader_index={})
        self.assertEqual(p.mode, "tier1")
        self.assertEqual(p.fallbacks, [])
        self.assertEqual(p.selected["linux"], [])
        self.assertTrue(any(
            e["package_or_suite"] == "docs/mystery.bin" and "no Go owner" in e["reason"]
            for e in p.not_run
        ))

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
        p = selector.plan(".", R(), self.graphs, self.pol, reader_index={})
        names = [e.package for e in p.selected["linux"]]
        self.assertIn(MODULE + "/internal/ui", names)  # reverse dep of db
        # Revert-check: same core-prefix removal as
        # test_production_change_pulls_reverse_deps — selector.py plan(), the
        # removed core-prefix fallback between the guard loop and the reverse
        # closure; a mapped production change under a core prefix stays tier1.
        self.assertEqual(p.mode, "tier1")
        self.assertEqual(p.fallbacks, [])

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

    # Revert-check (exact-full contract, as amended by the P1 native-Windows
    # promotion fix): selector.py plan() removed the generic
    # selector_full_patterns fallback (mode full / "selector full patterns"
    # fallback string). A selector_full_patterns hit no longer promotes
    # GENERically: for the exact internal/agent package the dedicated
    # promotion block (selector.py:368-389) adds the exact
    # "native evidence in internal/agent..." cause instead — covered by
    # test_agent_native_windows_evidence_promotes_to_full — while any OTHER
    # package's Windows-pattern file stays tier1 with owner selection and
    # GOOS filename native routing (see also
    # test_other_package_windows_pattern_stays_tier1_native). Re-adding the
    # old generic fallback (a fallback string other than the exact agent
    # reason) or dropping the native suffix evidence fails here.
    def test_windows_pattern_hits_select_owner_natively_not_full(self):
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

        # Windows-pattern file in a NON-agent package: tier1, native-routed.
        p = plan_for("internal/ui/platform_windows.go")
        self.assertEqual(p.mode, "tier1")
        self.assertEqual(p.fallbacks, [])
        self.assertEqual(
            [e.package for e in p.selected["windows"]],
            [MODULE + "/internal/ui"],
        )
        self.assertTrue(p.native_required["required"])

        # The linux path belongs to a package present in the fixture graph.
        p = plan_for("internal/ui/platform_linux.go")
        self.assertEqual(p.mode, "tier1")

    # Revert-check (P1 native-Windows promotion): selector.py plan()'s
    # agent promotion block — the `if windows_evidence and _agent_owner(path)
    # and agent_full_reason not in p.fallbacks:` append at selector.py:388-389
    # (windows_evidence at :383, _agent_owner at :368, exact reason string at
    # :373). The Windows native leg skips the exact internal/agent package
    # (its Windows coverage lives only in the full windows-full-shards
    # suite), so native Windows evidence selecting exact internal/agent must
    # promote to full with the exact reason; deleting the block (tier1) or
    # changing the reason string fails here.
    def test_agent_native_windows_evidence_promotes_to_full(self):
        self.pol.selector_full_patterns = [
            "internal/agent/**/*_windows.go",
            "internal/agent/**/*_windows_test.go",
        ]
        for path in (
            "internal/agent/platform_windows.go",
            "internal/agent/platform_windows_test.go",
        ):
            with self.subTest(path=path):
                class R:
                    base = "b"
                    head = "h"
                    merge_base = "b"
                    base_tree_files = []
                    changes = [type("C", (), {"status": "M", "path": path, "old_path": None})()]
                p = selector.plan(".", R(), self.graphs, self.pol)
                self.assertEqual(p.mode, "full")
                self.assertEqual(
                    p.fallbacks,
                    ["native evidence in internal/agent needs the full windows agent job"],
                )
                self.assertTrue(p.native_required["required"])

    # Revert-check (orchestrator P1 follow-up): the `win_stem` block placed
    # right before `p.mode = ...` in selector.py. (1) A GOOS_GOARCH stem such
    # as platform_windows_amd64_test.go in the agent root is Windows evidence;
    # (2) a Windows PRODUCTION file in a CHILD package that internal/agent imports makes
    # exact internal/agent part of the selected Windows set by reverse
    # dependency, and must also promote to full. Deleting the block (tier1)
    # fails both subtests; narrowing win_stem to `_windows(_test)?` fails (1).
    def test_agent_windows_arch_stem_and_child_package_promote_to_full(self):
        reason = "native evidence in internal/agent needs the full windows agent job"
        objs = [
            _p(MODULE),
            _p(MODULE + "/internal/agent", imports=[MODULE + "/internal/agent/sub"]),
            _p(MODULE + "/internal/agent/sub"),
        ]
        graphs = {
            os_name: golist.parse_stream(stream(*objs), os_name)
            for os_name in golist.TARGET_OSES
        }
        for path in (
            "internal/agent/platform_windows_amd64_test.go",
            "internal/agent/sub/sub_windows.go",
        ):
            with self.subTest(path=path):
                class R:
                    base = "b"
                    head = "h"
                    merge_base = "b"
                    base_tree_files = []
                    changes = [type("C", (), {"status": "M", "path": path, "old_path": None})()]
                p = selector.plan(".", R(), graphs, self.pol)
                self.assertEqual(p.mode, "full")
                self.assertIn(reason, p.fallbacks)

    # Revert-check (same block): a Windows file in a package that does NOT
    # feed internal/agent stays tier1 even when internal/agent exists.
    def test_windows_file_outside_agent_closure_stays_tier1(self):
        class R:
            base = "b"
            head = "h"
            merge_base = "b"
            base_tree_files = []
            changes = [type("C", (), {"status": "M", "path": "internal/ui/x_windows_amd64_test.go", "old_path": None})()]
        p = selector.plan(".", R(), self.graphs, self.pol)
        self.assertEqual(p.mode, "tier1")
        self.assertEqual(p.fallbacks, [])

    # Revert-check (P1 native-Windows promotion scoping): the same
    # selector.py promotion block (lines 368-389) must fire ONLY for the
    # exact internal/agent package. A Windows-pattern file in another
    # package (internal/ui) keeps the pre-existing behavior: tier1, owner +
    # reverse-deps selected normally, GOOS filename evidence routing it to
    # the native lanes. Re-widening _agent_owner (any package) or the
    # windows_evidence gate to all .go files forces full here and fails.
    def test_other_package_windows_pattern_stays_tier1_native(self):
        self.pol.selector_full_patterns = [
            "internal/agent/**/*_windows.go",
            "internal/agent/**/*_windows_test.go",
            "internal/ui/**/*_windows.go",
        ]
        class R:
            base = "b"
            head = "h"
            merge_base = "b"
            base_tree_files = []
            changes = [type("C", (), {"status": "M", "path": "internal/ui/platform_windows.go", "old_path": None})()]
        p = selector.plan(".", R(), self.graphs, self.pol)
        self.assertEqual(p.mode, "tier1")
        self.assertEqual(p.fallbacks, [])
        self.assertEqual(
            [e.package for e in p.selected["windows"]],
            [MODULE + "/internal/ui"],
        )
        self.assertTrue(p.native_required["required"])
        self.assertTrue(any("GOOS" in r or "GOARCH" in r for r in p.native_required["reasons"]))

    # Revert-check (P1 reader-scan union): selector.py _owner_changes now
    # runs the static Go reader scan for EVERY non-inert non-Go changed file
    # and UNIONs its owners with embed/testdata/mapping owners — the
    # reader_owners call at selector.py:151 sits BEFORE the `if mapped:`
    # branch. Previously the scan ran only when no mapped/embed/testdata
    # evidence existed, so an embed-covered file lost its Go-literal reader's
    # package. Here the changed file is an EmbedFiles entry of internal/agent
    # (package A) AND its exact path is a literal in internal/store/db
    # (package B); both owners (plus reverse deps) must be selected in a
    # tier1 plan. Moving the call back into an else-only branch
    # (selector.py:159 in the pre-fix edit) drops internal/store/db and
    # fails this test.
    def test_embed_and_literal_evidence_select_both_packages(self):
        objs = [
            _p(MODULE),
            # go list reports EmbedFiles relative to the package dir;
            # golist.py:123-129 re-prefixes the package dir, so pass the
            # dir-relative name to yield exactly internal/agent/data.bin.
            _p(MODULE + "/internal/agent", embeds=["data.bin"]),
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
            changes = [type("C", (), {"status": "M", "path": "internal/agent/data.bin", "old_path": None})()]
        readers = {"internal/agent/data.bin": {"internal/store/db"}}
        p = selector.plan(".", R(), graphs, self.pol, reader_index=readers)
        self.assertEqual(p.mode, "tier1")
        self.assertEqual(p.fallbacks, [])
        names = [e.package for e in p.selected["linux"]]
        self.assertIn(MODULE + "/internal/agent", names)      # embed owner
        self.assertIn(MODULE + "/internal/store/db", names)   # literal reader
        self.assertIn(MODULE + "/internal/ui", names)         # reverse dep of db

    # Revert-check (exact-full contract): selector.py plan() guard loop
    # (`if pol.hit_pattern(path, polobj.always_run)` -> fallback append ->
    # mode full) still honors the always_run list; with the fixture policy
    # narrowed to the CI machinery entry, a ci.yml change forces full.
    # Deleting the guard loop, or re-adding .githooks entries to the real
    # always_run set (caught by the exact-set policy test and the
    # real-policy guard tests below), fails here.
    def test_ci_machinery_always_run_entry_forces_full(self):
        self.pol.always_run = [".github/workflows/ci.yml"]
        class R:
            base = "b"
            head = "h"
            merge_base = "b"
            base_tree_files = []
            changes = [
                type("C", (), {"status": "M", "path": ".github/workflows/ci.yml", "old_path": None})()
            ]
        p = selector.plan(".", R(), self.graphs, self.pol, reader_index={})
        self.assertEqual(p.mode, "full")
        self.assertTrue(any("always-run" in f for f in p.fallbacks))

    # Revert-check (exact-full contract, positive): selector.py plan() guard
    # loop + policy.py hit_pattern prefix branch for the ".github/scripts/"
    # always_run entry in .github/ci-policy.toml. CI machinery is an EXACT
    # full cause: mode full and the linux plan expands to the whole module
    # inventory. Deleting the ".github/scripts/" entry (tier1) or breaking
    # the prefix branch fails here.
    def test_ci_scripts_change_is_exact_full_cause(self):
        class R:
            base = "b"
            head = "h"
            merge_base = "b"
            base_tree_files = []
            changes = [
                type("C", (), {"status": "M", "path": ".github/scripts/ci_plan/selector.py", "old_path": None})()
            ]
        p = selector.plan(".", R(), self.graphs, self.real_pol, reader_index={})
        self.assertEqual(p.mode, "full")
        self.assertTrue(any("always-run" in f for f in p.fallbacks))
        names = {e.package for e in p.selected["linux"]}
        self.assertEqual(
            names,
            {pkg.owner for pkg in self.graphs["linux"].packages.values()},
        )

    # Revert-check (exact-full contract, positive): the exact
    # ".github/workflows/ci.yml" glob entry in .github/ci-policy.toml
    # always_run (policy.py hit_pattern glob branch). Deleting the entry or
    # broadening CI machinery to all workflow files (e.g.
    # ".github/workflows/") fails: the exact entry alone matches ci.yml.
    def test_ci_workflow_change_is_exact_full_cause(self):
        class R:
            base = "b"
            head = "h"
            merge_base = "b"
            base_tree_files = []
            changes = [
                type("C", (), {"status": "M", "path": ".github/workflows/ci.yml", "old_path": None})()
            ]
        p = selector.plan(".", R(), self.graphs, self.real_pol, reader_index={})
        self.assertEqual(p.mode, "full")
        # CI machinery is NOT broadened to other workflow files.
        class R2(R):
            changes = [type("C", (), {"status": "M", "path": ".github/workflows/other.yml", "old_path": None})()]
        p2 = selector.plan(".", R2(), self.graphs, self.real_pol, reader_index={})
        self.assertEqual(p2.mode, "tier1")

    # Revert-check (exact-full contract, positive): the exact
    # ".github/ci-policy.toml" entry in .github/ci-policy.toml always_run.
    def test_ci_policy_change_is_exact_full_cause(self):
        class R:
            base = "b"
            head = "h"
            merge_base = "b"
            base_tree_files = []
            changes = [
                type("C", (), {"status": "M", "path": ".github/ci-policy.toml", "old_path": None})()
            ]
        p = selector.plan(".", R(), self.graphs, self.real_pol, reader_index={})
        self.assertEqual(p.mode, "full")

    # Revert-check (exact-full contract): selector.py plan() dep_files list
    # (repository-root exact paths "go.mod" / "go.sum" ONLY, on BOTH
    # ch.path and ch.old_path — selector.py, the
    # `if pth in ("go.mod", "go.sum")` guard inside the dep_files
    # comprehension after the EXACT full cause comment; reverting to a
    # ch.path-only or basename check to fail).
    # go.mod / go.sum at the root are exact full causes; go.work*/toolchain
    # files, ordinary changes, and NESTED non-root manifests (nested go.mod /
    # go.sum basenames, e.g. tools/x/go.mod) are NOT — the old broader tuple
    # (go.work.sum, go.work prefix, "toolchain" substring) or a
    # posixpath.basename match returning here fails this test.
    def test_dependency_manifests_are_exact_full_causes_and_go_work_is_not(self):
        for path, want_full in (
            ("go.mod", True),
            ("go.sum", True),
            ("go.work", False),
            ("go.work.sum", False),
            ("internal/toolchain/notes.txt", False),
            # Negative: nested non-root manifests must not force full.
            ("internal/agent/go.mod", False),
            ("tools/scratch/go.sum", False),
        ):
            with self.subTest(path=path, want_full=want_full):
                class R:
                    base = "b"
                    head = "h"
                    merge_base = "b"
                    base_tree_files = []
                    changes = [type("C", (), {"status": "M", "path": path, "old_path": None})()]
                p = selector.plan(".", R(), self.graphs, self.real_pol, reader_index={})
                self.assertEqual(p.mode, "full" if want_full else "tier1")

        # Rename/copy whose old_path is a root manifest: removal/rename of
        # go.mod / go.sum still defines/destroys the build universe.
        with self.subTest(case="old_path root manifest rename"):
            for path, old_path, want_full in (
                ("go.mod.backup", "go.mod", True),
                ("go.sum.backup", "go.sum", True),
                # Negative: nested old_path manifest must not force full.
                ("internal/agent/go.mod.bak", "internal/agent/go.mod", False),
            ):
                with self.subTest(path=path, old_path=old_path, want_full=want_full):
                    class R2:
                        base = "b"
                        head = "h"
                        merge_base = "b"
                        base_tree_files = []
                        changes = [type("C", (), {"status": "R100", "path": path, "old_path": old_path})()]
                    p = selector.plan(".", R2(), self.graphs, self.real_pol, reader_index={})
                    self.assertEqual(p.mode, "full" if want_full else "tier1")

    # Revert-check (exact-full contract item 1): selector.py plan() removed
    # fanout block — the count/ratio fallback appends between the per-OS
    # selection loop and the mode decision before the cipolicy2 edit. A
    # one-line change at the module root pulls a reverse-dependency closure
    # over ALL fixture packages (> fanout_max_packages and > ratio) yet
    # stays tier1 with every affected package retained per OS; re-adding
    # the fallbacks (mode full, expanded linux inventory) fails here.
    def test_fanout_never_promotes_to_full(self):
        objs = [_p(MODULE)]
        for i in range(60):
            objs.append(_p(MODULE + f"/internal/leaf{i}", imports=[MODULE]))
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
                type("C", (), {"status": "M", "path": "main.go", "old_path": None})()
            ]
        p = selector.plan(".", R(), graphs, self.real_pol, reader_index={})
        self.assertEqual(p.mode, "tier1")
        self.assertEqual(p.fallbacks, [])
        self.assertEqual(len(p.selected["linux"]), 61)
        self.assertEqual(len(p.selected["windows"]), 61)

    # Revert-check (exact-full contract item 1): selector.py plan() removed
    # the "deleted-owner ambiguity" fallback (formerly appended when more
    # than one deleted package dir was present). Multiple deleted packages
    # still select their surviving consumers per OS and stay tier1; the
    # base-tree consultation (`base_has_go`) and consumer seeding in the
    # resolve_owner None branch are what this test exercises.
    def test_deleted_owner_ambiguity_is_tier1_with_consumers(self):
        class R:
            base = "b"
            head = "h"
            merge_base = "b"
            base_tree_files = [
                "internal/store/db/dead.go",
                "internal/agent/old.go",
            ]
            changes = [
                type("C", (), {"status": "D", "path": "internal/store/db/dead.go", "old_path": None})(),
                type("C", (), {"status": "D", "path": "internal/agent/old.go", "old_path": None})(),
            ]
        p = selector.plan(".", R(), self.graphs, self.pol, reader_index={})
        self.assertEqual(p.mode, "tier1")
        self.assertFalse(any("deleted-owner ambiguity" in f for f in p.fallbacks))
        names = [e.package for e in p.selected["linux"]]
        self.assertIn(MODULE + "/internal/ui", names)  # db consumer

    # Revert-check (contract item 2 positive): selector.py _owner_changes
    # static Go reader branch (goreader.reader_owners) resolving hit dirs to
    # package owners via the union-graph longest-dir match, marked
    # production so the reverse-dep closure is added. A changed non-Go file
    # whose exact path appears as a decoded Go string literal selects the
    # literal's package owner plus reverse deps (tier1, no full).
    def test_go_literal_path_match_selects_owner_and_reverse_deps(self):
        class R:
            base = "b"
            head = "h"
            merge_base = "b"
            base_tree_files = []
            changes = [
                type("C", (), {"status": "M", "path": "internal/agent/templates/prompt.md", "old_path": None})()
            ]
        readers = {
            "internal/agent/templates/prompt.md": {"internal/agent"},
        }
        p = selector.plan(".", R(), self.graphs, self.pol, reader_index=readers)
        self.assertEqual(p.mode, "tier1")
        names = [e.package for e in p.selected["linux"]]
        self.assertIn(MODULE + "/internal/agent", names)

    # Revert-check (contract item 2, basename conservative overmatch):
    # goreader.reader_owners' basename branch
    # (`index.get(posixpath.basename(rel))`). A Go literal equal ONLY to the
    # changed file's basename selects the literal's package owner even when
    # the paths differ (documented conservative overmatch — extra tests,
    # never fewer). Deleting the basename branch (no selection, tier1) or
    # the exact-path branch fails this test.
    def test_go_literal_basename_match_selects_owner(self):
        class R:
            base = "b"
            head = "h"
            merge_base = "b"
            base_tree_files = []
            changes = [
                type("C", (), {"status": "M", "path": "docs/other/config.yaml", "old_path": None})()
            ]
        readers = {"config.yaml": {"internal/store/db"}}
        p = selector.plan(".", R(), self.graphs, self.pol, reader_index=readers)
        self.assertEqual(p.mode, "tier1")
        names = [e.package for e in p.selected["linux"]]
        self.assertIn(MODULE + "/internal/store/db", names)
        self.assertIn(MODULE + "/internal/ui", names)  # reverse dep

    # Revert-check: selector.py _owner_changes (test_only survival) and
    # plan()'s unowned-dir guard — the `if ch.unknown and not ch.production
    # and not ch.test_only: continue` line after the "selects NO Go package"
    # comment in plan(), plus the `if e.production: e.test_only = False` loop
    # at the end of _owner_changes. Regression: one PR changing an unowned
    # non-Go file (README.md) AND a *_test.go in the SAME package dir used to
    # merge into one _ChangeOwner (unknown=True, test_only then cleared),
    # and the guard dropped the whole package. Reverting either line (guard
    # back to `not ch.production`, or the loop back to
    # `if e.production or e.unknown`) fails this test.
    def test_unknown_plus_test_only_same_dir_still_selects_package(self):
        class R:
            base = "b"
            head = "h"
            merge_base = "b"
            base_tree_files = []
            changes = [
                type("C", (), {"status": "M", "path": "internal/agent/README.md", "old_path": None})(),
                type("C", (), {"status": "M", "path": "internal/agent/agent_test.go", "old_path": None})(),
            ]
        p = selector.plan(".", R(), self.graphs, self.pol, reader_index={})
        self.assertEqual(p.mode, "tier1")
        names = [e.package for e in p.selected["linux"]]
        self.assertIn(MODULE + "/internal/agent", names)

    # Unowned-only dir (no test-only companion) is still skipped: selects no
    # Go package even though the dir resolves to one. Revert-check:
    # selector.py _owner_changes marks an unmapped non-Go entry unowned
    # (unknown=True) with no production/test-only companion to rescue it, and
    # plan()'s unowned-dir guard — the `if ch.unknown and not ch.production
    # and not ch.test_only: continue` line after the "selects NO Go package"
    # comment in plan() — drops it. Reverting the guard to `not
    # ch.production` (or deleting it) lets the README.md alone select
    # internal/agent, failing this test.
    def test_unowned_only_dir_still_selects_nothing(self):
        class R:
            base = "b"
            head = "h"
            merge_base = "b"
            base_tree_files = []
            changes = [
                type("C", (), {"status": "M", "path": "internal/agent/README.md", "old_path": None})(),
            ]
        p = selector.plan(".", R(), self.graphs, self.pol, reader_index={})
        self.assertEqual(p.mode, "tier1")
        self.assertEqual([e.package for e in p.selected["linux"]], [])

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

    # Revert-check (exact-full contract): the EXACT always_run set in
    # .github/ci-policy.toml (only CI machinery) matched by policy.py
    # hit_pattern from selector.py's guard loop. This runs the REAL loaded
    # policy: .githooks guard script edits no longer force full — the guards
    # execute in the tier1 `checks` job of every run (ci.yml checks steps),
    # and a script edit selects no Go package (deterministic empty reader
    # index). Re-adding ".githooks/check_*.sh" to always_run (mode full)
    # or dropping the checks-job execution fails here.
    def test_githooks_guard_script_change_is_tier1_no_packages(self):
        class R:
            base = "b"
            head = "h"
            merge_base = "b"
            base_tree_files = []
            changes = [
                type("C", (), {"status": "M", "path": ".githooks/check_file_size.sh", "old_path": None})()
            ]
        p = selector.plan(".", R(), self.graphs, self.real_pol, reader_index={})
        self.assertEqual(p.mode, "tier1")
        self.assertEqual(p.fallbacks, [])
        self.assertEqual(p.selected["linux"], [])

    # Revert-check (exact-full contract): the exact ".githooks/pre-push"
    # path is NOT an always_run entry anymore. policy.py hit_pattern still
    # must not match it against the CI-machinery set (prefix-vs-glob dispatch
    # in ci_plan/policy.py), so a pre-push hook edit is tier1 with no
    # selected Go package. Re-adding the entry or collapsing hit_pattern's
    # prefix branch onto the ".github/scripts/" prefix (mode full) fails
    # here.
    def test_githooks_pre_push_change_is_tier1_no_packages(self):
        class R:
            base = "b"
            head = "h"
            merge_base = "b"
            base_tree_files = []
            changes = [
                type("C", (), {"status": "M", "path": ".githooks/pre-push", "old_path": None})()
            ]
        p = selector.plan(".", R(), self.graphs, self.real_pol, reader_index={})
        self.assertEqual(p.mode, "tier1")
        self.assertEqual(p.fallbacks, [])
        self.assertEqual(p.selected["linux"], [])

    # Revert-check (exact-full contract): the ".githooks/*selftest*" glob
    # entry was removed from always_run (exact set = CI machinery only, see
    # test_real_policy_top_level_always_run_and_native_suffixes).
    # A selftest script edit is tier1 with no selected Go package (guards run
    # in the tier1 checks job). Re-adding the *selftest* entry (mode full)
    # fails here.
    def test_githooks_selftest_script_change_is_tier1_no_packages(self):
        class R:
            base = "b"
            head = "h"
            merge_base = "b"
            base_tree_files = []
            changes = [
                # Not a check_*.sh name; would only ever have matched the
                # removed ".githooks/*selftest*" entry.
                type("C", (), {"status": "M", "path": ".githooks/custom_selftest.sh", "old_path": None})()
            ]
        p = selector.plan(".", R(), self.graphs, self.real_pol, reader_index={})
        self.assertEqual(p.mode, "tier1")
        self.assertEqual(p.fallbacks, [])
        self.assertEqual(p.selected["linux"], [])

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

    # Revert-check (contract item 2): README.md and docs/api/cli.md are NOT
    # inert, but under the exact-full contract an unknown no longer forces
    # full: with no Go-literal match (deterministic empty reader index)
    # they select no Go package and stay tier1. The removed
    # "unknown ownership" fallback (selector.py, cipolicy2 edit) returning
    # here, or re-adding "*.md"/"docs/**" inert patterns (which would
    # silently skip them), fails this test.
    def test_readme_and_api_docs_changes_stay_tier1_without_reader(self):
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
                p = selector.plan(".", R(), self.graphs, self.real_pol, reader_index={})
                self.assertEqual(p.mode, "tier1")
                self.assertEqual(p.fallbacks, [])
                self.assertEqual(p.selected["linux"], [])

    # Revert-check (contract item 2, positive reader): README.md IS read by
    # Go tests, so a Go literal "README.md" must select the literal's
    # package owner plus reverse deps (tier1). This pairs with the negative
    # test above: the difference is solely the static Go reader scan in
    # selector.py _owner_changes (goreader.reader_owners).
    def test_readme_with_go_literal_selects_reader_packages(self):
        class R:
            base = "b"
            head = "h"
            merge_base = "b"
            base_tree_files = []
            changes = [
                type("C", (), {"status": "M", "path": "README.md", "old_path": None})()
            ]
        readers = {"README.md": {""}}  # root package reads it
        p = selector.plan(".", R(), self.graphs, self.real_pol, reader_index=readers)
        self.assertEqual(p.mode, "tier1")
        names = [e.package for e in p.selected["linux"]]
        self.assertIn(MODULE, names)

    # Revert-check (contract item 2): .gitignore is NOT inert (read at
    # runtime by internal/kit/fs/fsext/ls.go:197). Under the exact-full
    # contract, with no literal match it selects nothing and stays tier1;
    # adding ".gitignore" to inert_patterns would skip it silently and the
    # old unknown-ownership full fallback is gone either way, so this test
    # pins the current tier1/no-selection outcome.
    def test_gitignore_change_stays_tier1_without_reader(self):
        class R:
            base = "b"
            head = "h"
            merge_base = "b"
            base_tree_files = []
            changes = [
                type("C", (), {"status": "M", "path": ".gitignore", "old_path": None})()
            ]
        p = selector.plan(".", R(), self.graphs, self.real_pol, reader_index={})
        self.assertEqual(p.mode, "tier1")
        self.assertEqual(p.selected["linux"], [])

    # Revert-check (contract item 2): selector.py _owner_changes' static Go
    # reader branch + plan()'s unowned not_run block. A brand-new non-Go
    # file with no evidence selects NO Go package and stays tier1 (never
    # full); it is surfaced as a not_run "no Go owner" entry instead. The
    # removed unknown-ownership full fallback (selector.py, cipolicy2 edit)
    # returning here fails.
    def test_unknown_new_non_inert_file_selects_nothing_tier1(self):
        class R:
            base = "b"
            head = "h"
            merge_base = "b"
            base_tree_files = []
            changes = [
                type("C", (), {"status": "A", "path": "tools/mystery/newfile.xyz", "old_path": None})()
            ]
        p = selector.plan(".", R(), self.graphs, self.real_pol, reader_index={})
        self.assertEqual(p.mode, "tier1")
        self.assertEqual(p.fallbacks, [])
        self.assertEqual(p.selected["linux"], [])
        self.assertTrue(any(
            e["package_or_suite"] == "tools/mystery/newfile.xyz"
            and "no Go owner" in e["reason"]
            for e in p.not_run
        ))


class GoReaderTests(unittest.TestCase):
    """Unit tests for the static Go reader scan (ci_plan/goreader.py)."""

    # Revert-check: goreader.string_literals' comment skipping (`//` line and
    # `/* */` block branches). A path mentioned only in a comment must NOT
    # count as reader evidence; re-enabling comment content (e.g. removing
    # the comment branches) makes the negative assertions fail.
    def test_comments_are_ignored(self):
        src = (
            "// docs/config.yaml is read here\n"
            "/* templates/prompt.md mentioned in a block comment */\n"
            "var x = \"real/config.yaml\"\n"
        )
        vals = goreader.string_literals(src)
        self.assertEqual(vals, ["real/config.yaml"])

    # Revert-check: goreader.string_literals' interpreted-string escape
    # decoding via _decode_escapes (\\n, \\t, \\\\, \\x, \\u branches).
    def test_escapes_are_decoded(self):
        src = 'var p = "internal/agent/templates/prompt.md\\n\\t\\x41\\u0042"'
        self.assertEqual(
            goreader.string_literals(src),
            ["internal/agent/templates/prompt.md\n\tAB"],
        )

    # Revert-check: goreader.string_literals' raw-string backtick branch and
    # rune-literal skipping (the "'" branch that would otherwise desynchronize
    # the scanner on apostrophes).
    def test_raw_strings_and_rune_literals(self):
        src = "const p = `docs/api/cli.md`\nvar r = 'x'\nvar q = `a` + `b`"
        self.assertEqual(goreader.string_literals(src), ["docs/api/cli.md", "a", "b"])

    # Revert-check: goreader.reader_index scans tracked .go files only and
    # maps literal value -> package dirs; goreader.reader_owners' exact-path
    # and basename branches. Uses temp tracked-style files on disk (no
    # machine paths in expectations).
    def test_reader_index_and_owners(self):
        with tempfile.TemporaryDirectory() as td:
            pkgdir = pathlib.Path(td) / "internal" / "agent"
            pkgdir.mkdir(parents=True)
            (pkgdir / "a.go").write_text(
                'package agent\n\nvar p = "internal/agent/templates/prompt.md"\n',
                encoding="utf-8",
            )
            (pkgdir / "a_test.go").write_text(
                'package agent_test\n\nvar b = "config.yaml"\n',
                encoding="utf-8",
            )
            index = goreader.reader_index(td, [
                "internal/agent/a.go",
                "internal/agent/a_test.go",
            ])
            self.assertEqual(
                index["internal/agent/templates/prompt.md"], {"internal/agent"}
            )
            self.assertEqual(goreader.reader_owners(index, "internal/agent/templates/prompt.md"), {"internal/agent"})
            self.assertEqual(goreader.reader_owners(index, "docs/elsewhere/config.yaml"), {"internal/agent"})
            self.assertEqual(goreader.reader_owners(index, "unrelated.bin"), set())

    # Revert-check: selector.plan end-to-end reader evidence path — covered by
    # SelectionTests.test_go_literal_path_match_selects_owner_and_reverse_deps.


if __name__ == "__main__":
    unittest.main()

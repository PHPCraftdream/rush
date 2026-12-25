"""Changed-package selection (design section 2, steps 1-15)."""

from __future__ import annotations

import os
import posixpath
import re
from dataclasses import dataclass, field

from . import golist, goreader, policy as pol

TARGET_OSES = golist.TARGET_OSES


class SelectionError(Exception):
    pass


@dataclass
class PkgSelection:
    package: str
    reasons: list[str] = field(default_factory=list)


@dataclass
class Plan:
    mode: str = "tier1"
    base: str = ""
    head: str = ""
    merge_base: str = ""
    selected: dict[str, list[PkgSelection]] = field(default_factory=dict)
    race: list[str] = field(default_factory=list)
    native_required: dict = field(
        default_factory=lambda: {"required": False, "reasons": []}
    )
    fallbacks: list[str] = field(default_factory=list)
    not_run: list[dict] = field(default_factory=list)
    totals: dict = field(default_factory=dict)


@dataclass
class _ChangeOwner:
    dirs: set[str] = field(default_factory=set)  # owning package dirs
    production: bool = False
    test_only: bool = False
    # Set when the dir's ONLY evidence for this changed file is a static Go
    # TEST-file read (goreader): the reading package is selected directly,
    # WITHOUT production classification or importer closure. If the same
    # dir/file also carries embed/testdata/mapping/.go evidence, production
    # dominates and the transitive reverse-dependency closure is retained.
    reader: bool = False
    reader_only: bool = False
    unknown: bool = False
    files: set[str] = field(default_factory=set)


def _file_dir(path: str) -> str:
    d = posixpath.dirname(path.replace("\\", "/"))
    return d


def _dir_owner(graph: golist.Graph, fdir: str) -> str | None:
    """Longest package dir that is a prefix of fdir (membership by dir)."""
    cur = fdir
    while True:
        owner = graph.dirs.get(cur)
        if owner is not None:
            return owner
        if cur == "":
            return None
        cur = posixpath.dirname(cur)


def _go_native_evidence(fname: str, polobj: pol.Policy) -> bool:
    stem = fname[:-3] if fname.endswith(".go") else fname
    for suf in polobj.native_suffixes:
        if stem.endswith(suf):
            return True
    return False


def _longest_dir(dirs: set[str], fdir: str) -> str | None:
    """Longest key in `dirs` that is fdir or an ancestor of fdir."""
    cur = fdir
    while True:
        if cur in dirs:
            return cur
        if cur == "":
            return None
        cur = posixpath.dirname(cur)


def _owner_changes(repo, graphs: dict, polobj: pol.Policy, readers) -> dict[str, _ChangeOwner]:
    """Map each changed package DIR to its change classification (per spec:
    test-only changes select the owning package; production/generated changes
    select owner + transitive reverse deps)."""
    owners: dict[str, _ChangeOwner] = {}
    union_dirs: set[str] = set()
    for g in graphs.values():
        union_dirs.update(g.dirs)
    base_go_dirs = {
        _file_dir(f)
        for f in repo.base_tree_files
        if f.endswith(".go") and not f.startswith("vendor/")
    }

    def entry(d: str) -> _ChangeOwner:
        return owners.setdefault(d, _ChangeOwner())

    for ch in repo.changes:
        paths = [ch.path]
        if ch.old_path:
            paths.append(ch.old_path)
        for path in paths:
            fdir = _file_dir(path)
            fname = posixpath.basename(path)
            if path.endswith(".go"):
                # Membership by directory prefix; tagged/generated variants
                # match by dir. Deleted/unknown dirs keep their own dir so the
                # base tree and consumer lookup can still run.
                d = _longest_dir(union_dirs, fdir)
                if d is None:
                    d = _longest_dir(base_go_dirs, fdir)
                owner_dir = d if d is not None else fdir
                e = entry(owner_dir)
                e.files.add(path)
                if fname.endswith("_test.go"):
                    e.test_only = True
                else:
                    e.production = True
            else:
                mapped: set[str] = set()
                for g in graphs.values():
                    for pkg in g.packages.values():
                        if path in pkg.embeds:
                            mapped.add(pkg.dir)
                if "/testdata/" in (fdir + "/"):
                    for g in graphs.values():
                        d = _longest_dir(set(g.dirs), fdir)
                        if d is not None:
                            mapped.add(d)
                mapped.update(pol.map_non_go(path, polobj.non_go_mappings))
                # Static Go reader scan (exact rule documented in
                # ci_plan/goreader.py): the changed file's normalized
                # repo-relative path is matched ONLY against genuine
                # repository-content reads — recognized file-reading API
                # calls (os.ReadFile / ioutil.ReadFile) with a literal path,
                # static literal filepath.Join, or the narrow same-file helper
                # shape expanded only at direct literal callsites (see the
                # goreader rule in README.md), resolved relative to the test
                # package dir and staying inside the repo. String mentions,
                # comments, and basename-only matches never count; temp/dynamic
                # path components are not mapped.
                # This scan runs for EVERY non-inert non-Go changed file
                # and is UNIONED with embed/testdata/mapping owners above
                # (revert-check: moving this reader_owners call back inside
                # an `if not mapped:` / else-only branch makes
                # test_embed_and_literal_evidence_select_both_packages
                # fail).
                # per-owner evidence: embed/testdata/mapping owners are
                # production, goreader test-read owners are reader-only,
                # INDEPENDENTLY — one package's embed does not make a
                # different package's test-read production.
                prod_dirs = set(mapped)
                reader_dirs: set[str] = set()
                if not pol.is_inert(path, polobj):
                    for hd in goreader.reader_owners(readers(), path):
                        d = _longest_dir(union_dirs, hd)
                        if d is not None:
                            reader_dirs.add(d)
                mapped.update(reader_dirs)
                if mapped:
                    for d in mapped:
                        e = entry(d)
                        e.files.add(path)
                        # Task #338: evidence is classified PER OWNER. An
                        # embed/testdata/non_go_mapping owner of this dir
                        # is a production-use owner (package + transitive
                        # importer closure). A goreader TEST-file read with
                        # no same-package production evidence selects the
                        # reading package DIRECTLY: marked reader-only, NOT
                        # production, so plan() seeds it without the
                        # reverse-dependency closure. A reader owner stays
                        # direct-only even when ANOTHER package embeds/maps
                        # the same changed file. (revert-check: making
                        # reader-only dirs production=True re-adds importer
                        # closure and fails the doc-read acceptance tests
                        # test_doc_read_by_tests_selects_reader_packages_without_importers
                        # and
                        # test_multiple_test_readers_same_doc_direct_only_no_importers.)
                        if d in prod_dirs:
                            e.production = True
                        else:
                            e.reader = True
                elif pol.is_inert(path, polobj):
                    # Inert paths (ci-policy.toml inert_patterns) provably
                    # cannot affect Go compilation or test ownership: skip
                    # them entirely so they are never classified as unknown
                    # ownership. Checked AFTER embed/testdata/mapping/reader
                    # evidence above, and policy is_inert never matches .go
                    # paths — an inert-pattern filename on a Go source/test
                    # (e.g. a root LICENSE_probe_test.go) keeps its Go owner.
                    continue
                else:
                    # No recognized test-reader/mapping/embed/testdata evidence:
                    # selects NO Go package and does NOT force full mode
                    # (recorded as an unowned change, see plan() not_run).
                    e = entry(fdir)
                    e.unknown = True
                    e.files.add(path)
    for e in owners.values():
        # Production evidence dominates; test_only must SURVIVE an unknown
        # (unowned non-Go) file merged into the same dir entry, or plan()
        # would drop the package for a PR touching e.g. README.md plus a
        # *_test.go in one package dir (revert-check: selector.py line ~279).
        if e.production:
            e.test_only = False
        e.reader_only = e.reader and not e.production and not e.test_only
    return owners


def plan(
    root: str,
    repo,
    graphs: dict[str, golist.Graph],
    polobj: pol.Policy,
    native_suffix_check=_go_native_evidence,
    reader_index: dict | None = None,
) -> Plan:
    p = Plan(
        base=repo.base,
        head=repo.head,
        merge_base=repo.merge_base,
    )
    linux_graph = graphs["linux"]
    module_packages = list(linux_graph.packages.values())

    def readers():
        # Lazy genuine-read index (see ci_plan/goreader.py): built only
        # when some non-Go change lacks embed/testdata/mapping/inert
        # evidence. Scans ONLY tracked head-tree *_test.go files (same
        # ls-tree basis as base_tree_files), reading checked-out contents —
        # consistent with the plan's checkout-based inputs. Test fixtures
        # without head_tree_files fall back to the base tree list. Tests may
        # inject a prebuilt index via reader_index for determinism.
        nonlocal _reader_index
        if _reader_index is None:
            if reader_index is not None:
                _reader_index = reader_index
                return _reader_index
            tree = getattr(repo, "head_tree_files", None)
            if tree is None:
                tree = repo.base_tree_files
            _reader_index = goreader.reader_index(
                root,
                [f for f in tree
                 if f.endswith(".go") and not f.startswith("vendor/")],
            )
        return _reader_index

    _reader_index = None

    owners = _owner_changes(repo, graphs, polobj, readers)


    def resolve_owner(d: str) -> str | None:
        """Accept a repo dir or an import path (e.g. policy mappings)."""
        for g in graphs.values():
            cand = g.dirs.get(d)
            if cand is not None:
                return cand
            if d in g.packages:
                return d
        return None

    def repo_rel(imp: str) -> str:
        for g in graphs.values():
            d = golist._repo_dir(g.module, imp)
            if d is not None:
                return d
        return imp

    # Seed set: package owners; production changes add reverse deps later.
    seeds: set[str] = set()
    production_seeds: set[str] = set()
    unknown_paths: list[str] = []
    deleted_dirs: list[str] = []

    for d, ch in sorted(owners.items()):
        owner = resolve_owner(d)
        if owner is None:
            # Directory is not a package in any head graph (deleted package or
            # unowned non-Go change). Consult base tree: was it a Go package
            # there? Unowned non-Go changes (ch.unknown, no recognized
            # test-reader evidence) are NOT deleted packages: they select no Go package.
            base_has_go = any(
                f.startswith((d + "/") if d else "")
                and f.endswith(".go")
                for f in repo.base_tree_files
            )
            if base_has_go or (
                any(ch.files) and not ch.unknown and not ch.reader_only
            ):
                deleted_dirs.append(d)
                # Surviving consumers: reverse closure from the deleted import
                # path, matched by dir across the union graph.
                for imp in {g.module + ("/" + d if d else "") for g in graphs.values()}:
                    production_seeds.add(imp)
                for f in sorted(ch.files):
                    p.not_run.append(
                        {
                            "os": "all",
                            "package_or_suite": d or ".",
                            "reason": f"deleted package (changed file {f}); consumers still selected",
                        }
                    )
            if ch.unknown:
                unknown_paths.extend(sorted(ch.files))
            continue
        # Unowned non-Go change (no embed/testdata/mapping/test-reader
        # evidence): selects NO Go package even when its directory
        # resolves to one; recorded as not_run coverage instead.
        # A test-only Go edit merged into the same dir entry keeps its
        # selection (production=False but test_only=True); only
        # unowned-only dirs are skipped here.
        if ch.unknown and not ch.production and not ch.test_only:
            unknown_paths.extend(sorted(ch.files))
            continue
        seeds.add(owner)
        # reader_only dirs are seeded directly (no production_seeds entry),
        # so they get NO reverse-dependency closure.
        if ch.production:
            production_seeds.add(owner)
        if ch.unknown:
            unknown_paths.extend(sorted(ch.files))

    # Unowned non-Go changes select no Go package and do NOT force full
    # mode; they are surfaced as not_run coverage entries instead. (The old
    # "unknown ownership" full fallback was removed — full mode now has
    # exact causes only; see the fallback block below.)
    for f in sorted(set(unknown_paths)):
        p.not_run.append(
            {
                "os": "all",
                "package_or_suite": f,
                "reason": "no Go owner (no embed/testdata/mapping/test-reader evidence); not selected",
            }
        )

    # EXACT full cause: dependency manifests go.mod / go.sum (and nothing
    # else — go.work*/toolchain files no longer force full). Repository-root
    # paths ONLY: a nested module file (e.g. tools/x/go.mod) does not define
    # this build universe. The manifests define the build universe itself, so
    # changed-package selection cannot describe their effect. A rename/copy
    # whose old_path is a root manifest (e.g. go.mod -> go.mod.backup) also
    # changes/removes it, so both ch.path and ch.old_path are matched against
    # the exact root strings only.
    dep_files = [
        pth
        for ch in repo.changes
        for pth in (ch.path, ch.old_path)
        if pth in ("go.mod", "go.sum")
    ]
    if dep_files:
        p.fallbacks.append(
            "dependency manifests changed (exact full cause): "
            + ", ".join(sorted(set(dep_files))[:10])
        )

    # Race roots: any change (production or test-only) in a package under
    # race_roots requires native lanes (concurrency-sensitive flakes).
    race_native: list[str] = []
    for d in owners:
        if pol.under_prefix((d + "/") if d else "internal/", polobj.race_roots):
            race_native.append(
                f"changed package {d} is under race_roots: concurrency-sensitive tests run on native lanes"
            )

    # Guard infrastructure: changes matching ci-policy.toml always_run force
    # full. Under the exact-full contract, always_run is EXACTLY the CI
    # machinery: .github/workflows/ci.yml, .github/scripts/, and
    # .github/ci-policy.toml. Guard SCRIPTS (.githooks/*) are deliberately
    # NOT here: they execute in the tier1 `checks` job of every run, so a
    # guard edit is validated by the checks job itself and must not force
    # full; a guard edit selects no Go package unless a tracked Go test genuinely
    # reads it according to goreader (static reader scan above).
    guard_hits = []
    for ch in repo.changes:
        for path in ([ch.path, ch.old_path] if ch.old_path else [ch.path]):
            if pol.hit_pattern(path, polobj.always_run):
                guard_hits.append(path)
    if guard_hits:
        p.fallbacks.append(
            "always-run guard files changed: " + ", ".join(sorted(set(guard_hits))[:10])
        )

    # P1 fix — native Windows evidence on the exact internal/agent package
    # must promote to full. The Windows native leg skips the exact
    # internal/agent package (ci-tests.yml runs agent subpackages and the
    # dedicated agent job only on ubuntu; the Windows agent coverage lives in
    # the full windows-full-shards suite), so a tier1 plan whose Windows
    # evidence selects exact internal/agent would leave that package
    # unverified on Windows. Any changed .go file that matches
    # selector_full_patterns OR carries Windows GOOS filename evidence AND
    # whose owner resolves to the exact internal/agent package therefore
    # adds the exact full cause below. Windows-pattern files in any other
    # package keep the tier1 + native-routing behavior unchanged.
    def _agent_owner(path: str) -> bool:
        d = _longest_dir(set(graphs["linux"].dirs), _file_dir(path))
        owner = graphs["linux"].dirs.get(d) if d is not None else None
        return owner == graphs["linux"].module + "/internal/agent"

    agent_full_reason = (
        "native evidence in internal/agent needs the full windows agent job"
    )
    for ch in repo.changes:
        for path in ([ch.path, ch.old_path] if ch.old_path else [ch.path]):
            if not path.endswith(".go"):
                continue
            fname = posixpath.basename(path)
            stem = fname[:-3]
            stem_notest = stem[:-5] if stem.endswith("_test") else stem
            windows_evidence = (
                pol.hit_pattern(path, getattr(polobj, "selector_full_patterns", []))
                or stem.endswith("_windows")
                or stem_notest.endswith("_windows")
            )
            if windows_evidence and _agent_owner(path) and agent_full_reason not in p.fallbacks:
                p.fallbacks.append(agent_full_reason)

    # NOTE (exact-full contract): selector_full_patterns and core_prefixes
    # NO LONGER promote to full. A hit on *_windows.go / *_windows_test.go
    # or a production change under a core prefix keeps the normal selected
    # set (owner + reverse-dependency closure per OS, however large); the
    # native GOOS/GOARCH filename check below still routes platform-suffix
    # files to the native lanes. Fan-out count/ratio likewise never
    # promotes: the selected changed packages plus their reverse dependency
    # closure are retained however many packages they touch.

    # Reverse closure over the union graph, then retain per-OS validity.
    closure_imports = golist.reverse_closure(list(graphs.values()), production_seeds)
    selected_imports = set(seeds) | closure_imports

    # Source guards: tests that read code they do not import. Selected
    # directly, without their own importers.
    guard_hits_by_import: dict[str, str] = {}
    changed_go = [
        pth
        for ch in repo.changes
        for pth in (ch.path, ch.old_path)
        if pth and pth.endswith(".go")
    ]
    for guard in polobj.source_guards:
        hit = next((f for f in changed_go if pol.under_prefix(f, guard.watch)), None)
        owner = resolve_owner(guard.package) if hit else None
        if owner is not None and owner not in selected_imports:
            guard_hits_by_import[owner] = hit
    selected_imports |= set(guard_hits_by_import)

    for os_name in TARGET_OSES:
        g = graphs[os_name]
        entries: list[PkgSelection] = []
        for imp in sorted(selected_imports):
            pkg = g.packages.get(imp)
            if pkg is None or imp not in selected_imports:
                continue
            reasons: list[str] = []
            d, ch = None, None
            for dd, cc in owners.items():
                if g.dirs.get(dd) == imp:
                    d, ch = dd, cc
                    break
            if ch is not None:
                if ch.reader_only and not ch.production:
                    reasons.append("changed package (test-only read)")
                else:
                    reasons.append(
                        "changed package"
                        + (" (test-only edit)" if ch.test_only else "")
                    )
            elif imp in guard_hits_by_import:
                reasons.append(f"source guard: reads {guard_hits_by_import[imp]}")
            else:
                reasons.append("reverse dependency of changed package")
            entries.append(PkgSelection(imp, reasons))
        p.selected[os_name] = entries

    # Fan-out count/ratio are reported nowhere: they never promote to full
    # (exact-full contract), and the selected closure is retained per OS
    # however large.

    # mode is full ONLY on exact causes: the CI-machinery always_run hits
    # above and the go.mod/go.sum manifests. Everything else stays tier1.
    # Windows GOOS evidence ANYWHERE in the change set (a *_windows[_arch]
    # [_test].go file or a selector_full_patterns hit, in any package) combined
    # with the exact internal/agent package in the selected Windows set:
    # the native Windows leg skips that package and its Windows suite lives
    # only in the full windows-full-shards run, so promote to full. This
    # covers reverse-dependency selection (a Windows file in a child package
    # that internal/agent imports) and GOOS_GOARCH stems such as
    # platform_windows_amd64_test.go, which the owner-only check above misses.
    win_stem = re.compile(r"_windows(_(amd64|arm64|386|arm))?(_test)?\.go$")
    agent_import = graphs["linux"].module + "/internal/agent"
    if (
        agent_import in selected_imports
        and agent_import in graphs["windows"].packages
        and agent_full_reason not in p.fallbacks
    ):
        for ch in repo.changes:
            hit = False
            for path in ([ch.path, ch.old_path] if ch.old_path else [ch.path]):
                if path.endswith(".go") and (
                    win_stem.search(posixpath.basename(path))
                    or pol.hit_pattern(path, getattr(polobj, "selector_full_patterns", []))
                ):
                    hit = True
            if hit:
                p.fallbacks.append(agent_full_reason)
                break

    p.mode = "full" if p.fallbacks else "tier1"
    if p.mode == "full":
        # Full Ubuntu: every module package on linux.
        p.selected["linux"] = [
            PkgSelection(pkg.owner, ["full fallback: " + p.fallbacks[0]])
            for pkg in sorted(module_packages, key=lambda x: x.owner)
        ]

    # Native requirement (independent of mode).
    nreq: list[str] = []
    for ch in repo.changes:
        for path in ([ch.path, ch.old_path] if ch.old_path else [ch.path]):
            if pol.under_prefix(path, polobj.native_required_prefixes):
                nreq.append(f"{path} under native_required_prefix")
            if path.endswith(".go"):
                fname = posixpath.basename(path)
                # A _windows_test.go-style file carries the GOOS evidence in
                # the stem before the _test marker; check both the raw stem
                # and the stem with a trailing "_test" stripped so platform
                # test files route to the native lanes too (exact-full
                # contract: selector_full_patterns no longer force full, so
                # this filename check is their native routing).
                stem = fname[:-3]
                stem_notest = stem[:-5] if stem.endswith("_test") else stem
                if (
                    native_suffix_check(fname, polobj)
                    or any(stem.endswith(s) or stem_notest.endswith(s)
                           for s in polobj.native_suffixes)
                ):
                    nreq.append(f"{path} has GOOS/GOARCH filename constraint")
    # Package present on one OS but absent on another = platform-specific code.
    for imp in selected_imports:
        presence = {os_name: imp in graphs[os_name].packages for os_name in TARGET_OSES}
        if len(set(presence.values())) > 1:
            nreq.append(
                f"package {imp} differs between OS graphs ("
                + ", ".join(f"{k}:{'yes' if v else 'no'}" for k, v in presence.items())
                + ")"
            )
    nreq.extend(race_native)
    nreq = sorted(set(nreq))
    p.native_required = {"required": bool(nreq), "reasons": nreq}

    # Race selection: closure intersecting race_roots (whole packages).
    race: list[str] = []
    for entry in p.selected["linux"]:
        if pol.under_prefix(repo_rel(entry.package), polobj.race_roots):
            race.append(entry.package)
    p.race = race

    # Not-run coverage: deleted files/packages.
    seen_del: set[str] = set()
    for ch in repo.changes:
        if ch.status != "D":
            continue
        for path in [ch.path, ch.old_path or ""]:
            if not path or path in seen_del:
                continue
            seen_del.add(path)
            d = _file_dir(path)
            gone = resolve_owner(d) is None
            reason = (
                "deleted package" if gone and path.endswith(".go")
                else "deleted file"
            )
            p.not_run.append(
                {"os": "all", "package_or_suite": path, "reason": reason}
            )
    for os_name in TARGET_OSES:
        g = graphs[os_name]
        selected_names = {e.package for e in p.selected[os_name]}
        for owner in sorted(g.packages):
            pkg = g.packages[owner]
            if owner in selected_names:
                continue
            p.not_run.append(
                {"os": os_name, "package_or_suite": owner, "reason": "not selected"}
            )
        if race and os_name != "linux":
            p.not_run.append(
                {
                    "os": os_name,
                    "package_or_suite": "race",
                    "reason": "race suite runs on linux only",
                }
            )
    if p.mode == "tier1":
        for os_name in TARGET_OSES:
            p.not_run.append(
                {
                    "os": os_name,
                    "package_or_suite": "security",
                    "reason": "security suites run in full mode only",
                }
            )
    for d in deleted_dirs:
        p.not_run.append(
            {"os": "all", "package_or_suite": d or ".", "reason": "deleted package"}
        )
    return p

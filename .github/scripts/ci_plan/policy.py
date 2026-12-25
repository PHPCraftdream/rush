"""Policy loading and path matching helpers (stdlib only)."""

from __future__ import annotations

import re
import tomllib
from dataclasses import dataclass, field


class PolicyError(Exception):
    pass


@dataclass
class NonGoMapping:
    patterns: list[str]
    owners: list[str]


@dataclass
class SourceGuard:
    """A test package that reads source it does not import."""

    package: str
    watch: list[str]


@dataclass
class Policy:
    native_required_prefixes: list[str] = field(default_factory=list)
    selector_full_patterns: list[str] = field(default_factory=list)
    core_prefixes: list[str] = field(default_factory=list)
    race_roots: list[str] = field(default_factory=list)
    fanout_max_packages: int = 25
    fanout_max_ratio: float = 0.40
    non_go_mappings: list[NonGoMapping] = field(default_factory=list)
    always_run: list[str] = field(default_factory=list)
    native_suffixes: list[str] = field(default_factory=list)
    inert_patterns: list[str] = field(default_factory=list)
    source_guards: list[SourceGuard] = field(default_factory=list)


def load_policy(path: str) -> Policy:
    try:
        with open(path, "rb") as fh:
            raw = tomllib.load(fh)
    except FileNotFoundError as exc:
        raise PolicyError(f"policy file not found: {path}") from exc
    except tomllib.TOMLDecodeError as exc:
        raise PolicyError(f"malformed policy {path}: {exc}") from exc

    mappings = []
    for m in raw.get("non_go_mappings", []):
        try:
            mappings.append(
                NonGoMapping(list(m["patterns"]), list(m["owners"]))
            )
        except KeyError as exc:
            raise PolicyError(f"non_go_mappings entry missing {exc}") from exc

    guards = []
    for g in raw.get("source_guards", []):
        try:
            guards.append(SourceGuard(str(g["package"]), list(g["watch"])))
        except KeyError as exc:
            raise PolicyError(f"source_guards entry missing {exc}") from exc

    try:
        return Policy(
            native_required_prefixes=list(raw["native_required_prefixes"]),
            selector_full_patterns=list(raw.get("selector_full_patterns", [])),
            core_prefixes=list(raw["core_prefixes"]),
            race_roots=list(raw["race_roots"]),
            fanout_max_packages=int(raw.get("fanout_max_packages", 25)),
            fanout_max_ratio=float(raw.get("fanout_max_ratio", 0.40)),
            non_go_mappings=mappings,
            always_run=list(raw.get("always_run", [])),
            native_suffixes=list(
                raw.get(
                    "native_suffixes",
                    ["_windows", "_darwin", "_linux", "_unix", "_amd64", "_arm64"],
                )
            ),
            inert_patterns=list(raw.get("inert_patterns", [])),
            source_guards=guards,
        )
    except KeyError as exc:
        raise PolicyError(f"policy missing required key {exc}") from exc


def under_prefix(path: str, prefixes: list[str]) -> str | None:
    """Return the first prefix that matches path (repo-relative, /-separated).

    A prefix without a trailing slash matches the directory itself or any
    descendant; a trailing slash requires descendants.
    """
    norm = path.replace("\\", "/")
    for p in prefixes:
        p = p.replace("\\", "/")
        if p.endswith("/"):
            if norm.startswith(p):
                return p
        else:
            if norm == p or norm.startswith(p + "/"):
                return p
    return None


def is_inert(path: str, polobj: "Policy") -> bool:
    """True if the path is explicitly inert: it cannot affect Go compilation
    or test ownership (see inert_patterns in ci-policy.toml). The selector
    skips inert paths, so they are never reported as "unknown ownership" and
    never force full mode on their own.

    SAFETY: a .go path is never inert, regardless of its name. Inert patterns
    are filename globs, so a root Go test like LICENSE_probe_test.go could
    match "LICENSE*"-style entries and be silently dropped from ownership —
    losing the owning package's selection. Reverting this guard (deleting the
    endswith(".go") check) fails
    test_root_go_test_with_inert_prefix_filename_is_go_owned.
    """
    if path.replace("\\", "/").endswith(".go"):
        return False
    return any(glob_match(path, p) for p in polobj.inert_patterns)


def hit_pattern(path: str, patterns: list[str]) -> str | None:
    """Match a changed path against a guard pattern list (always_run).

    Entries ending in "/" use the prefix semantics of under_prefix (the
    directory itself or any descendant); every other entry is a repo-path
    glob via glob_match (`*` confined to one segment, `**` recursive), so
    always_run can express both ".github/scripts/" and
    ".githooks/check_*.sh". Returns the first matching pattern or None.
    """
    for p in patterns:
        p = p.replace("\\", "/")
        if p.endswith("/"):
            if under_prefix(path, [p]):
                return p
        elif glob_match(path, p):
            return p
    return None


def glob_match(path: str, pattern: str) -> bool:
    """Match repository paths with `*` confined to a segment and `**` recursive."""
    norm = path.replace("\\", "/")
    pat = pattern.replace("\\", "/")
    pieces: list[str] = ["^"]
    i = 0
    while i < len(pat):
        if pat.startswith("**/", i):
            pieces.append("(?:.*/)?")
            i += 3
        elif pat.startswith("**", i):
            pieces.append(".*")
            i += 2
        elif pat[i] == "*":
            pieces.append("[^/]*")
            i += 1
        elif pat[i] == "?":
            pieces.append("[^/]")
            i += 1
        else:
            pieces.append(re.escape(pat[i]))
            i += 1
    pieces.append("$")
    return bool(re.match("".join(pieces), norm))


def map_non_go(path: str, mappings: list[NonGoMapping]) -> list[str]:
    owners: list[str] = []
    for m in mappings:
        if any(glob_match(path, p) for p in m.patterns):
            for o in m.owners:
                if o not in owners:
                    owners.append(o)
    return owners

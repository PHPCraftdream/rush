#!/usr/bin/env python3
"""Offline, read-only renderer for saved fork-CI handoff receipts."""
from __future__ import annotations

import argparse
import json
import re
import sys
from pathlib import Path

_SECRET = re.compile(
    r"(?im)(?P<header>\b(?:proxy-)?authorization)\s*[:=]\s*[^\r\n]*"
    r"|\b(?P<scheme>bearer|basic)\s+[^\s\"',;]+"
    r"|\bgh[pousr]_[A-Za-z0-9_]+|\bgithub_pat_[A-Za-z0-9_]+"
    r"|\b(?P<key>token|password|passwd|secret|api[_-]?key)\b\s*[:=]\s*"
    r"(?:\"[^\"\r\n]*\"|'[^'\r\n]*'|[^\s,;]+)"
    r"|\b(?P<word>token|secret)\s+[^\s,;]+"
)


def _redact(match):
    if match.group("header"):
        return match.group("header") + ": [REDACTED]"
    if match.group("scheme"):
        return match.group("scheme") + " [REDACTED]"
    if match.group("key"):
        return match.group("key") + "=[REDACTED]"
    if match.group("word"):
        return match.group("word") + " [REDACTED]"
    return "[REDACTED]"


def _safe(value):
    return _SECRET.sub(_redact, str(value))


def _load(path, label):
    try:
        return json.loads(Path(path).read_text(encoding="utf-8"))
    except (OSError, UnicodeError, json.JSONDecodeError) as exc:
        raise ValueError(f"{label}: {_safe(exc)}") from None


def _obj(value):
    return isinstance(value, dict)


def _value(obj, *names):
    if not _obj(obj):
        return None
    for name in names:
        if name in obj:
            return obj[name]
    return None


def _same(a, b):
    return isinstance(a, str) and isinstance(b, str) and a.casefold() == b.casefold()


def _exact(a, b):
    return isinstance(a, str) and isinstance(b, str) and a == b


def _run_repo(run):
    repo = _value(run, "repository", "repo")
    return repo if isinstance(repo, str) else _value(repo, "full_name")


def _run_base(run):
    base = _value(run, "base_sha", "base")
    if isinstance(base, dict):
        base = base.get("sha")
    if isinstance(base, str):
        return base
    pulls = _value(run, "pull_requests")
    if isinstance(pulls, list) and len(pulls) == 1 and _obj(pulls[0]):
        branch = _value(pulls[0], "base")
        return _value(branch, "sha")
    return None


def _gate_result(gate):
    """Unwrap the documented offline envelope; accept legacy flat augmentation."""
    if _obj(gate) and "gate" in gate:
        return gate["gate"]
    return gate


def _gate_shape_missing(result):
    """Return explicit evidence gaps in a raw ci_gate_decide.py result."""
    if not _obj(result):
        return ["gate result object"]
    missing = []
    verdict = result.get("verdict")
    if not isinstance(verdict, str) or verdict != "pass":
        missing.append("gate verdict is pass")
    if not isinstance(result.get("reason"), str):
        missing.append("gate reason string")
    if not isinstance(result.get("jobs"), dict):
        missing.append("gate jobs object")
    if not isinstance(result.get("not_run"), list):
        missing.append("gate not_run list")
    return missing


def _gate_matches(gate, repo, workflow, head, base, attempt, run_id, validation_ref):
    if not _obj(gate):
        return False
    # The envelope binds the raw ci_gate_decide.py result to the selected run.
    binding = gate
    result = _gate_result(gate)
    if _gate_shape_missing(result):
        return False
    if result.get("verdict") != "pass":
        return False
    grepo = _value(binding, "repository")
    bound_ref = _value(binding, "validation_ref")
    bound_run_id = _value(binding, "run_id")
    return (_same(grepo, repo) and _exact(_value(binding, "workflow"), workflow)
            and _exact(bound_ref if bound_ref is not None else validation_ref, validation_ref)
            and _same(_value(binding, "head"), head)
            and _same(_value(binding, "base"), base)
            and str(_value(binding, "run_attempt")) == str(attempt)
            and run_id is not None and bound_run_id is not None
            and str(bound_run_id) == str(run_id))


def render(repo, workflow, head, base, requested_attempt, runs, gate, watch_exit,
           watch_stderr="", push=None, watch_run_id=None):
    """Return a human report. Inputs are decoded saved evidence, never actions."""
    rows = runs if isinstance(runs, list) else runs.get("workflow_runs", []) if _obj(runs) else []
    if not isinstance(rows, list):
        rows = []
    gate_result = _gate_result(gate)
    gate_shape_missing = _gate_shape_missing(gate_result)
    run_lines = []
    selected = None
    exact = False
    ambiguous = False
    missing = []
    ci_missing = list(gate_shape_missing)
    # Preserve every supplied attempt in output; bind selection to the explicitly watched ID.
    matches = []
    for row in rows:
        if not _obj(row):
            run_lines.append("Run receipt: malformed row")
            continue
        attempt = _value(row, "run_attempt", "attempt")
        runid = _value(row, "id", "run_id")
        status, conclusion = row.get("status", "unknown"), row.get("conclusion", "unknown")
        run_repo, run_workflow, run_head = _run_repo(row), _value(row, "path", "workflow"), row.get("head_sha")
        run_base = _run_base(row)
        workflow_path = run_workflow.split("@", 1)[0] if isinstance(run_workflow, str) else run_workflow
        row_exact = (_same(run_repo, repo) and _exact(workflow_path, workflow) and _same(run_head, head))
        run_lines.append(f"Run id: {_safe(runid if runid is not None else 'unknown')}; attempt: {_safe(attempt if attempt is not None else 'unknown')}; status: {_safe(status)}; conclusion: {_safe(conclusion)}; exact-head match: {'yes' if row_exact else 'no'}")
        run_lines.append(f"  repo/workflow/head: {_safe(run_repo or 'unknown')} / {_safe(run_workflow or 'unknown')} / {_safe(run_head or 'unknown')}; base: {_safe(run_base or 'unknown')}")
        if str(attempt) == str(requested_attempt) and watch_run_id is not None and str(runid) == str(watch_run_id):
            matches.append((row, row_exact))
            if run_base is not None and not _same(run_base, base):
                missing.append("requested run base matches validation base")
    if matches:
        signatures = {json.dumps(item[0], sort_keys=True, ensure_ascii=False) for item in matches}
        ambiguous = len(signatures) > 1
        if not ambiguous:
            selected, exact = matches[0]
    if ambiguous:
        missing.append("ambiguous watched run rows")
    gate_ref = _value(gate, "validation_ref", "ref")
    selected_ref = _value(selected, "head_branch") if selected is not None else None
    validation_ref = gate_ref if gate_ref is not None else selected_ref
    lines = ["Offline CI handoff receipt", f"Requested repo: {_safe(repo)}",
             f"Requested workflow: {_safe(workflow)}", f"Validation ref: {_safe(validation_ref or 'unknown')}",
             f"Requested base/head: {_safe(base)} / {_safe(head)}"]
    lines.extend(run_lines)
    if watch_run_id is None:
        missing.append("watched run id")
    if selected is None:
        missing.append(f"requested run id/attempt {_safe(watch_run_id) if watch_run_id is not None else 'unknown'}/{_safe(requested_attempt)}")
    else:
        sid = _value(selected, "id", "run_id")
        if str(watch_run_id) != str(sid):
            missing.append("selected run matches watched run id")
        if not exact: missing.append("requested run repo/workflow/head identity")
        if selected.get("status") != "completed" or selected.get("conclusion") != "success":
            missing.append("observed successful completion for requested attempt")
        if not _gate_matches(gate, repo, workflow, head, base, requested_attempt, sid, validation_ref):
            ci_missing.append("matching passing gate receipt (repo/workflow/validation_ref/base/head/run id/attempt)")
        if selected_ref is None:
            ci_missing.append("selected run head_branch")
        elif not _exact(selected_ref, validation_ref):
            ci_missing.append("selected run head_branch matches validation_ref")
        lines.append(f"Selected run: id={_safe(sid if sid is not None else 'unknown')}; status={_safe(selected.get('status', 'unknown'))}; conclusion={_safe(selected.get('conclusion', 'unknown'))}")
    watch_ok = isinstance(watch_exit, int) and not isinstance(watch_exit, bool) and watch_exit == 0
    if not isinstance(watch_exit, int) or isinstance(watch_exit, bool):
        missing.append("saved watch-command exit code")
    elif watch_exit != 0:
        missing.append("watch command did not report successful completion (remote run status remains independent)")
    if not _obj(gate):
        ci_missing.append("structured gate receipt")
    lines.extend([f"Selected attempt: {_safe(requested_attempt)}", f"Exact-head match: {'yes' if exact else 'no'}",
                  f"Gate verdict/reason: {_safe(_value(gate_result, 'verdict') or 'unknown')} / {_safe(_value(gate_result, 'reason') or 'unknown')}"])
    jobs = _value(gate_result, "jobs")
    if isinstance(jobs, dict):
        lines.append("Gate jobs: " + _safe(json.dumps(jobs, sort_keys=True, ensure_ascii=False)))
    nr = _value(gate_result, "not_run")
    if nr is not None:
        lines.append("Gate not_run: " + _safe(json.dumps(nr, ensure_ascii=False, sort_keys=True)))
    if watch_exit != 0:
        lines.append(f"Watch evidence: timed out/failed (saved exit { _safe(watch_exit) }); remote conclusion is shown separately, not inferred.")
    if watch_stderr:
        lines.append("Watch stderr (saved): " + _safe(watch_stderr.rstrip("\r\n")))
    # Preserve supplied remote/ref and common refusal/retry variants literally, with
    # credentials redacted at display time; these strings are never parsed into actions.
    if push:
        remote = _value(push, "remote")
        ref = _value(push, "ref")
        refusal = _value(push, "refusal", "reason", "message", "push_refusal")
        retry = _value(push, "retry_time", "retry_at", "retry_after", "retry")
        refused = refusal is not None
        if refused:
            for label, value in (("push remote", remote), ("push ref", ref), ("push retry time", retry)):
                if value is None:
                    missing.append(label)
            lines.append(f"Push remote (verbatim): {_safe(remote if remote is not None else 'unknown')}")
            lines.append(f"Push ref (verbatim): {_safe(ref if ref is not None else 'unknown')}")
            lines.append(f"Push refusal (verbatim): {_safe(refusal)}")
            lines.append(f"Push retry time (verbatim): {_safe(retry if retry is not None else 'unknown')}")
        else:
            if remote is not None:
                lines.append(f"Push remote (verbatim): {_safe(remote)}")
            if ref is not None:
                lines.append(f"Push ref (verbatim): {_safe(ref)}")
            if refusal is not None:
                lines.append(f"Push refusal (verbatim): {_safe(refusal)}")
            if retry is not None:
                lines.append(f"Push retry time (verbatim): {_safe(retry)}")
        lines.append("Push state: blocked" if refused else "Push state: reported; human review required")
    lines.append("Missing evidence: " + ("; ".join(dict.fromkeys(missing + ci_missing)) if missing or ci_missing else "none"))
    green = (watch_ok and watch_run_id is not None and not ambiguous and not ci_missing and selected is not None and exact
             and selected.get("status") == "completed" and selected.get("conclusion") == "success"
             and not any(item == "requested run base matches validation base" for item in missing))
    lines.append("CI evidence: green" if green else "CI evidence: unknown/not green")
    if push and _value(push, "refusal", "reason", "message", "push_refusal") is not None:
        lines.append("Handoff state: blocked by push refusal")
    elif green:
        lines.append("Handoff state: human review required")
    else:
        lines.append("Handoff state: evidence incomplete; human review required")
    lines.append("Human next decision: independently review the exact diff, test/report evidence, refs and any refusal; decide whether to continue or stop. This report grants no integration permission.")
    lines.append("Review stop rule: fix reproducible P0/P1 this cycle; record P2/P3. Stop unless a new P0/P1, new subsystem, or explicit operator request warrants another review round.")
    return "\n".join(lines) + "\n"


def main(argv=None):
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("--repo", required=True); p.add_argument("--workflow", required=True)
    p.add_argument("--head", required=True); p.add_argument("--base", required=True)
    p.add_argument("--attempt", required=True); p.add_argument("--runs", required=True)
    p.add_argument("--gate", required=True); p.add_argument("--watch-exit", required=True, help="JSON file containing run_id and integer exit_code")
    p.add_argument("--watch-stderr", required=True, help="UTF-8 file containing saved stderr text")
    p.add_argument("--push", help="optional JSON push refusal receipt")
    args = p.parse_args(argv)
    try:
        runs, gate = _load(args.runs, "run receipt"), _load(args.gate, "gate receipt")
        exit_doc = _load(args.watch_exit, "watch exit receipt")
        if not isinstance(exit_doc, dict) or not isinstance(exit_doc.get("exit_code"), int) or isinstance(exit_doc.get("exit_code"), bool): raise ValueError("watch receipt must contain integer exit_code and run_id")
        exit_code = exit_doc["exit_code"]
        watch_run_id = exit_doc.get("run_id")
        if watch_run_id is not None and (not isinstance(watch_run_id, (str, int)) or isinstance(watch_run_id, bool) or not str(watch_run_id)):
            raise ValueError("watch receipt run_id must be a nonempty string or integer")
        stderr = Path(args.watch_stderr).read_text(encoding="utf-8")
        push = _load(args.push, "push receipt") if args.push else None
        print(render(args.repo, args.workflow, args.head, args.base, args.attempt, runs, gate, exit_code, stderr, push, watch_run_id), end="")
        return 0
    except (OSError, UnicodeError, ValueError) as exc:
        print(f"lane receipt: {_safe(exc)}", file=sys.stderr)
        return 2


if __name__ == "__main__":
    raise SystemExit(main())

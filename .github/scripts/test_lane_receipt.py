import ast
import importlib.util
import pathlib
import unittest

FILE = pathlib.Path(__file__).with_name("lane_receipt.py")
spec = importlib.util.spec_from_file_location("lane_receipt", FILE)
receipt = importlib.util.module_from_spec(spec)
spec.loader.exec_module(receipt)

REPO = "owner/fork"
WORKFLOW = ".github/workflows/ci.yml"
HEAD = "a" * 40
BASE = "b" * 40


def run(attempt, conclusion, *, repo=REPO, workflow=WORKFLOW, head=HEAD, base=BASE):
    return {"id": 91, "run_attempt": attempt, "status": "completed", "conclusion": conclusion,
            "repository": repo, "path": workflow, "head_sha": head, "base_sha": base,
            "head_branch": "validation/lane"}


def gate(attempt=2, *, verdict="pass", repo=REPO, workflow=WORKFLOW, head=HEAD, base=BASE, run_id=91):
    raw = {"verdict": verdict, "reason": "Full validation passed.",
           "jobs": {"checks": "success"}, "not_run": []}
    return {"repository": repo, "workflow": workflow, "validation_ref": "validation/lane",
            "base": base, "head": head, "run_id": run_id, "run_attempt": attempt,
            "gate": raw}


def render(*args, **kwargs):
    """Existing fixtures explicitly model their watched run through their unique row."""
    if "watch_run_id" not in kwargs:
        attempt, runs = args[4], args[5]
        rows = runs if isinstance(runs, list) else runs.get("workflow_runs", [])
        match = next((row for row in rows if str(row.get("run_attempt", row.get("attempt"))) == str(attempt)), None)
        kwargs["watch_run_id"] = str(match.get("id", match.get("run_id"))) if match else None
    return receipt.render(*args, **kwargs)


class LaneReceiptTests(unittest.TestCase):
    def test_exact_attempt_after_timeout(self):
        # Revert-check: render() must bind selected to run_attempt==requested_attempt,
        # not the last green attempt. The fixture ends with attempt 3 green but requests
        # timed-out attempt 2; selecting the latest green fails FIRST at the selected-run
        # assertion below (expected id 92 / timed_out, actual id 93 / success).
        fixture = [run(1, "failure"), run(2, "timed_out"), run(3, "success")]
        fixture[1]["id"], fixture[2]["id"] = 92, 93
        text = render(REPO, WORKFLOW, HEAD, BASE, 2, fixture, gate(2, run_id=92), 0)
        self.assertIn("Selected run: id=92; status=completed; conclusion=timed_out", text)
        self.assertIn("Run id: 93; attempt: 3; status: completed; conclusion: success", text)
        self.assertIn("Selected attempt: 2", text)
        self.assertIn("Gate verdict/reason: pass / Full validation passed.", text)
        self.assertIn('Gate jobs: {"checks": "success"}', text)
        self.assertIn('Gate not_run: []', text)
        self.assertIn("CI evidence: unknown/not green", text)
        # Human rerun coverage: attempt 1 and attempt 2 are both retained; attempt 2
        # is green only with its own corresponding gate receipt.
        rerun = render(REPO, WORKFLOW, HEAD, BASE, 2,
                               [run(1, "timed_out"), run(2, "success")], gate(2), 0)
        self.assertIn("Run id: 91; attempt: 1; status: completed; conclusion: timed_out", rerun)
        self.assertIn("Selected run: id=91; status=completed; conclusion=success", rerun)
        self.assertIn("CI evidence: green", rerun)

        # Revert-check: restoring whole-string path comparison first fails at
        # self.assertIn("CI evidence: green", api_path_text) below.
        # The suffix is accepted only for the exact workflow path; selected head_branch
        # remains independently bound to validation/lane.
        api_path_run = run(2, "success", workflow=".github/workflows/ci.yml@refs/heads/validation/lane")
        api_path_text = render(REPO, WORKFLOW, HEAD, BASE, 2,
                                       [api_path_run], gate(2), 0)
        self.assertIn("CI evidence: green", api_path_text)
        self.assertIn("Exact-head match: yes", api_path_text)

        # Mutation: a ref suffix must not make a different workflow path match. The
        # FIRST assertion below fails if path matching accepts the wrong workflow:
        # expected CI evidence: unknown/not green.
        wrong_path_run = run(2, "success", workflow=".github/workflows/other.yml@refs/heads/validation/lane")
        wrong_path_text = render(REPO, WORKFLOW, HEAD, BASE, 2,
                                         [wrong_path_run], gate(2), 0)
        self.assertIn("CI evidence: unknown/not green", wrong_path_text)
        self.assertIn("Exact-head match: no", wrong_path_text)

        # Mutation: render() uses case-insensitive workflow/ref identity instead of
        # exact matches. The FIRST assertion below fails if that production mutation
        # is made: expected CI evidence: unknown/not green.
        wrong_case_workflow = run(2, "success", workflow=".github/workflows/CI.yml")
        wrong_case_workflow_text = render(REPO, WORKFLOW, HEAD, BASE, 2,
                                                  [wrong_case_workflow], gate(2), 0)
        self.assertIn("CI evidence: unknown/not green", wrong_case_workflow_text)
        self.assertIn("Exact-head match: no", wrong_case_workflow_text)

        wrong_case_branch = run(2, "success")
        wrong_case_branch["head_branch"] = "Validation/Lane"
        wrong_case_branch_text = render(REPO, WORKFLOW, HEAD, BASE, 2,
                                                [wrong_case_branch], gate(2), 0)
        self.assertIn("CI evidence: unknown/not green", wrong_case_branch_text)
        self.assertIn("selected run head_branch matches validation_ref", wrong_case_branch_text)

        # Mutation: _gate_matches() allows absent selected/envelope run IDs to match
        # through str(None)==str(None). The FIRST assertion below fails if production
        # omits the present-ID requirement: expected CI evidence: unknown/not green.
        missing_id_run = run(2, "success")
        del missing_id_run["id"]
        missing_id_gate = gate(2)
        del missing_id_gate["run_id"]
        missing_id_text = render(REPO, WORKFLOW, HEAD, BASE, 2,
                                         [missing_id_run], missing_id_gate, 0)
        self.assertIn("CI evidence: unknown/not green", missing_id_text)
        self.assertIn("matching passing gate receipt", missing_id_text)

        # Mutation: if render() accepts a gate with raw gate['not_run'] removed, the FIRST
        # assertion below fails: expected Missing evidence: gate not_run list.
        incomplete_gate = gate(2)
        del incomplete_gate["gate"]["not_run"]
        incomplete_text = render(REPO, WORKFLOW, HEAD, BASE, 2,
                                         [run(2, "success")], incomplete_gate, 0)
        self.assertIn("Missing evidence: gate not_run list", incomplete_text)
        self.assertIn("CI evidence: unknown/not green", incomplete_text)
        no_envelope_ref = gate(2)
        del no_envelope_ref["validation_ref"]
        fallback = render(REPO, WORKFLOW, HEAD, BASE, 2, [run(2, "success")], no_envelope_ref, 0)
        self.assertIn("Validation ref: validation/lane", fallback)
        self.assertIn("CI evidence: green", fallback)
        no_run_base = run(2, "success")
        del no_run_base["base_sha"]
        no_base_text = render(REPO, WORKFLOW, HEAD, BASE, 2, [no_run_base], gate(), 0)
        self.assertIn("base: unknown", no_base_text)
        self.assertIn("CI evidence: green", no_base_text)
        wrong_run_base = run(2, "success", base="c" * 40)
        wrong_base_text = render(REPO, WORKFLOW, HEAD, BASE, 2, [wrong_run_base], gate(), 0)
        self.assertIn("Missing evidence: requested run base matches validation base", wrong_base_text)
        self.assertIn("CI evidence: unknown/not green", wrong_base_text)

        # Mutation: render() stops checking the requested run's head SHA. The first
        # failing assertion is "Run id: 91; attempt: 2; status: completed; conclusion: success; exact-head match: no";
        # identity evidence must also be missing.
        wrong_head = run(2, "success", head="c" * 40)
        wrong_head_text = render(REPO, WORKFLOW, HEAD, BASE, 2, [wrong_head], gate(), 0)
        self.assertIn("Run id: 91; attempt: 2; status: completed; conclusion: success; exact-head match: no", wrong_head_text)
        self.assertIn("Exact-head match: no", wrong_head_text)
        self.assertIn("Missing evidence: requested run repo/workflow/head identity", wrong_head_text)
        self.assertIn("CI evidence: unknown/not green", wrong_head_text)

        # Mutation: render() stops checking the requested run's repository. The first
        # failing assertion is Exact-head match: no; identity evidence must also be missing.
        wrong_repo = run(2, "success", repo="someone/else")
        wrong_repo_text = render(REPO, WORKFLOW, HEAD, BASE, 2, [wrong_repo], gate(), 0)
        self.assertIn("Run id: 91; attempt: 2; status: completed; conclusion: success; exact-head match: no", wrong_repo_text)
        self.assertIn("Exact-head match: no", wrong_repo_text)
        self.assertIn("Missing evidence: requested run repo/workflow/head identity", wrong_repo_text)
        self.assertIn("CI evidence: unknown/not green", wrong_repo_text)

        # Revert mutation: selection by requested attempt alone must fail: expected
        # Missing evidence: requested run id/attempt unknown/2.
        missing_runs_text = render(REPO, WORKFLOW, HEAD, BASE, 2, [], gate(), 0)
        self.assertIn("Missing evidence: watched run id", missing_runs_text)
        self.assertIn("CI evidence: unknown/not green", missing_runs_text)

        wrong_branch = run(2, "success")
        wrong_branch["head_branch"] = "other/ref"
        wrong_ref_text = render(REPO, WORKFLOW, HEAD, BASE, 2, [wrong_branch], gate(), 0)
        self.assertIn("selected run head_branch matches validation_ref", wrong_ref_text)
        self.assertIn("CI evidence: unknown/not green", wrong_ref_text)
        missing_branch = run(2, "success")
        del missing_branch["head_branch"]
        missing_ref_text = render(REPO, WORKFLOW, HEAD, BASE, 2, [missing_branch], gate(), 0)
        self.assertIn("selected run head_branch", missing_ref_text)
        self.assertIn("CI evidence: unknown/not green", missing_ref_text)
        wrong_attempt = render(REPO, WORKFLOW, HEAD, BASE, 2,
                                       [run(1, "timed_out"), run(2, "success")], gate(1), 0)
        self.assertIn("matching passing gate receipt", wrong_attempt)
        self.assertIn("CI evidence: unknown/not green", wrong_attempt)

    def test_watch_timeout_is_unknown(self):
        # Revert-check: saved watcher failure is separate from the remote run's
        # successful conclusion; rewriting the selected conclusion to timed_out fails FIRST.
        text = render(REPO, WORKFLOW, HEAD, BASE, 2, [run(2, "success")], gate(), 124,
                              "watch timed out after 300 seconds\n")
        self.assertIn("Selected run: id=91; status=completed; conclusion=success", text)
        self.assertIn("Watch evidence: timed out/failed", text)
        self.assertIn("remote conclusion is shown separately", text)
        self.assertIn("CI evidence: unknown/not green", text)

    def test_refusal_survives_green(self):
        # Revert-check: deleting push['refusal'] first fails assertion 3 below,
        # "Push refusal (verbatim): protected fork-main"; deleting push['retry_time']
        # first fails assertion 4, "Push retry time (verbatim): 2030-01-02T03:04Z".
        # Deleting push['remote'] first fails assertion 1 ("Push remote (verbatim): fork-host");
        # deleting push['ref'] first fails assertion 2 ("Push ref (verbatim): refs/heads/main").
        push = {"remote": "fork-host", "ref": "refs/heads/main", "refusal": "protected fork-main", "retry_time": "2030-01-02T03:04Z"}
        text = render(REPO, WORKFLOW, HEAD, BASE, 2, [run(2, "success")], gate(), 0, push=push)
        self.assertIn("Push remote (verbatim): fork-host", text)
        self.assertIn("Push ref (verbatim): refs/heads/main", text)
        self.assertIn("Push refusal (verbatim): protected fork-main", text)
        self.assertIn("Push retry time (verbatim): 2030-01-02T03:04Z", text)
        self.assertIn("Push state: blocked", text)
        self.assertIn("CI evidence: green", text)
        self.assertIn("Handoff state: blocked by push refusal", text)

        missing_text = render(REPO, WORKFLOW, HEAD, BASE, 2, [run(2, "success")], gate(), 0,
                                      push={"refusal": "protected fork-main"})
        self.assertIn("Push remote (verbatim): unknown", missing_text)
        self.assertIn("Push ref (verbatim): unknown", missing_text)
        self.assertIn("Push refusal (verbatim): protected fork-main", missing_text)
        self.assertIn("Push retry time (verbatim): unknown", missing_text)
        self.assertIn("Missing evidence: push remote; push ref; push retry time", missing_text)
        self.assertIn("CI evidence: green", missing_text)
        self.assertIn("Handoff state: blocked by push refusal", missing_text)
        self.assertEqual(receipt._safe("Authorization: Bearer secret-value"), "Authorization: [REDACTED]")

        # Revert mutation: select by attempt/last matching row, ignoring watched ID.
        # The old successful row has its own passing gate (run id 91), while the watch
        # receipt explicitly selects new timed-out run id 92. With rows [new, old],
        # the buggy implementation selects old and matches its gate, incorrectly saying
        # green; the FIRST assertion below fails. Reversed order selects the timeout.
        old = run(1, "success"); old["id"] = 91
        new = run(1, "timed_out"); new["id"] = 92
        new_gate = gate(1, run_id=91)
        for rows in ([new, old], [old, new]):
            watched_new = render(REPO, WORKFLOW, HEAD, BASE, 1, rows, new_gate, 0,
                                 watch_run_id="92")
            self.assertIn("CI evidence: unknown/not green", watched_new)
            self.assertIn("Selected run: id=92; status=completed; conclusion=timed_out", watched_new)
        # Revert mutation: infer watched ID from the only/older successful candidate.
        # FIRST assertion requires an explicit missing-ID refusal, not candidate selection.
        no_watch = receipt.render(REPO, WORKFLOW, HEAD, BASE, 1, [old], gate(1, run_id=91), 0)
        self.assertIn("Missing evidence: watched run id", no_watch)
        self.assertIn("CI evidence: unknown/not green", no_watch)

        # Revert mutation: redact only a credential prefix or leave values after Basic.
        # FIRST assertion proves each supplied fake secret is wholly absent.
        credential_text = "\n".join([
            "Authorization: Basic TEST_CREDENTIAL", "Authorization: Bearer TEST_CREDENTIAL",
            "Proxy-Authorization: Basic TEST_CREDENTIAL", "Proxy-Authorization: Bearer TEST_CREDENTIAL",
            "token ghp_TEST_CREDENTIAL", "token=TEST_CREDENTIAL",
            "password=TEST_CREDENTIAL", "secret TEST_CREDENTIAL",
        ])
        safe = receipt._safe(credential_text)
        self.assertNotIn("TEST_CREDENTIAL", safe)
        self.assertIn("Authorization: [REDACTED]", safe)
        self.assertIn("Proxy-Authorization: [REDACTED]", safe)
        self.assertEqual(safe.count("[REDACTED]"), 8)
        # Standalone scheme values and quoted values with spaces must also vanish.
        loose = receipt._safe('curl -H Bearer TEST_CREDENTIAL password="TEST_CREDENTIAL SECOND_FAKE" basic TEST_CREDENTIAL')
        self.assertNotIn("TEST_CREDENTIAL", loose)
        self.assertNotIn("SECOND_FAKE", loose)

    def test_no_action_on_any_state(self):
        # Revert mutations per class: subprocess/socket/urllib/http import; os.system;
        # built-in/Path.open(w/a/x/+) must fail at the first class assertion below.
        fixtures = [
            ([run(2, "success")], gate(), 0, None),
            ([run(2, "failure", repo="someone/else")], gate(), 1, None),
            ([], gate(), 124, None),
            ([run(2, "success")], gate(), 0, {"refusal": "no", "retry_time": "soon"}),
        ]
        for runs, gate_receipt, code, push in fixtures:
            text = render(REPO, WORKFLOW, HEAD, BASE, 2, runs, gate_receipt, code, push=push)
            self.assertIn("Human next decision:", text)
            self.assertNotIn("approval", text.casefold())
        tree = ast.parse(FILE.read_text(encoding="utf-8"))
        # Revert mutations per class: subprocess/socket/urllib/http import; os.system;
        # built-in/Path.open(w/a/x/+) must fail at the first class assertion below.
        imports = set()
        for node in ast.walk(tree):
            if isinstance(node, ast.Import):
                imports.update(alias.name for alias in node.names)
            elif isinstance(node, ast.ImportFrom):
                imports.add(node.module or "")
        forbidden = ("subprocess", "socket", "urllib", "http")
        # First assertion for imports: reject direct and from-import prefix forms.
        self.assertFalse(any(name == prefix or name.startswith(prefix + ".")
                             for name in imports for prefix in forbidden), imports)
        calls = [node for node in ast.walk(tree) if isinstance(node, ast.Call)]
        # First assertion for process launch primitive.
        self.assertFalse(any(isinstance(call.func, ast.Attribute) and
                             isinstance(call.func.value, ast.Name) and
                             call.func.value.id == "os" and call.func.attr == "system"
                             for call in calls))
        # First assertion for write-capable built-in or Path.open modes.
        # First assertion for open write modes: w/a/x/+ are forbidden.
        for call in calls:
            is_open = isinstance(call.func, ast.Name) and call.func.id == "open"
            is_open = is_open or (isinstance(call.func, ast.Attribute) and call.func.attr == "open")
            if not is_open:
                continue
            mode = next((kw.value for kw in call.keywords if kw.arg == "mode"), None)
            positional_mode = 1 if isinstance(call.func, ast.Name) else 0
            if mode is None and len(call.args) > positional_mode:
                mode = call.args[positional_mode]
            if isinstance(mode, ast.Constant) and isinstance(mode.value, str):
                self.assertFalse(any(flag in mode.value for flag in "wax+"), mode.value)
            else:
                self.assertIsNone(mode, "dynamic open mode is not auditable")


if __name__ == "__main__":
    unittest.main()

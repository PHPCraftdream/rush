# Batch rework: order of work (operator decision, 2026-12-06)

Two operator requests came in on 2026-12-06: make batches resumable (an agent
inside a batch asks a question upward, later receives the answer and
continues) and give batch objects a logic and control language like GitHub
Actions YAML (`needs`, `if`, matrix, outputs). Decision on the order:

1. **Finish the current work first.** The batch design work does not start
   until the list in section 1 is closed.
2. **Then review the batches** (sections 2 and 3), and solve them in the
   general sprint, not on a side track.
3. **Everything is covered by tests.** A phase or lane without its tests is
   not accepted (section 4).

## 1. Current work, to be closed before the batch review

| Task | Work | Done when |
|---|---|---|
| #266 | skills `/rush /rush-fallback /wrush /wcrush` updated to the current CLI | lane verified, merged |
| #267 | CLI helps and `docs/api/cli.md` updated | lane verified, merged |
| #268 | `README.md` updated | lane verified, merged |
| #256 | the four P1 gaps of the agent-core ownership map closed (research lane, one document) | document verified against the code, merged |
| #254 | fork `main` fast-forwarded to `origin/main` (waits for the fork push guard) | fork `main` equals `origin/main` |
| #258 | one docs PR: `CLAUDE.md`, plan journal, review backlog, this file | merged |
| #269 | release: build from `main`, isolated check, `cli-refresh --dry-run --global`, then `--global`; the PATH binary is replaced only on the operator's word | skills installed globally |

The two read-only surveys already running or finished when this decision was
taken (#259 resumable batches, #260 batch logic) are kept: they change
nothing and feed the designs.

## 2. Then: the batch review

Run after section 1 is closed, in this order:

1. Surveys are the input: `docs/plans/2026-12-06-batch-logic-survey.md`
   (#260, done) and `docs/plans/2026-12-06-batch-resume-survey.md` (#259).
2. #261 design of resumable batches and #262 design of the condition language,
   in parallel on the `research` role, both reading both surveys so that the
   `answers.<id>` context lines up. Documents only.
3. #263 one joint plan: conflicts between the two designs, lane order under
   the cutting rules in `CLAUDE.md`, file-ratchet impact, one joint test
   matrix, and only the questions that need the operator.
4. #272 one task per implementation lane, in the order of the plan, run as
   ordinary lanes in the general sprint (affected-only fork CI per PR, one
   full run at the end).

## 3. Defects found by the surveys, to be fixed as lanes of that sprint

The operator confirmed on 2026-12-06 that these findings are fixed in the
common wave (task #273), each with its tests, not in a separate round.
From `docs/plans/2026-12-06-review-backlog.md` section 5 (verified against
the code on 2026-12-06):

- `rush batch add <parent>` passes one argument as both root and node, and the
  inner function requires an exact root.
- CLI results do not tell empty output from lost output.
- REST drops a successful empty output and labels the finished task
  `output_expired`.
- Stale claims in `docs/api/batches.md` and `docs/batch-cli-results.md`.

## 4. Test rule for the batch sprint

- The design carries a test matrix: every state transition of an item and a
  batch (including waiting for an answer, answered, resumed, expired,
  cancelled), every restart and failure path, every status propagation case
  of the condition language, every parse-time validation error, every
  surface (CLI, web, SDK).
- Old specs keep working: compatibility goldens prove that an item without
  the new fields behaves exactly as today.
- Each test has a revert check (the test fails when the code it protects is
  reverted) and each phase states its coverage.
- Acceptance as for any lane: the orchestrator reruns the tests through the
  serial queue, then fork CI on the exact head, then merge with
  `--match-head-commit`.

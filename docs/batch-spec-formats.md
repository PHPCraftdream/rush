# Batch CLI spec formats

`rush batch run` accepts JSON or Ktav specifications. The parser used by `rush batch add` accepts the same encoding for its appended items, but add is owner-process-only: a separate `rush batch add` CLI process refuses to add to an existing runner. A file ending in `.ktav` is parsed as Ktav; other filenames are JSON. With `-f -` (the default), the entire stdin payload is parsed as JSON only when it is one complete valid JSON document; otherwise it is parsed as Ktav. Invalid input fails in the selected parser; there is no fallback after JSON was selected.

Example JSON:

```json
{"mode":"parallel","items":[{"tool":"run_command","input":{"program":"git","args":["status","--short"]}}]}
```

Equivalent Ktav:

```ktav
mode: parallel
items: [
    {
        tool: run_command
        input: {
            program: git
            args: [
                status
                --short
            ]
        }
    }
]
```

A batch node accepts `mode` (`parallel`, default, or `sequential`), `notify` (`all`, the default, or `each`), `on_fail` (`stop`, the default, or `continue`; sequential only — a nonempty `on_fail` on a parallel batch is rejected) and `max_parallel`. Locally, a negative `max_parallel` is invalid; a parallel batch with `max_parallel` 0 has no cap of its own (every ready item runs up to the engine limit), a positive value is kept as requested, and a sequential batch accepts 0 or 1 but rejects any value above 1. Served intake instead keeps a positive parallel cap at or below the token binding's cap and replaces a missing, zero, negative or larger one with the binding cap, default 2, while a sequential batch is forced to 1.

A task leaf under a parallel batch may declare logic (P1, `rush batch run`/`add` only — the served intake refuses these members): an optional author `id` (unique among its siblings), an optional nonempty `needs` array of sibling `id`s, and an optional `if` predicate string. A leaf with `needs` waits until every named sibling is terminal; the predicate decides run or skip. With `needs` and no `if` the predicate is `success()`; an `if` without a status function (one of `success()`, `failure()`, `cancelled()`, `always()`) is prefixed with `success() &&`; with no `needs`, `if` alone sees an empty sibling set. Only `needs.x.result` (compared to `'completed'`, `'failed'`, `'timed_out'`, `'interrupted'`, `'cancelled'` or `'skipped'`), the four status functions, literals, `!`, `&&`, `||`, `==`/`!=` and grouping are available; `if: false` is not an expression and is rejected. Every gated member is validated by `rush batch validate` offline with the same typed diagnostics (`code`, `path`, byte `offset`).

Example JSON (both checks run; `join_checks` waits for both and skips if either fails; `diagnose` runs only on failure; `report` runs whatever happened):

```json
{"mode":"parallel","items":[
 {"id":"guide","tool":"view","input":{"file_path":"AGENTS.md"}},
 {"id":"readme","tool":"view","input":{"file_path":"README.md"}},
 {"id":"join_checks","needs":["guide","readme"],"tool":"view","input":{"file_path":"docs/modules.md"}},
 {"id":"diagnose","needs":["guide","readme"],"if":"failure()","tool":"view","input":{"file_path":"docs/jobbatch.md"}},
 {"id":"report","needs":["join_checks","diagnose"],"if":"always()","tool":"view","input":{"file_path":"docs/batch-spec-formats.md"}}
]}
```

Equivalent Ktav (`if::` is the raw-string form that forces the expression string; bare `if: false` is a boolean, not an expression, and is rejected):

```ktav
mode: parallel
items: [
    { id: guide, tool: view, input: { file_path: AGENTS.md } }
    { id: readme, tool: view, input: { file_path: README.md } }
    { id: join_checks, needs: [guide, readme], tool: view, input: { file_path: docs/modules.md } }
    { id: diagnose, needs: [guide, readme], if:: failure(), tool: view, input: { file_path: docs/jobbatch.md } }
    { id: report, needs: [join_checks, diagnose], if:: always(), tool: view, input: { file_path: docs/batch-spec-formats.md } }
]
```

Validate offline before running:

```sh
rush batch validate checks.json
rush batch validate -f checks.json
```

Use `rush batch run -f jobs.ktav` to run a root specification. A spec for `rush batch add` has the same encoding — including `id`, `needs` and `if` — but can only be applied in the owning process; a separate CLI process cannot add to a live runner. An Add fragment may reference sibling `id`s that already exist on the target parent, and appended siblings may reference each other; a name may never be reused. For example, appending a gated follow-up from inside the owner process:

```json
{"items":[{"id":"follow_up","needs":["guide"],"if":"always()","tool":"view","input":{"file_path":"CHANGELOG.md"}}]}
```

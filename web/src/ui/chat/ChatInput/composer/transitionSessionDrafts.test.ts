import assert from "node:assert/strict";
import { test } from "node:test";
import { transitionSessionDrafts } from "./transitionSessionDrafts.ts";

test("switching sessions preserves the live draft behind a recalled prompt", () => {
  // Breaking edit: save state.text also while a prompt is recalled.
  const toB = transitionSessionDrafts(
    { text: "A recalled prompt", histIdx: 0, stash: "A live draft" },
    new Map([ ["session-b", "B live draft"] ]),
    "session-a",
    "session-b",
  );
  assert.equal(toB.text, "B live draft");
  assert.equal(toB.drafts.get("session-a"), "A live draft");

  const toA = transitionSessionDrafts(
    { text: "B live draft", histIdx: -1, stash: "" },
    toB.drafts,
    "session-b",
    "session-a",
  );
  assert.equal(toA.text, "A live draft");
  assert.equal(toA.drafts.get("session-b"), "B live draft");
});

test("text typed before a session exists moves into the first one", () => {
  // Breaking edit: return "" for a destination without a saved draft.
  const first = transitionSessionDrafts({ text: "typed early", histIdx: -1, stash: "" }, new Map(), null, "session-a");
  assert.equal(first.text, "typed early");
  const second = transitionSessionDrafts({ text: "typed early", histIdx: -1, stash: "" }, first.drafts, "session-a", "session-b");
  assert.equal(second.text, "");
});

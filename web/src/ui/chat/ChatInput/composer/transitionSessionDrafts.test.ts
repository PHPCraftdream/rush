import assert from "node:assert/strict";
import { test } from "node:test";
import { transitionSessionDrafts } from "./transitionSessionDrafts.ts";

const file = { fileName: "a.txt", mimeType: "text/plain", data: "YQ==", size: 1 };

// Breaking change: keeping only recalled text drops the live session draft.
test("switching sessions preserves the live text and attachments independently", () => {
  const toB = transitionSessionDrafts(
    { text: "recalled", attachments: [], histIdx: 0, stash: "A live" },
    new Map([ ["session-b", { text: "B live", attachments: [] }] ]),
    "session-a",
    "session-b",
  );
  assert.equal(toB.text, "B live");
  assert.equal(toB.drafts.get("session-a")?.text, "A live");
  const toA = transitionSessionDrafts(
    { text: "B live", attachments: [], histIdx: -1, stash: "" },
    toB.drafts,
    "session-b",
    "session-a",
  );
  assert.equal(toA.text, "A live");
});

// Breaking change: switching without restoring the session's files sends them with another session's text.
test("session transition restores only the selected session attachment set", () => {
  const drafts = new Map([["b", { text: "B", attachments: [] }]]);
  const openA = { text: "A", attachments: [file], histIdx: -1, stash: "" };
  const toB = transitionSessionDrafts(openA, drafts, "a", "b");
  assert.deepEqual(toB.attachments, []);
  const openB = { text: "B", attachments: [], histIdx: -1, stash: "" };
  const toA = transitionSessionDrafts(openB, toB.drafts, "b", "a");
  assert.deepEqual(toA.attachments, [file]);
});

// Breaking change: carrying pre-session input into a second session duplicates the draft.
test("text typed before a session exists moves into the first one", () => {
  const early = { text: "typed early", attachments: [], histIdx: -1, stash: "" };
  const first = transitionSessionDrafts(early, new Map(), null, "a");
  assert.equal(first.text, "typed early");
  const second = transitionSessionDrafts(early, first.drafts, "a", "b");
  assert.equal(second.text, "");
});

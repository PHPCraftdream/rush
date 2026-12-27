import assert from "node:assert/strict";
import test from "node:test";
import { editDrafts } from "./editDrafts.ts";

test("edit drafts restore after remount and notify late settlement", () => {
  const key = editDrafts.key("session|one", "message", 2);
  const states: Array<{ text: string; saving: boolean; error: string } | undefined> = [];
  const unsubscribe = editDrafts.subscribe(key, () => states.push(editDrafts.get(key)));
  editDrafts.remember(key, "retained text");
  editDrafts.saving(key);
  editDrafts.error(key, "late refusal");
  assert.equal(editDrafts.get(key)?.text, "retained text");
  assert.equal(editDrafts.get(key)?.saving, false);
  assert.equal(editDrafts.get(key)?.error, "late refusal");
  editDrafts.error(key, "");
  assert.equal(editDrafts.get(key)?.error, "");
  assert.equal(states.length, 4);
  unsubscribe();
  editDrafts.clear(key);
  assert.notEqual(editDrafts.key("a|b", "c", "d"), editDrafts.key("a", "b|c", "d"));
  assert.equal(editDrafts.get(key), undefined);
});

test("draft subscriptions are removed on unmount", () => {
  const key = editDrafts.key("s", "m", "part");
  let notified = 0;
  const unsubscribe = editDrafts.subscribe(key, () => notified++);
  unsubscribe();
  editDrafts.remember(key, "after unmount");
  assert.equal(notified, 0);
  editDrafts.clear(key);
});

test("a part draft follows its text, not its index", () => {
  const thought = editDrafts.partKey("s", "m", "thought");
  editDrafts.remember(thought, "typed over the thought");
  assert.equal(editDrafts.get(editDrafts.partKey("s", "m", "the part that moved up")), undefined);
  assert.equal(editDrafts.get(editDrafts.partKey("s", "m", "thought"))?.text, "typed over the thought");
  editDrafts.clear(thought);
});

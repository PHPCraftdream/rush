import assert from "node:assert/strict";
import test from "node:test";
import { attemptPathMutation } from "./pathMutation.ts";

test("path mutation failure keeps the draft for a deliberate retry", () => {
  // Breaking edit: return an empty draft when send fails.
  let attempts = 0;
  const result = attemptPathMutation("  docs/guide.md  ", () => {
    attempts++;
    return false;
  });
  assert.equal(attempts, 1);
  assert.deepEqual(result, {
    sent: false,
    draft: "  docs/guide.md  ",
    error: "Not connected. Path was not changed; reconnect and retry.",
  });
});

test("successful path mutation trims and clears the draft", () => {
  // Breaking edit: send the draft without trimming it.
  let sentPath = "";
  const result = attemptPathMutation("  ./project-skills  ", (path) => {
    sentPath = path;
    return true;
  });
  assert.equal(sentPath, "./project-skills");
  assert.deepEqual(result, { sent: true, draft: "", error: null });
});

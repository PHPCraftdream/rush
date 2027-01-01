import assert from "node:assert/strict";
import { test } from "node:test";
import { mergeRejectedDraft } from "./mergeRejectedDraft.ts";

// Breaking change: return only the refused message, so the text being typed is lost.
test("a refused message joins the draft being edited", () => {
  const merged = mergeRejectedDraft(
    { text: "keep this", attachments: [{ fileName: "own.txt", mimeType: "text/plain", data: "YQ==", size: 1 }] },
    { content: "recover this", attachments: [{ fileName: "back.txt", mimeType: "text/plain", data: "YWJj" }] },
  );
  assert.equal(merged.text, "keep this\n\nrecover this");
  assert.equal(merged.attachments[0].fileName, "own.txt");
  assert.deepEqual(merged.attachments[1], { fileName: "back.txt", mimeType: "text/plain", data: "YWJj", size: 3 });
});

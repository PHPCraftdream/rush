import assert from "node:assert/strict";
import { test } from "node:test";
import { MAX_QUEUE_ATTACHMENTS } from "./MAX_QUEUE_ATTACHMENTS.ts";
import { isAttachmentCountWithinLimit } from "./isAttachmentCountWithinLimit.ts";

// Breaking change: allowing one more than the server cap makes a refused message unrecoverable as sent.
test("attachment count admission matches the ten-file server cap", () => {
  assert.equal(MAX_QUEUE_ATTACHMENTS, 10);
  assert.equal(isAttachmentCountWithinLimit(10), true);
  assert.equal(isAttachmentCountWithinLimit(11), false);
  assert.equal(isAttachmentCountWithinLimit(-1), false);
  assert.equal(isAttachmentCountWithinLimit(1.5), false);
});

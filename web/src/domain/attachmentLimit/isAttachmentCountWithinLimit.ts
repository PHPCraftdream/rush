import { MAX_QUEUE_ATTACHMENTS } from "./MAX_QUEUE_ATTACHMENTS.ts";

/** Whether an attachment count fits the server queue cap. */
export function isAttachmentCountWithinLimit(count: number): boolean {
  return Number.isSafeInteger(count) && count >= 0 && count <= MAX_QUEUE_ATTACHMENTS;
}

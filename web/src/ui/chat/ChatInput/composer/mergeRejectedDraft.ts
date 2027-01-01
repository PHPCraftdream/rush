import type { WireAttachment } from "../../../../state/transcript/QueueCarburetor.ts";
import type { PendingAttachment } from "../attachments/PendingAttachment.ts";

/** The whole unsent draft of one session. */
export interface SessionDraft {
  text: string;
  attachments: PendingAttachment[];
}

/** An attachment of a refused message as the composer shows it; its size comes from the base64 length. */
const toPending = (attachment: WireAttachment): PendingAttachment => ({
  ...attachment,
  size: Math.floor((attachment.data.length * 3) / 4),
});

/**
 * Adds a message the server refused to the draft being edited.
 *
 * @param current - the draft on the screen
 * @param rejected - the refused message
 */
export function mergeRejectedDraft(
  current: Readonly<SessionDraft>,
  rejected: { content: string; attachments: readonly WireAttachment[] },
): SessionDraft {
  return {
    text: [current.text, rejected.content].filter(Boolean).join("\n\n"),
    attachments: [...current.attachments, ...rejected.attachments.map(toPending)],
  };
}

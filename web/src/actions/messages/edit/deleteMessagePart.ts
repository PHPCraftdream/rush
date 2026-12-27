import { wsRequest } from "../../../backend/ws/requests/wsRequest";
import { messagesCarburetor } from "../../../state/transcript/messages";

/** Ignores a delete refusal; the message-part action is best-effort. */
function ignoreDeletePartFailure(): void {}

/**
 * Deletes one part of a message.
 *
 * @param messageID - message id
 * @param partIndex - part index
 */
export function deleteMessagePart(messageID: string, partIndex: number): void {
  const sessionID = messagesCarburetor.sessionIDOf(messageID);
  if (!sessionID) return;
  void wsRequest("delete_message_part", { sessionID, messageID, partIndex }).catch(ignoreDeletePartFailure);
}

import { wsRequest } from "../../../backend";
import { messagesCarburetor } from "../../../state/transcript/messages";

/**
 * Deletes one message.
 *
 * @param messageID - message id
 */
export function deleteMessage(messageID: string): Promise<void> {
  const sessionID = messagesCarburetor.sessionIDOf(messageID);
  if (!sessionID) return Promise.resolve();
  return wsRequest("delete_message", { sessionID, messageID }).then(() => undefined);
}

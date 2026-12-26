import { wsRequest } from "../../../backend";
import { messagesCarburetor } from "../../../state/transcript/messages";

/**
 * Deletes one message.
 *
 * @param messageID - message id
 */
export async function deleteMessage(messageID: string): Promise<void> {
  const sessionID = messagesCarburetor.sessionIDOf(messageID);
  if (!sessionID) return;
  await wsRequest("delete_message", { sessionID, messageID });
}

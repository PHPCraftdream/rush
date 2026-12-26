import { wsRequest } from "../../../backend";
import { messagesCarburetor } from "../../../state/transcript/messages";

/**
 * Replaces a message text.
 *
 * @param messageID - message id
 * @param content - the new text
 */
export async function updateMessageContent(messageID: string, content: string): Promise<void> {
  const sessionID = messagesCarburetor.sessionIDOf(messageID);
  if (!sessionID) throw new Error("Unable to save: message session is unavailable");
  await wsRequest("update_message_content", { sessionID, messageID, content });
}

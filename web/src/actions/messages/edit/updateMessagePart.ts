import { wsRequest } from "../../../backend";
import { messagesCarburetor } from "../../../state/transcript/messages";

/**
 * Replaces the content of one part of a message.
 *
 * @param messageID - message id
 * @param partIndex - part index
 * @param content - the new content
 */
export async function updateMessagePart(messageID: string, partIndex: number, content: string): Promise<void> {
  const sessionID = messagesCarburetor.sessionIDOf(messageID);
  if (!sessionID) throw new Error("Unable to save: message session is unavailable");
  await wsRequest("update_message_part", { sessionID, messageID, partIndex, content });
}

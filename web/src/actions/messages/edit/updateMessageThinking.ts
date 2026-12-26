import { wsRequest } from "../../../backend";
import { messagesCarburetor } from "../../../state/transcript/messages";

/**
 * Replaces a thinking part of a message.
 *
 * @param messageID - message id
 * @param thinking - the new thinking text
 * @param partIndex - which thinking part; omitted means the first
 */
export async function updateMessageThinking(messageID: string, thinking: string, partIndex?: number): Promise<void> {
  const sessionID = messagesCarburetor.sessionIDOf(messageID);
  if (!sessionID) throw new Error("Unable to save: message session is unavailable");
  await wsRequest("update_message_thinking", { sessionID, messageID, thinking, partIndex });
}

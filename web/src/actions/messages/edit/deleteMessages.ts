import { wsRequest } from "../../../backend";
import { messagesCarburetor } from "../../../state/transcript/messages";

/**
 * Deletes several messages, one request per owning session.
 *
 * @param messageIDs - message ids
 */
export async function deleteMessages(messageIDs: readonly string[]): Promise<void> {
  const bySession = new Map<string, string[]>();
  for (const id of messageIDs) {
    const sessionID = messagesCarburetor.sessionIDOf(id);
    if (!sessionID) continue;
    const ids = bySession.get(sessionID);
    if (ids) ids.push(id);
    else bySession.set(sessionID, [id]);
  }
  await Promise.all([...bySession].map(deleteBySession));
}

/**
 * Deletes one session's messages, as the map callback of deleteMessages.
 *
 * @param entry - the owning session id and its message ids
 */
async function deleteBySession([sessionID, ids]: readonly [string, string[]]): Promise<void> {
  await wsRequest("delete_messages", { sessionID, messageIDs: ids });
}

/** Sub-agent reloads per reconnect: stays well under the server's work queue. */
const MAX_SUB_RELOADS = 32;

/**
 * Whether a session descends from the given one.
 *
 * @param id - the session
 * @param rootID - the ancestor sought
 * @param parents - sub-agent session id to parent session id
 */
function descendsFrom(id: string, rootID: string, parents: Readonly<Record<string, string>>): boolean {
  const seen = new Set<string>();
  for (let at = parents[id]; at && !seen.has(at); at = parents[at]) {
    if (at === rootID) return true;
    seen.add(at);
  }
  return false;
}

/**
 * Reloads the active transcript after a reconnect, with its newest sub-agent transcripts.
 *
 * Reconnect may have missed message_created/updated/deleted pushes, so the
 * transcripts are loaded directly rather than relying on sessions_list routing.
 *
 * @param activeSessionID - the active session, or null
 * @param loadMessages - sends load_messages for a session
 * @param subAgentSessions - sub-agent session id to parent session id
 */
export function reloadReconnectTranscript(
  activeSessionID: string | null,
  loadMessages: (sessionID: string) => void,
  subAgentSessions: Readonly<Record<string, string>> = {},
): void {
  if (!activeSessionID) return;
  loadMessages(activeSessionID);
  Object.keys(subAgentSessions)
    .filter((id) => descendsFrom(id, activeSessionID, subAgentSessions))
    .slice(-MAX_SUB_RELOADS)
    .forEach((id) => loadMessages(id));
}

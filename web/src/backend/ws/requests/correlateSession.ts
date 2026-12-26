import { requestSessions } from "./requestSessions.ts";

/** Cap of remembered ids: a fire-and-forget frame never settles. */
const REMEMBERED_LIMIT = 500;

/**
 * Remembers which session a frame acts on, so its error reply is shown there.
 *
 * @param id - the correlation id the frame already has, if any
 * @param payload - the frame payload
 * @returns the id to send: a fresh one for a session frame that had none
 */
export const correlateSession = (id: string | undefined, payload: unknown): string | undefined => {
  const sessionID = (payload as { sessionID?: unknown } | null | undefined)?.sessionID;
  if (typeof sessionID !== "string" || !sessionID) return id;
  const wireID = id ?? `session-request-${crypto.randomUUID()}`;
  requestSessions.set(wireID, sessionID);
  if (requestSessions.size > REMEMBERED_LIMIT) requestSessions.delete(requestSessions.keys().next().value!);
  return wireID;
};

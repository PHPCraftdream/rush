import { sessionForWSRequest } from "./sessionForWSRequest.ts";

/**
 * Resolves an error's session from live request correlation, then its payload.
 * Orphaned scoped requests are ignored; genuinely global errors use an empty id.
 */
export const errorSessionForWSRequest = (
  id: string | undefined,
  payloadSessionID: string | undefined,
): string | undefined => {
  const requestSessionID = sessionForWSRequest(id);
  if (requestSessionID) return requestSessionID;
  if (payloadSessionID) return payloadSessionID;
  return id?.startsWith("session-request-") ? undefined : "";
};

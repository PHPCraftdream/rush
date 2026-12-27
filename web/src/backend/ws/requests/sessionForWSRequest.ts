import { requestSessions } from "./requestSessions.ts";

/**
 * Session associated with a correlated failure, if retained.
 *
 * @param id - the correlation id of the failed request
 * @returns the owning session id, or undefined when unknown
 */
export const sessionForWSRequest = (id: string | undefined): string | undefined =>
  id ? requestSessions.get(id) : undefined;

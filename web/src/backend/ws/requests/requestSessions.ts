/**
 * Correlation-id → session-id map for in-flight WS requests, so an error frame
 * arriving without a sessionID can still be routed to the session that owns it.
 *
 * Entries are removed on settle (see wsRequest's cleanup).
 */
export const requestSessions = new Map<string, string>();

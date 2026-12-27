/**
 * Sessions with an explicit-id user-send request currently taken, per plan
 * §5.4: while the drawer/composer send is waiting for its reply, its session
 * counts as tracked legacy work and blocks the cutover gate. Unrelated
 * requests (polls, config, fetches) are never tracked.
 */
const taken = new Map<string, number>();

/** The explicit-id user-send request tracker. */
export const inflightWSRequests = {
  /**
   * Marks a session's send request as taken.
   *
   * @param sessionID - the session the request acts on
   */
  mark(sessionID: string): void {
    taken.set(sessionID, (taken.get(sessionID) ?? 0) + 1);
  },

  /**
   * Releases one taken request of a session.
   *
   * @param sessionID - the session the request acted on
   */
  release(sessionID: string): void {
    const left = (taken.get(sessionID) ?? 0) - 1;
    if (left > 0) taken.set(sessionID, left);
    else taken.delete(sessionID);
  },

  /** The sessions with at least one send request still taken. */
  sessions(): string[] {
    return [...taken.keys()];
  },
};

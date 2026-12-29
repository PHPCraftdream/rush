import type { Session } from "../../domain/types";

/** How long a request waits for its session. */
const PENDING_TTL_MS = 30000;
/** The title the server gives a session created without one. */
const DEFAULT_TITLE = "New Session";

/** A sent create_session/fork_session still waiting for its session. */
interface IPendingSession {
  id: string;
  title: string;
  expiresAt: number;
  /** Set once the server has answered this request. */
  sessionID?: string;
}

/** Writes one frame; false when it did not leave the socket. */
type SendRequest = (type: string, payload?: unknown, id?: string) => boolean;

/**
 * The sessions this tab asked for: only they may take over the view.
 *
 * session_created is a broadcast. The server also answers the request itself with
 * the id of its session; both are needed, in either order. An older server sends
 * no answer and no marker: there the session is matched by title.
 */
export class OwnSessionRequests {
  private pending: IPendingSession[] = [];
  private readonly claimed = new Set<string>();
  /** Marked broadcasts kept while a request waits for its answer. */
  private readonly received = new Map<string, Session>();
  private correlationSupported = false;
  private readonly send: SendRequest;
  private readonly now: () => number;

  /**
   * Builds the matcher over a transport.
   *
   * @param send - writes one frame
   * @param now - the clock, in milliseconds
   */
  public constructor(send: SendRequest, now: () => number = Date.now) {
    this.send = send;
    this.now = now;
  }

  /** Asks the server for a new session. */
  public create(): void {
    this.request("create_session", undefined, DEFAULT_TITLE);
  }

  /**
   * Asks the server to fork a session.
   *
   * @param sessionID - source session
   * @param title - non-blank title of the fork
   */
  public fork(sessionID: string, title: string): void {
    this.request("fork_session", { sessionID, title }, title);
  }

  /**
   * Takes a session_created broadcast; returns the session once if it is this tab's.
   *
   * @param session - the created session
   * @param correlated - the server marks its broadcasts and answers requests
   */
  public observe(session: Session, correlated: boolean): Session | undefined {
    this.expire();
    if (this.claimed.has(session.ID)) return undefined;
    if (correlated) {
      this.correlationSupported = true;
      if (this.pending.length > 0) this.received.set(session.ID, session);
      return this.claimMatching(session.ID);
    }
    if (this.correlationSupported) return undefined;
    const request = this.pending.find((item) => item.title === session.Title && !item.sessionID);
    if (!request) return undefined;
    this.pending.splice(this.pending.indexOf(request), 1);
    this.claimed.add(session.ID);
    this.clearReceivedWhenIdle();
    return session;
  }

  /**
   * Takes the server's answer to a request; returns the session if its broadcast came first.
   *
   * @param requestID - correlation id of the answer
   * @param sessionID - the session created for the request
   * @param supported - the answer comes from a server that marks its broadcasts
   */
  public created(
    requestID: string | undefined,
    sessionID: string | undefined,
    supported: boolean,
  ): Session | undefined {
    this.expire();
    const request = this.pending.find((item) => item.id === requestID);
    if (!request || !sessionID || !supported) return undefined;
    this.correlationSupported = true;
    request.sessionID = sessionID;
    return this.claimMatching(sessionID);
  }

  /**
   * Forgets a request the server refused.
   *
   * @param requestID - correlation id of the error reply
   */
  public refuse(requestID: string | undefined): void {
    this.pending = this.pending.filter((item) => item.id !== requestID);
    this.clearReceivedWhenIdle();
  }

  /** Forgets every pending request: after a disconnect only replays can match. */
  public clear(): void {
    this.pending = [];
    this.received.clear();
    this.correlationSupported = false;
  }

  /** Returns a session once its answer and its broadcast are both here. */
  private claimMatching(sessionID: string): Session | undefined {
    const request = this.pending.find((item) => item.sessionID === sessionID);
    const session = this.received.get(sessionID);
    if (!request || !session) return undefined;
    this.pending.splice(this.pending.indexOf(request), 1);
    this.received.delete(sessionID);
    this.claimed.add(sessionID);
    this.clearReceivedWhenIdle();
    return session;
  }

  /** Drops kept broadcasts when no request waits. */
  private clearReceivedWhenIdle(): void {
    if (this.pending.length === 0) this.received.clear();
  }

  /** Forgets requests that waited too long. */
  private expire(): void {
    const now = this.now();
    this.pending = this.pending.filter((item) => item.expiresAt > now);
    this.clearReceivedWhenIdle();
  }

  /** Sends a request and remembers it if it left the socket. */
  private request(type: string, payload: unknown, title: string): void {
    const id = crypto.randomUUID();
    if (this.send(type, payload, id)) {
      this.pending.push({ id, title, expiresAt: this.now() + PENDING_TTL_MS });
    }
  }
}

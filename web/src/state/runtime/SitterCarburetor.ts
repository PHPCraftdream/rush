import { Carburetor } from "@react-carburetor/core";

/** Status of the babysitter loop (see SitterRunner). */
export interface SitterStatus {
  running: boolean;
  sessionID?: string;
  intervalMin?: number;
  startedAt?: number;
  lastTickAt?: number;
  lastNudgeAt?: number;
}

/** The sitter status, wrapped so the whole object is replaced per change. */
export interface ISitterState {
  sitter: SitterStatus;
}

/** localStorage key under which a running sitter survives a page reload. */
const LS_KEY = "rushSitter";

/** localStorage key prefix of the last nudge, shared by the tabs watching a session. */
const NUDGE_KEY = "rushSitterNudge:";

/** localStorage key prefix of the operator's last "off", heard by the other tabs. */
const OFF_KEY = "rushSitterOff:";

/**
 * Replaces the status in the draft.
 *
 * @param draft - state to change
 * @param next - the new status
 */
const writeStatus = (draft: ISitterState, next: SitterStatus): void => {
  draft.sitter = next;
};

/** Holds the sitter status; a running sitter is mirrored to localStorage. */
export class SitterCarburetor extends Carburetor<ISitterState> {
  /** The saved sitter (session and interval) from localStorage, or null. Throws on corrupt JSON. */
  public static readSaved(): { sessionID?: string; intervalMin?: number } | null {
    const raw = localStorage.getItem(LS_KEY);
    return raw ? (JSON.parse(raw) as { sessionID?: string; intervalMin?: number }) : null;
  }

  /**
   * Takes the nudge of this interval, unless another tab already sent one.
   *
   * @param sessionID - the watched session
   * @param windowMs - how long one nudge counts for
   */
  public static claimNudge(sessionID: string, windowMs: number): boolean {
    const key = NUDGE_KEY + sessionID;
    const last = Number(localStorage.getItem(key));
    if (Date.now() - last < windowMs) return false;
    localStorage.setItem(key, String(Date.now()));
    return true;
  }

  /**
   * Tells the other tabs that the operator switched the session's sitter off.
   *
   * @param sessionID - the session
   */
  public static announceOff(sessionID: string): void {
    localStorage.setItem(OFF_KEY + sessionID, String(Date.now()));
  }

  /**
   * Whether a storage event is another tab's "off" for the session.
   *
   * @param event - the storage event
   * @param sessionID - the session
   */
  public static isOff(event: StorageEvent, sessionID: string): boolean {
    return event.key === OFF_KEY + sessionID && event.newValue !== null;
  }

  /** Forgets the saved sitter. */
  public static clearSaved(): void {
    localStorage.removeItem(LS_KEY);
  }

  /**
   * Stores a status and persists it (or forgets it when the sitter is not running).
   *
   * @param next - the new status
   */
  public setStatus(next: SitterStatus): void {
    this.update(writeStatus, next);
    if (next.running && next.sessionID && next.intervalMin) {
      localStorage.setItem(LS_KEY, JSON.stringify({ sessionID: next.sessionID, intervalMin: next.intervalMin }));
    } else {
      localStorage.removeItem(LS_KEY);
    }
  }
}

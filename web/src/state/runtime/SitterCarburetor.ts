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

/** A sitter that survives a page reload. */
export interface ISavedSitter {
  sessionID: string;
  intervalMin: number;
  /** When a tab last armed or ticked it. */
  savedAt: number;
}

/** localStorage key prefix of a running sitter, one key per session. */
const SAVED_KEY = "rushSitter:";

/** The former single key, shared by all sessions. */
const LEGACY_KEY = "rushSitter";

/** localStorage key prefix of the last nudge, shared by the tabs watching a session. */
const NUDGE_KEY = "rushSitterNudge:";

/** localStorage key prefix of the operator's last "off", heard by the other tabs. */
const OFF_KEY = "rushSitterOff:";

/** How long an untouched key is kept. */
const KEEP_MS = 7 * 24 * 60 * 60 * 1000;

/**
 * Parses a stored sitter; null when damaged.
 *
 * @param raw - the stored text
 */
const parseSaved = (raw: string): { sessionID?: unknown; intervalMin: number; savedAt?: unknown } | null => {
  try {
    const value = JSON.parse(raw) as { sessionID?: unknown; intervalMin?: unknown; savedAt?: unknown } | null;
    const mins = value?.intervalMin;
    return value && typeof mins === "number" && mins > 0 ? { ...value, intervalMin: mins } : null;
  } catch {
    return null;
  }
};

/** Every localStorage key, copied so that removal is safe while walking. */
const storedKeys = (): string[] => {
  const keys: string[] = [];
  for (let i = 0; i < localStorage.length; i++) {
    const key = localStorage.key(i);
    if (key !== null) keys.push(key);
  }
  return keys;
};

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
  /**
   * The saved sitter of a session, or null. A damaged entry is removed.
   *
   * @param sessionID - the session
   */
  public static readSaved(sessionID: string): ISavedSitter | null {
    const raw = localStorage.getItem(SAVED_KEY + sessionID);
    if (raw === null) return null;
    const value = parseSaved(raw);
    if (!value || typeof value.savedAt !== "number") {
      SitterCarburetor.clearSaved(sessionID);
      return null;
    }
    return { sessionID, intervalMin: value.intervalMin, savedAt: value.savedAt };
  }

  /**
   * The sitter a freshly loaded tab re-arms: the shown session's, else the latest saved one.
   * Also moves the former single key over and drops expired keys.
   *
   * @param shownID - the session in the URL, or null
   */
  public static takeSaved(shownID: string | null): ISavedSitter | null {
    SitterCarburetor.migrateLegacy();
    SitterCarburetor.dropExpired();
    const shown = shownID ? SitterCarburetor.readSaved(shownID) : null;
    if (shown) return shown;
    let latest: ISavedSitter | null = null;
    for (const key of storedKeys()) {
      if (!key.startsWith(SAVED_KEY)) continue;
      const saved = SitterCarburetor.readSaved(key.slice(SAVED_KEY.length));
      if (saved && (!latest || saved.savedAt > latest.savedAt)) latest = saved;
    }
    return latest;
  }

  /** Moves the former single key to its session's key. */
  private static migrateLegacy(): void {
    const raw = localStorage.getItem(LEGACY_KEY);
    if (raw === null) return;
    localStorage.removeItem(LEGACY_KEY);
    const value = parseSaved(raw);
    if (!value || typeof value.sessionID !== "string" || !value.sessionID) return;
    if (localStorage.getItem(SAVED_KEY + value.sessionID) !== null) return;
    SitterCarburetor.save(value.sessionID, value.intervalMin);
  }

  /** Drops keys that no tab has touched for a long time. */
  private static dropExpired(): void {
    const oldest = Date.now() - KEEP_MS;
    for (const key of storedKeys()) {
      if (key.startsWith(SAVED_KEY)) {
        const saved = SitterCarburetor.readSaved(key.slice(SAVED_KEY.length));
        if (saved && saved.savedAt < oldest) localStorage.removeItem(key);
      } else if (key.startsWith(NUDGE_KEY) || key.startsWith(OFF_KEY)) {
        // The value is a timestamp; anything unreadable goes too.
        if (!(Number(localStorage.getItem(key)) >= oldest)) localStorage.removeItem(key);
      }
    }
  }

  /**
   * Writes a session's saved sitter.
   *
   * @param sessionID - the session
   * @param intervalMin - tick interval in minutes
   */
  private static save(sessionID: string, intervalMin: number): void {
    localStorage.setItem(SAVED_KEY + sessionID, JSON.stringify({ intervalMin, savedAt: Date.now() }));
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

  /**
   * Forgets a session's saved sitter.
   *
   * @param sessionID - the session
   */
  public static clearSaved(sessionID: string): void {
    localStorage.removeItem(SAVED_KEY + sessionID);
  }

  /**
   * Removes every key of a deleted session.
   *
   * @param sessionID - the session
   */
  public static forget(sessionID: string): void {
    SitterCarburetor.clearSaved(sessionID);
    localStorage.removeItem(NUDGE_KEY + sessionID);
    localStorage.removeItem(OFF_KEY + sessionID);
  }

  /**
   * Stores a status and persists it; a stop forgets only the session this tab watched.
   *
   * @param next - the new status
   */
  public setStatus(next: SitterStatus): void {
    const watched = this.getData().sitter.sessionID;
    this.update(writeStatus, next);
    if (next.running && next.sessionID && next.intervalMin) {
      SitterCarburetor.save(next.sessionID, next.intervalMin);
    } else if (watched) {
      SitterCarburetor.clearSaved(watched);
    }
  }
}

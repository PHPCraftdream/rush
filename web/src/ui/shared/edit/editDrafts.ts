// Keyed store of in-progress message-edit drafts across form remounts.

export interface IEditDraft {
  text: string;
  saving: boolean;
  error: string;
}

const drafts = new Map<string, IEditDraft>();
const listeners = new Map<string, Set<() => void>>();

const notify = (key: string): void => {
  for (const listener of listeners.get(key) ?? []) listener();
};

const merge = (key: string, patch: Partial<IEditDraft>): void => {
  const merged = { text: "", saving: false, error: "", ...drafts.get(key), ...patch };
  drafts.set(key, merged);
  notify(key);
};

const unsubscribe = (key: string, listener: () => void, subscribers: Set<() => void>): void => {
  subscribers.delete(listener);
  if (subscribers.size === 0) listeners.delete(key);
};

/** Functions for storing drafts and observing settlements. */
export const editDrafts = {
  /** Builds an unambiguous key for one message part. */
  key(sessionID: string, messageID: string, part: string | number): string {
    return JSON.stringify([sessionID, messageID, part]);
  },

  /** Builds the key of a part draft from its original text: an index moves when parts are deleted. */
  partKey(sessionID: string, messageID: string, original: string): string {
    return JSON.stringify([sessionID, messageID, "part", original]);
  },

  /** Reads the current draft. */
  get(key: string): IEditDraft | undefined {
    return drafts.get(key);
  },

  /** Subscribes until the returned cleanup is called. */
  subscribe(key: string, listener: () => void): () => void {
    const subscribers = listeners.get(key) ?? new Set<() => void>();
    subscribers.add(listener);
    listeners.set(key, subscribers);
    return () => unsubscribe(key, listener, subscribers);
  },

  /** Records the text currently being edited. */
  remember(key: string, text: string): void {
    merge(key, { text });
  },

  /** Marks a save in flight and removes stale errors. */
  saving(key: string): void {
    merge(key, { saving: true, error: "" });
  },

  /** Records a save result. */
  error(key: string, error: string): void {
    merge(key, { saving: false, error });
  },

  /** Clears settled or cancelled drafts. */
  clear(key: string): void {
    if (drafts.delete(key)) notify(key);
  },
};

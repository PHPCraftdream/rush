import type { IChatInputState } from "./chatInputState";

export interface SessionDraftTransition {
  drafts: Map<string, string>;
  text: string;
}

/**
 * Saves the outgoing session's draft and restores the destination's saved draft.
 * Text typed before any session was open moves into the first one opened.
 *
 * @param state - current composer text and recall stash
 * @param drafts - drafts saved by session id
 * @param previousSessionID - session being left, if any
 * @param nextSessionID - session being opened, if any
 */
export function transitionSessionDrafts(
  state: Pick<IChatInputState, "text" | "histIdx" | "stash">,
  drafts: ReadonlyMap<string, string>,
  previousSessionID: string | null,
  nextSessionID: string | null,
): SessionDraftTransition {
  const draft = state.histIdx === -1 ? state.text : state.stash;
  const nextDrafts = new Map(drafts);
  if (previousSessionID) nextDrafts.set(previousSessionID, draft);
  const saved = nextSessionID ? nextDrafts.get(nextSessionID) : undefined;
  return { drafts: nextDrafts, text: saved ?? (previousSessionID ? "" : draft) };
}

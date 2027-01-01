import type { IChatInputState } from "./chatInputState";
import type { SessionDraft } from "./mergeRejectedDraft.ts";

/** What the composer shows after the switch, and every draft kept. */
export interface SessionDraftTransition extends SessionDraft {
  drafts: Map<string, SessionDraft>;
}

/**
 * Saves the outgoing session's draft, text and attachments together, and
 * restores the destination's. One made before any session was open moves into
 * the first one opened.
 *
 * @param state - current composer draft and recall stash
 * @param drafts - drafts saved by session id
 * @param previousSessionID - session being left, if any
 * @param nextSessionID - session being opened, if any
 */
export function transitionSessionDrafts(
  state: Pick<IChatInputState, "text" | "attachments" | "histIdx" | "stash">,
  drafts: ReadonlyMap<string, SessionDraft>,
  previousSessionID: string | null,
  nextSessionID: string | null,
): SessionDraftTransition {
  const { attachments } = state;
  const draft: SessionDraft = { text: state.histIdx === -1 ? state.text : state.stash, attachments };
  const nextDrafts = new Map(drafts);
  if (previousSessionID) nextDrafts.set(previousSessionID, draft);
  const saved = nextSessionID ? nextDrafts.get(nextSessionID) : undefined;
  return { drafts: nextDrafts, ...(saved ?? (previousSessionID ? { text: "", attachments: [] } : draft)) };
}

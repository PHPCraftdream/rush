import type { Op, OpState } from "./settle.ts";
import type { RejectedDraft } from "./wire.ts";

/**
 * Hands the op's draft back to the user; an empty draft has nothing to give.
 *
 * @param state - the session's operations
 * @param op - the op whose draft is returned
 * @param uncertain - the server may or may not have it
 * @param refusal - why the server refused it, if it did
 */
export const retain = (state: OpState, op: Op, uncertain?: boolean, refusal?: RejectedDraft["refusal"]): void => {
  const draft = op.draft;
  if (!draft || (!draft.content && draft.attachments.length === 0)) return;
  const entry: RejectedDraft = { id: op.opID, content: draft.content, attachments: draft.attachments };
  if (uncertain) entry.uncertain = true;
  if (refusal) entry.refusal = refusal;
  state.rejected = [...state.rejected, entry];
};

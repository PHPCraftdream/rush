import { retain } from "./retain.ts";
import type { OpState } from "./settle.ts";

/**
 * Settles exactly the op a correlated error answered. The op may or may not
 * have been processed, so its draft comes back marked uncertain.
 *
 * @param state - the session's operations
 * @param opID - the op the erroring frame carried
 * @param error - the server's error text
 */
export const failOp = (state: OpState, opID: string | undefined, error: string): void => {
  state.refusal = { outcome: "error", error };
  const op = opID ? state.pending.get(opID) : undefined;
  if (!op) return;
  retain(state, op, true);
  state.pending.delete(op.opID);
};

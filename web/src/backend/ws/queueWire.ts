import type { WSMessage } from "../../domain/types";
import { serverQueue } from "../../state/queue/live";

/** Frames the server queue already consumed (receive is fed from two sites). */
const fed = new WeakSet<object>();

/**
 * Feeds a frame to the server queue exactly once; true = consumed (queue
 * frames and queue probe errors, which never become user-facing failures).
 *
 * @param msg - the frame
 */
export const feedQueue = (msg: WSMessage): boolean => {
  if (fed.has(msg)) return true;
  const consumed = serverQueue.receive(msg);
  if (consumed) fed.add(msg);
  return consumed;
};

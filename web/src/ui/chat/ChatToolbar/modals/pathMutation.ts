export interface PathMutationResult {
  sent: boolean;
  draft: string;
  error: string | null;
}

/** Sends a path change once and preserves a failed draft for a deliberate retry. */
export function attemptPathMutation(
  draft: string,
  send: (path: string) => boolean,
): PathMutationResult {
  const path = draft.trim();
  if (!path) return { sent: false, draft, error: null };
  if (!send(path)) {
    return { sent: false, draft, error: "Not connected. Path was not changed; reconnect and retry." };
  }
  return { sent: true, draft: "", error: null };
}

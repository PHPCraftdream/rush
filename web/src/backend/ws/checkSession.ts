import { authCarburetor } from "../../state/link/auth";

/**
 * Shows the login screen again when the status says the cookie is refused.
 *
 * @param r - the /auth/check response
 */
function expireOnRefusal(r: Response): void {
  if (r.status === 401) authCarburetor.setAuthed(false);
}

/** The server is unreachable: nothing is known about the session. */
function keepSession(): void {}

/**
 * Asks, after a lost link, whether the cookie still works. A restarted server
 * refuses it, and the socket alone would retry forever.
 */
export function checkSession(): void {
  fetch("/auth/check").then(expireOnRefusal, keepSession);
}

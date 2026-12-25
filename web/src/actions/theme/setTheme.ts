import { ws } from "../../backend/ws/client";
import { applyTheme } from "./applyTheme";

/**
 * Applies a theme locally and sends it to the backend, the source of truth.
 *
 * @param theme - the chosen theme
 */
export function setTheme(theme: "light" | "dark"): void {
  applyTheme(theme);
  // Held while offline (the login screen has no socket yet).
  ws.sendQueued("set_theme", { theme });
}

import { ws } from "../../../backend/ws/client";

/**
 * Adds a context path to the config.
 *
 * @param path - directory or file path
 */
export function addContextPath(path: string): boolean {
  return ws.send("add_context_path", { path });
}

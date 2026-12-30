import { ws } from "../../../backend/ws/client";

/**
 * Removes a context path from the config.
 *
 * @param path - directory or file path
 */
export function removeContextPath(path: string): boolean {
  return ws.send("remove_context_path", { path });
}

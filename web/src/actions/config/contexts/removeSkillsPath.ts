import { ws } from "../../../backend/ws/client";

/**
 * Removes a skills path from the config.
 *
 * @param path - directory path
 */
export function removeSkillsPath(path: string): boolean {
  return ws.send("remove_skills_path", { path });
}

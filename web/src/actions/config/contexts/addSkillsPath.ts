import { ws } from "../../../backend/ws/client";

/**
 * Adds a skills path to the config.
 *
 * @param path - directory path
 */
export function addSkillsPath(path: string): boolean {
  return ws.send("add_skills_path", { path });
}

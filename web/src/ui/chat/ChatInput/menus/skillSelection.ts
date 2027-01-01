import type { SkillInfo } from "../../../../domain/types";

/** Slash-menu identity and selection rules for duplicate skill names. */
export const skillSelection = {
  /** Stable identity includes path and source. */
  identity: (skill: SkillInfo): string => JSON.stringify([skill.name, skill.path, skill.source ?? ""]),
  /** Finds the remembered choice, then prefix match, then first item. */
  initialIndex: (skills: readonly SkillInfo[], query: string, remembered: string): number => {
    const exact = skills.findIndex((skill) => skillSelection.identity(skill) === remembered);
    if (exact >= 0) return exact;
    const matches = skills.flatMap((skill, index) => (skill.name === remembered ? [index] : []));
    if (matches.length === 1) return matches[0];
    const prefix = skills.findIndex((skill) => skill.name.toLowerCase().startsWith(query.toLowerCase()));
    return prefix >= 0 ? prefix : 0;
  },
};

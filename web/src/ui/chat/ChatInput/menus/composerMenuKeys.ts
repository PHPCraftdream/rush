import type { KeyboardEvent } from "react";

/** Resolves composer navigation keys to actions for the visible menu. */
export const composerMenuKeys = {
  action: (event: KeyboardEvent<HTMLTextAreaElement>, target: "history" | "slash") => {
    if (target === "history") {
      if (event.key === "ArrowDown") return "newer";
      if (event.key === "ArrowUp") return "older";
      if (event.key === "Enter" && !event.shiftKey) return "recall";
      if (event.key === "Escape") return "close";
      return null;
    }
    if (event.key === "ArrowDown") return "down";
    if (event.key === "ArrowUp") return "up";
    if (event.key === "Tab") return "fill";
    if (event.key === "Enter" && !event.shiftKey) return "send";
    if (event.key === "Escape") return "close";
    return null;
  },
};

import { ws } from "../../backend";
import { settingsLock } from "./settingsLock";
import { UnlockFlow } from "./UnlockFlow";

export const settingsUnlock = new UnlockFlow(
  (password, id) => ws.send("unlock_settings", { password }, id),
  (open, error) => settingsLock.show({ open, error }),
);

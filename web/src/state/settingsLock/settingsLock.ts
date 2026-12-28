import { SettingsLockCarburetor } from "./SettingsLockCarburetor";

// client-only SPA: one store per page
const createStore = () => new SettingsLockCarburetor({ open: false, error: "" });
export const settingsLock = createStore();

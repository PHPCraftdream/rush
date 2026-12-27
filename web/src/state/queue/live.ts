// Public surface of the server-queue integration (plan §5.4); the pieces live
// beside this barrel, one concern per file.
export { queueSignal } from "./queueSignal";
export { hasTrackedLegacyWork } from "./trackedLegacy";
export { serverQueue } from "./serverQueue";
export { QueueSignalCarburetor } from "./QueueSignalCarburetor";
export type { IQueueSignalState } from "./QueueSignalCarburetor";

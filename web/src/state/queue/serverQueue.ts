import { QueueClient } from "./client/queueClient";
import { ws } from "../../backend";
import { queueSignal } from "./queueSignal";
import { hasTrackedLegacyWork } from "./trackedLegacy";

export const serverQueue = new QueueClient(
  // send: straight through the tab's socket; the caller owns retry semantics.
  (type, payload, id) => ws.send(type, payload, id),
  // blocked: the tracked-legacy gate — a session with legacy work stays on
  // the legacy path and must not cut over.
  (sessionID) => hasTrackedLegacyWork(sessionID),
  // changed: bump the render signal the UI subscribes to.
  () => queueSignal.bump(),
);

import { ws } from "../../backend";
import { queueCarburetor } from "../transcript/queue";
import { deliveryCarburetor } from "../link/delivery";
import { inflightWSRequests } from "../../backend/ws/requests/inflightWSRequests";
import { legacyGate } from "./legacyGate";
import type { LegacyGateDeps } from "./legacyGate";

/** Production wiring: the real stores and transport behind the gate. */
const productionGateDeps: LegacyGateDeps = {
  queue: queueCarburetor,
  delivery: deliveryCarburetor,
  ws,
  requests: inflightWSRequests,
};

/**
 * Whether the session still holds tracked legacy queue work: tab-local queued
 * rows, unconfirmed deliveries, parked outbox frames, in-flight sends, or a
 * taken explicit-id user-send request. Cutover only when all are empty.
 *
 * @param sessionID - the session to check
 */
export const hasTrackedLegacyWork = (sessionID: string): boolean =>
  legacyGate.hasWork(legacyGate.collect(productionGateDeps, sessionID));

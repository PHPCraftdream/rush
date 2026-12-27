// Native-Node tests for the tracked-legacy cutover gate (plan §5.4). The real
// collector (legacyGate.ts) is exercised with actual store instances per input;
// both production idle-flush decisions and the legacy combined frame are checked
// against the production flush seam. Each test names its one-line mutation.
import assert from "node:assert/strict";
import { test } from "node:test";
import { legacyGate } from "./legacyGate.ts";
import type { IdleFlushDeps, LegacyGateDeps, LegacyGateInputs } from "./legacyGate.ts";
import { flushQueueOnIdle } from "../../backend/queue/flushQueueOnIdle.ts";
import { inflightWSRequests } from "../../backend/ws/requests/inflightWSRequests.ts";
import { DeliveryCarburetor } from "../link/DeliveryCarburetor.ts";
import { QueueCarburetor } from "../transcript/QueueCarburetor.ts";
import type { WireAttachment } from "../transcript/QueueCarburetor.ts";

// factory pattern avoids the module-level-store lint; mirrors the singleton files
const createQueue = () => new QueueCarburetor({ messageQueue: {} });
const createDelivery = () => new DeliveryCarburetor({ unconfirmed: [] });
/** A transport that never accepts a frame. */
const refuseSend = (): boolean => false;

/** A real wire attachment with concrete bytes. */
const realAttachment = (fileName: string, data: string): WireAttachment => ({
  fileName,
  mimeType: "text/plain",
  data,
});

/** A transport seam backed by real arrays, mirroring the ws singleton shape. */
const createWS = (outbox: string[], inflight: string[]) => ({
  outboxSessionIDs: () => outbox,
  inflightSessionIDs: () => inflight,
});

/**
 * Gate deps over real store instances.
 *
 * @param queue - the queue store
 * @param delivery - the delivery store
 * @param transport - the transport seam
 */
const depsOver = (
  queue: QueueCarburetor,
  delivery: DeliveryCarburetor,
  transport: ReturnType<typeof createWS>,
): LegacyGateDeps => ({ queue, delivery, ws: transport, requests: inflightWSRequests });

/**
 * The gate inputs for a session over the given deps.
 *
 * @param deps - the stores and transport
 * @param sid - the session id
 */
const inputsOf = (deps: LegacyGateDeps, sid: string): LegacyGateInputs => legacyGate.collect(deps, sid);

/** Asserts exactly one named input went true and the gate sees the work. */
const onlyInput = (inputs: LegacyGateInputs, key: keyof LegacyGateInputs): void => {
  for (const k of Object.keys(inputs) as (keyof LegacyGateInputs)[]) {
    assert.equal(inputs[k], k === key, `input ${k} should be ${k === key}`);
  }
  assert.equal(legacyGate.hasWork(inputs), true, "hasWork must see the tracked legacy work");
};

const SID = "s-gate";

test("a real queued row sets inputs.queued — mutation: drop `deps.queue.hasQueued` from the collector", () => {
  const queue = createQueue();
  queue.enqueue(SID, "hold the cutover");
  onlyInput(inputsOf(depsOver(queue, createDelivery(), createWS([], [])), SID), "queued");
  queue.removeSession(SID);
  assert.deepEqual(inputsOf(depsOver(queue, createDelivery(), createWS([], [])), SID), {
    queued: false,
    unconfirmed: false,
    parked: false,
    inflight: false,
    taken: false,
  });
});

test("a real unconfirmed delivery sets inputs.unconfirmed — mutation: drop the delivery scan", () => {
  const delivery = createDelivery();
  delivery.add({ id: "d-1", sessionID: SID, payload: { sessionID: SID } });
  onlyInput(inputsOf(depsOver(createQueue(), delivery, createWS([], [])), SID), "unconfirmed");
});

test("a real parked outbox frame sets inputs.parked — mutation: drop the outbox scan", () => {
  onlyInput(inputsOf(depsOver(createQueue(), createDelivery(), createWS([SID], [])), SID), "parked");
});

test("a real in-flight frame sets inputs.inflight — mutation: drop the inflight scan", () => {
  onlyInput(inputsOf(depsOver(createQueue(), createDelivery(), createWS([], [SID])), SID), "inflight");
});

test("a real taken request sets inputs.taken — mutation: drop the request-tracker scan", () => {
  const sid = "s-taken-once";
  inflightWSRequests.mark(sid);
  onlyInput(inputsOf(depsOver(createQueue(), createDelivery(), createWS([], [])), sid), "taken");
  inflightWSRequests.release(sid);
  assert.equal(inputsOf(depsOver(createQueue(), createDelivery(), createWS([], [])), sid).taken, false);
});

test("repeated takes keep the tracker until the last release — mutation: release deletes on the first release", () => {
  const sid = "s-taken-twice";
  inflightWSRequests.mark(sid);
  inflightWSRequests.mark(sid);
  inflightWSRequests.release(sid);
  const inputs = inputsOf(depsOver(createQueue(), createDelivery(), createWS([], [])), sid);
  assert.equal(inputs.taken, true, "one release must not clear a second outstanding request");
  assert.equal(legacyGate.hasWork(inputs), true);
  inflightWSRequests.release(sid);
  assert.equal(inputsOf(depsOver(createQueue(), createDelivery(), createWS([], [])), sid).taken, false);
});

test("a rejected retained row keeps the gate on and is never drained — mutation: drain sends failureState rows", () => {
  const queue = createQueue();
  queue.enqueue(SID, "unsafe to resend");
  const takenRow = queue.take(SID, queue.getData().messageQueue[SID][0].id);
  if (!takenRow) throw new Error("row must be takeable");
  queue.restoreItem(SID, takenRow.item, takenRow.index, "send failed", "rejected");
  const inputs = inputsOf(depsOver(queue, createDelivery(), createWS([], [])), SID);
  assert.equal(inputs.queued, true, "a rejected row is still tracked legacy work");
  assert.equal(legacyGate.hasWork(inputs), true);
  const deps = depsOver(queue, createDelivery(), createWS([], []));
  assert.equal(deps.queue.hasQueued(SID), true, "the drain must retain the rejected row");
});

/** Idle-flush seams with a spy flush; `owned` models the server-queue owner set. */
const flushDeps = (owned: boolean, flushed: string[]): IdleFlushDeps => ({
  owns: (sid) => owned && sid === SID,
  flush: (sid) => flushed.push(sid),
});

test("sessions_list row: server-owned idle session suppressed — mutation: delete `|| deps.owns(row.ID)`", () => {
  const flushed: string[] = [];
  assert.equal(legacyGate.onSessionsListRow({ ID: SID, AgentBusy: false }, flushDeps(true, flushed)), false);
  assert.deepEqual(flushed, [], "an owned session must stay on the server-queue path");
});

test("agent_busy frame: server-owned idle session suppressed — mutation: delete `|| deps.owns(sessionID)`", () => {
  const flushed: string[] = [];
  assert.equal(legacyGate.onAgentBusyFrame(SID, false, flushDeps(true, flushed)), false);
  assert.deepEqual(flushed, [], "an owned session must stay on the server-queue path");
});

test("sessions_list row: legacy idle session flushes — mutation: delete `deps.flush(row.ID)`", () => {
  const flushed: string[] = [];
  assert.equal(legacyGate.onSessionsListRow({ ID: SID, AgentBusy: false }, flushDeps(false, flushed)), true);
  assert.deepEqual(flushed, [SID]);
  assert.equal(legacyGate.onSessionsListRow({ ID: SID, AgentBusy: true }, flushDeps(false, flushed)), false);
  assert.equal(legacyGate.onSessionsListRow({ ID: SID }, flushDeps(false, flushed)), false);
  assert.deepEqual(flushed, [SID]);
});

test("agent_busy frame: legacy idle session flushes — mutation: delete `deps.flush(sessionID)`", () => {
  const flushed: string[] = [];
  assert.equal(legacyGate.onAgentBusyFrame(SID, false, flushDeps(false, flushed)), true);
  assert.deepEqual(flushed, [SID]);
  assert.equal(legacyGate.onAgentBusyFrame(SID, true, flushDeps(false, flushed)), false);
  assert.deepEqual(flushed, [SID]);
});

test("legacy flush is one byte-identical combined frame — mutation: reorder the joined texts or attachments", () => {
  const queue = createQueue();
  const first = realAttachment("a.txt", "QUFB");
  const second = realAttachment("b.txt", "QkJC");
  queue.enqueue(SID, "first");
  queue.enqueue(SID, "second", [first, second]);
  const sent: Array<Record<string, unknown>> = [];
  // Production adapters, mirroring actions/queue/flushQueuedMessagesOnIdle.ts.
  flushQueueOnIdle(SID, {
    dequeue: (id) => queue.dequeueAll(id),
    send: (payload) => {
      sent.push(payload);
      return true;
    },
    restore: (id, content, attachments) => queue.enqueue(id, content, attachments as WireAttachment[]),
  });
  const expected = {
    sessionID: SID,
    content: "first\n\nsecond",
    attachments: [first, second],
  };
  assert.deepEqual(sent, [expected]);
  assert.equal(JSON.stringify(sent[0]), JSON.stringify(expected), "the wire frame must be byte-identical");
  const atts = (sent[0].attachments ?? []) as WireAttachment[];
  assert.equal(atts[0]?.data, "QUFB", "attachment order follows queue order");
  assert.equal(atts[1]?.data, "QkJC");
  assert.equal(queue.hasQueued(SID), false, "a successful send must not restore");
});

test("a failed legacy send restores the combined payload — mutation: make restore a no-op", () => {
  const queue = createQueue();
  const att = realAttachment("r.txt", "UkVT");
  queue.enqueue(SID, "only", [att]);
  flushQueueOnIdle(SID, {
    dequeue: (id) => queue.dequeueAll(id),
    send: refuseSend,
    restore: (id, content, attachments) => queue.enqueue(id, content, attachments as WireAttachment[]),
  });
  assert.equal(queue.hasQueued(SID), true, "the frame must survive an offline send for the gate to keep blocking");
  const restored = queue.getData().messageQueue[SID][0];
  assert.equal(restored.content, "only", "the restored text must match the flushed frame");
  assert.deepEqual(restored.attachments, [att], "the restored attachment bytes must match");
  assert.equal(restored.attachments?.[0]?.data, "UkVT");
});

import assert from "node:assert/strict";
import { test } from "node:test";
import { QueueClient } from "./queueClient.ts";
import type { QueueStatePayload } from "./wire.ts";

interface Frame {
  type: string;
  payload: Record<string, unknown>;
  id: string;
}
interface Harness {
  frames: Frame[];
  client: QueueClient;
  setOnline: (online: boolean) => void;
  setBlocked: (blocked: boolean) => void;
}
const statePayload = (over: Partial<QueueStatePayload>): QueueStatePayload => ({
  sessionID: "s1",
  queueProtocol: 1,
  capabilities: { capNormal: true, capActive: true },
  snapshotEpoch: 1,
  queueRevision: 1,
  items: [],
  summary: {},
  hasMore: false,
  doneItems: [],
  doneHasMore: false,
  ...over,
});
const isProbe = (frame: Frame): boolean => frame.type === "queue_snapshot";
const isStatus = (frame: Frame): boolean => frame.type === "queue_status";
const sessionOf = (frame: Frame): unknown => frame.payload.sessionID;
const typeOf = (frame: Frame): string => frame.type;
const opIDOf = (frame: Frame): string => String(frame.payload.clientOpId);
const opIDsOf = (frame: Frame): string[] => frame.payload.clientOpIds as string[];
const targetOf = (frame: Frame): unknown[] => [frame.payload.sessionID, frame.payload.content];
const unchanged = (): void => {};
const probedSessions = (h: Harness): unknown[] => h.frames.filter(isProbe).map(sessionOf);
const isEnqueue = (frame: Frame): boolean => frame.type === "queue_enqueue";
const reply = (h: Harness, frame: Frame, type: string, payload: unknown): boolean =>
  h.client.receive({ type, id: frame.id, payload });
const owned = (h: Harness): void => {
  h.client.select("s1");
  reply(h, h.frames[0], "queue_state", statePayload({}));
  h.frames.length = 0;
};
const harness = (): Harness => {
  const frames: Frame[] = [];
  let online = true;
  let blocked = false;
  const client = new QueueClient(
    (type, payload, id) => {
      if (!online) return false;
      frames.push({ type, payload, id });
      return true;
    },
    () => blocked,
    unchanged,
  );
  return {
    frames,
    client,
    setOnline: (value) => {
      online = value;
    },
    setBlocked: (value) => {
      blocked = value;
    },
  };
};

// Mutation: connect must leave negotiated idle sessions unreprobed.
test("connect probes active and parked sessions, not idle owned sessions", () => {
  const h = harness();
  owned(h);
  h.client.select("s2");
  reply(h, h.frames[0], "queue_state", statePayload({ sessionID: "s2" }));
  h.client.select("s3");
  reply(h, h.frames[1], "queue_state", statePayload({ sessionID: "s3" }));
  h.setOnline(false);
  h.client.enqueue("s1", "parked A", []);
  h.setOnline(true);
  h.frames.length = 0;
  h.client.connect();
  assert.deepEqual(probedSessions(h), ["s1", "s3"]);
});

// Mutation: a valid replay request that fails transport must stay parked.
test("failed parked replay remains eligible on the next handshake", () => {
  const h = harness();
  owned(h);
  h.setOnline(false);
  h.client.enqueue("s1", "parked", []);
  h.setOnline(true);
  h.client.connect();
  const probe = h.frames.at(-1) as Frame;
  h.setOnline(false);
  reply(h, probe, "queue_state", statePayload({}));
  assert.equal(h.client.parkedCount(), 1);
  h.setOnline(true);
  h.frames.length = 0;
  h.client.connect();
  reply(h, h.frames.at(-1) as Frame, "queue_state", statePayload({}));
  assert.equal(h.frames.filter(isEnqueue).length, 1);
});

// Mutation: reconnect only the selected session and strand another owned session's parked op.
test("reconnect negotiates every owned session and replays parked ops once in session and op order", () => {
  const h = harness();
  owned(h);
  h.client.select("s2");
  reply(h, h.frames[0], "queue_state", statePayload({ sessionID: "s2" }));
  h.frames.length = 0;
  h.setOnline(false);
  h.client.enqueue("s1", "A first", []);
  h.client.enqueue("s1", "A second", []);
  h.client.enqueue("s2", "B parked", []);
  h.setOnline(true);
  h.frames.length = 0;
  h.client.connect();
  const probes = h.frames.filter(isProbe);
  assert.deepEqual(probes.map(sessionOf), ["s1", "s2"]);
  for (const probe of probes) {
    reply(h, probe, "queue_state", statePayload({ sessionID: String(probe.payload.sessionID) }));
  }
  const replays = h.frames.filter(isEnqueue);
  assert.deepEqual(replays.map(targetOf), [
    ["s1", "A first"], ["s1", "A second"], ["s2", "B parked"],
  ]);
  const originalIDs = replays.map(opIDOf);
  assert.equal(new Set(originalIDs).size, 3, "each parked op keeps its original unique id");
  h.setOnline(false);
  h.client.disconnect();
  h.setOnline(true);
  h.frames.length = 0;
  h.client.connect();
  for (const probe of h.frames.filter(isProbe)) {
    reply(h, probe, "queue_state", statePayload({ sessionID: String(probe.payload.sessionID) }));
  }
  const secondReplay = h.frames.filter(isEnqueue);
  assert.equal(secondReplay.length, 0, "reconnect does not duplicate ops already handed to transport");
  assert.deepEqual(
    h.frames.filter(isStatus).flatMap(opIDsOf).sort(),
    [...originalIDs].sort(),
    "status recovery retains every original op id",
  );
});

// Mutation: retry a definitively unsupported queue protocol on every recovery tick.
test("definitively unsupported probe errors never retry", () => {
  const h = harness();
  h.client.select("s1");
  h.client.receive({ type: "error", id: h.frames[0].id, error: "queue wire disabled" });
  const before = h.frames.length;
  h.client.refresh("s1");
  h.client.refresh("s1");
  assert.equal(h.frames.length, before);
  assert.equal(h.client.owns("s1"), false);
});

// Mutation: allow a sticky-owned unsupported server to enqueue during reconnect refusal.
test("unsupported response blocks enqueue for a previously owned session", () => {
  const h = harness();
  owned(h);
  h.client.disconnect();
  h.client.connect();
  const probe = h.frames.at(-1);
  assert.equal(probe?.type, "queue_snapshot");
  h.client.receive({ type: "error", id: probe?.id, error: "queue wire disabled" });
  assert.equal(h.client.enqueue("s1", "keep draft", []), false);
  assert.equal(h.client.view("s1").pending, 0);
});

// Mutation: a successful handshake must clear unsupported and reset backoff.
test("successful negotiation clears unsupported state and replays parked work", () => {
  const h = harness();
  owned(h);
  h.client.disconnect();
  h.client.connect();
  const probe = h.frames.at(-1);
  h.client.receive({ type: "error", id: probe?.id, error: "queue wire disabled" });
  h.client.select("s1");
  assert.equal(h.frames.length, 1, "selection does not clear unsupported state for a previously owned session");
  h.client.connect();
  const reconnectProbe = h.frames.at(-1);
  assert.equal(reconnectProbe?.type, "queue_snapshot");
  reply(h, reconnectProbe as Frame, "queue_state", statePayload({}));
  assert.equal(h.client.enqueue("s1", "available", []), true);
});

// Mutation: a second retry error must not reset backoff to one tick.
test("owned retry backoff grows to a bounded delay and recovers on the due tick", () => {
  const h = harness();
  owned(h);
  h.client.disconnect();
  h.setOnline(false);
  h.client.enqueue("s1", "queued", []);
  h.setOnline(true);
  h.client.connect();
  let probe = h.frames.find(isProbe);
  assert.ok(probe);
  for (const delay of [2, 4, 8, 8]) {
    h.client.receive({ type: "error", id: probe.id, error: "temporary failure" });
    const before = h.frames.length;
    for (let tick = 1; tick <= delay; tick += 1) {
      h.client.recoverOwned("s1");
      assert.equal(h.frames.length, before + (tick === delay ? 1 : 0), `retry after ${delay} recovery ticks`);
    }
    probe = h.frames.at(-1);
    assert.equal(probe?.type, "queue_snapshot");
  }
  reply(h, probe as Frame, "queue_state", statePayload({}));
  assert.equal(h.frames.at(-1)?.type, "queue_enqueue");
});

// Mutation: periodic recovery must omit idle owned sessions while still recovering active.
test("recoverOwned polls active and parked/failed owned only", () => {
  const h = harness();
  owned(h);
  h.client.select("s2");
  reply(h, h.frames[0], "queue_state", statePayload({ sessionID: "s2" }));
  h.setOnline(false);
  h.client.enqueue("s1", "parked", []);
  h.setOnline(true);
  h.frames.length = 0;
  h.client.recoverOwned("s2");
  assert.deepEqual(probedSessions(h), ["s2", "s1"]);
});

// Mutation: onError must distinguish probe failures from successful protocol negotiation.
test("correlated generic probe failure is consumed and remains unowned", () => {
  const h = harness();
  h.client.select("s1");
  assert.equal(h.client.receive({ type: "error", id: h.frames[0].id, error: "temporary failure" }), true);
  assert.equal(h.client.owns("s1"), false);
  assert.equal(h.client.view("s1").error, "temporary failure");
});

// Mutation: periodic retries must remain disabled for a failed first probe.
test("a never-owned probe error stops periodic reprobe", () => {
  const h = harness();
  h.client.select("s1");
  h.client.receive({ type: "error", id: h.frames[0].id, error: "down" });
  h.frames.length = 0;
  h.client.refresh("s1");
  assert.equal(h.frames.length, 0, "a never-owned failed probe is not retried periodically");
});

// Mutation: clear probeFailed on selection only for a session never owned.
test("selecting an owned session retries its failed probe at once", () => {
  const h = harness();
  owned(h);
  h.client.disconnect();
  h.client.connect();
  h.client.receive({ type: "error", id: h.frames.at(-1)?.id, error: "temporary failure" });
  h.frames.length = 0;
  h.client.select("s1");
  assert.deepEqual(h.frames.map(typeOf), ["queue_snapshot"]);
});

// Mutation: send mutations while disconnected.
test("an owned mutation while disconnected parks instead of sending", () => {
  const h = harness();
  owned(h);
  h.client.disconnect();
  h.frames.length = 0;
  assert.equal(h.client.enqueue("s1", "park", []), true);
  assert.equal(h.frames.length, 0, "mutations ride a negotiated connection only");
  assert.equal(h.client.hasWork(), true);
});

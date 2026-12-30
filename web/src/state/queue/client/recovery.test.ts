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
  arrivals: Frame[];
  writes: Frame[];
  client: QueueClient;
  setOnline: (online: boolean) => void;
}

const statePayload = (sessionID: string): QueueStatePayload => ({
  sessionID,
  queueProtocol: 1,
  capabilities: { capNormal: true, capActive: true },
  snapshotEpoch: 1,
  queueRevision: 1,
  items: [],
  summary: {},
  hasMore: false,
  doneItems: [],
  doneHasMore: false,
});

const never = (): boolean => false;
const noop = (): void => {};

const harness = (dropFirstContent?: string): Harness => {
  const arrivals: Frame[] = [];
  const writes: Frame[] = [];
  let online = true;
  let dropped = false;
  const client = new QueueClient(
    (type, payload, id) => {
      const frame = { type, payload, id };
      writes.push(frame);
      if (!online) return false;
      if (!dropped && type === "queue_enqueue" && payload.content === dropFirstContent) {
        dropped = true;
        return true;
      }
      arrivals.push(frame);
      return true;
    },
    never,
    noop,
  );
  return {
    arrivals,
    writes,
    client,
    setOnline: (value) => {
      online = value;
    },
  };
};

const reply = (h: Harness, frame: Frame, type: string, payload: unknown): boolean =>
  h.client.receive({ type, id: frame.id, payload });

const own = (h: Harness, sessionID: string): void => {
  h.client.select(sessionID);
  const probe = h.arrivals.at(-1);
  assert.equal(probe?.type, "queue_snapshot");
  assert.equal(reply(h, probe as Frame, "queue_state", statePayload(sessionID)), true);
};

const isEnqueue = (frame: Frame): boolean => frame.type === "queue_enqueue";
const isSnapshot = (frame: Frame): boolean => frame.type === "queue_snapshot";
const isStatus = (frame: Frame): boolean => frame.type === "queue_status";
const isMutation = (frame: Frame): boolean => ["queue_enqueue", "queue_remove", "queue_send"].includes(frame.type);
const typeOf = (frame: Frame): string => frame.type;
const sessionOf = (frame: Frame): unknown => frame.payload.sessionID;
const isSnapshotOfA = (frame: Frame): boolean => isSnapshot(frame) && sessionOf(frame) === "A";
const isSnapshotOfB = (frame: Frame): boolean => isSnapshot(frame) && sessionOf(frame) === "B";
const isX = (frame: Frame): boolean => contentOf(frame) === "X";
const mutations = (frames: readonly Frame[]): Frame[] => frames.filter(isEnqueue);
const contentOf = (frame: Frame): string => String(frame.payload.content);
const opIDOf = (frame: Frame): string => String(frame.payload.clientOpId);

const recover = (parkY: boolean, outcome: "missing" | "accepted", statusFirst: boolean): void => {
  const h = harness(outcome === "missing" ? "X" : undefined);
  own(h, "A");
  h.arrivals.length = 0;
  h.writes.length = 0;

  assert.equal(h.client.enqueue("A", "X", []), true);
  const xWrite = mutations(h.writes)[0];
  assert.ok(xWrite);
  const xID = opIDOf(xWrite);
  assert.equal(contentOf(xWrite), "X");
  assert.equal(
    mutations(h.arrivals).some((frame) => opIDOf(frame) === xID),
    outcome === "accepted",
    "X reaches the server only for the accepted outcome",
  );

  let yID: string | undefined;
  if (parkY) {
    h.setOnline(false);
    assert.equal(h.client.enqueue("A", "Y", []), true);
    const yWrite = mutations(h.writes).at(-1);
    assert.ok(yWrite);
    yID = opIDOf(yWrite);
    assert.equal(contentOf(yWrite), "Y");
    assert.equal(
      mutations(h.arrivals).some((frame) => opIDOf(frame) === yID),
      false,
      "offline Y never reached the server",
    );
    h.setOnline(true);
  }

  h.client.disconnect();
  h.setOnline(false);
  h.client.select("B");
  h.setOnline(true);
  h.client.connect();
  const initialProbes = h.arrivals.filter(isSnapshot);
  assert.deepEqual(
    initialProbes.map(sessionOf),
    ["A", "B"],
  );
  const probeB = initialProbes.find(isSnapshotOfB);
  const status = h.arrivals.find(isStatus);
  assert.ok(probeB);
  assert.ok(status);
  assert.deepEqual(status.payload.clientOpIds, [xID]);

  const answerA = (): void => {
    const latestProbe = h.arrivals
      .filter(isSnapshotOfA)
      .at(-1);
    assert.ok(latestProbe);
    reply(h, latestProbe, "queue_state", statePayload("A"));
  };
  const answerStatus = (): void => {
    reply(h, status, "queue_receipt", {
      sessionID: "A",
      clientOpId: xID,
      outcome,
      queueRevision: 2,
      queueProtocol: 1,
    });
  };
  if (statusFirst) {
    answerStatus();
    answerA();
  } else {
    answerA();
    answerStatus();
  }
  reply(h, probeB, "queue_state", statePayload("B"));

  const replayed = mutations(h.arrivals);
  const expectedContents = parkY ? ["X", "Y"] : ["X"];
  const expectedIDs = expectedContents.map((content) => (content === "X" ? xID : yID));
  assert.deepEqual(replayed.map(contentOf), expectedContents);
  assert.deepEqual(replayed.map(opIDOf), expectedIDs, "replay preserves each exact original clientOpId");

  for (const frame of replayed.slice(outcome === "accepted" ? 1 : 0)) {
    reply(h, frame, "queue_receipt", {
      sessionID: "A",
      clientOpId: opIDOf(frame),
      outcome: "accepted",
      queueRevision: 3,
      queueProtocol: 1,
    });
  }
  assert.equal(h.client.view("A").pending, 0);

  h.arrivals.length = 0;
  h.client.connect();
  assert.deepEqual(
    h.arrivals.filter(isSnapshot).map(sessionOf),
    ["B"],
    "after A settles, the selected B is the only session probed",
  );
};

// Mutation: use parkedCount instead of pending.size in connect().
test("a sent-only X in A recovers while B is selected", () => {
  for (const outcome of ["missing", "accepted"] as const) {
    for (const statusFirst of [true, false]) recover(false, outcome, statusFirst);
  }
});

// Mutation: remove this.waiting.has(id) in Recovery.blocked().
test("offline Y in A replays behind X with its original id", () => {
  for (const outcome of ["missing", "accepted"] as const) {
    for (const statusFirst of [true, false]) recover(true, outcome, statusFirst);
  }
});

// Mutation: remove the probing guard in probe().
test("5s recovery ticks defer a dropped probe until 15s and warn unresolved sent X at 30s", (t) => {
  t.mock.timers.enable({ apis: ["Date"], now: 0 });
  const h = harness();
  own(h, "A");
  h.arrivals.length = 0;
  assert.equal(h.client.enqueue("A", "X", []), true);
  const sentX = mutations(h.arrivals)[0];
  const xID = opIDOf(sentX);
  assert.equal(contentOf(sentX), "X");

  h.client.disconnect();
  h.arrivals.length = 0;
  h.client.connect();
  const firstProbe = h.arrivals.find(isSnapshot);
  assert.ok(firstProbe);
  assert.equal(firstProbe.payload.sessionID, "A");
  assert.deepEqual(h.arrivals.find(isStatus)?.payload.clientOpIds, [xID]);

  t.mock.timers.setTime(5_000);
  h.client.recoverOwned("A");
  assert.equal(h.arrivals.filter(isSnapshot).length, 1);
  t.mock.timers.setTime(6_000);
  h.client.recoverOwned("A");
  assert.equal(h.arrivals.filter(isSnapshot).length, 1);
  t.mock.timers.setTime(15_000);
  h.client.recoverOwned("A");
  const probes = h.arrivals.filter(isSnapshot);
  assert.equal(probes.length, 2);
  assert.notEqual(probes[0].id, probes[1].id);

  t.mock.timers.setTime(29_999);
  assert.equal(h.client.view("A").error, undefined);
  t.mock.timers.setTime(30_000);
  assert.equal(h.client.view("A").error, "Queue recovery is taking longer than expected.");
});

// Mutation: remove isStaleMissing guard from onReceipt.
test("a delayed missing status cannot replay an already recovered X", (t) => {
  t.mock.timers.enable({ apis: ["Date"], now: 0 });
  const h = harness("X");
  own(h, "A");
  assert.equal(h.client.enqueue("A", "X", []), true);
  const xWrite = mutations(h.writes).at(-1);
  assert.ok(xWrite);
  const xID = opIDOf(xWrite);

  h.client.disconnect();
  h.arrivals.length = 0;
  h.client.connect();

  const replies: { at: number; run: () => void }[] = [];
  let nextArrival = 0;
  for (let second = 0; second <= 21; second += 1) {
    t.mock.timers.setTime(second * 1_000);
    if (second > 0 && second % 5 === 0) h.client.recoverOwned("A");

    for (let index = 0; index < replies.length;) {
      if (replies[index].at > second) {
        index += 1;
        continue;
      }
      const [due] = replies.splice(index, 1);
      due.run();
    }

    const newArrivals = h.arrivals.slice(nextArrival);
    nextArrival = h.arrivals.length;
    for (const frame of newArrivals) {
      if (frame.type === "queue_snapshot") {
        replies.push({ at: second + 6, run: () => reply(h, frame, "queue_state", statePayload("A")) });
      } else if (frame.type === "queue_status") {
        const outcome = mutations(h.arrivals).some((mutation) => opIDOf(mutation) === xID) ? "accepted" : "missing";
        replies.push({
          at: second + 6,
          run: () =>
            reply(h, frame, "queue_receipt", {
              sessionID: "A",
              clientOpId: xID,
              outcome,
              queueRevision: 2,
              queueProtocol: 1,
            }),
        });
      } else if (frame.type === "queue_enqueue") {
        replies.push({
          at: second + 6,
          run: () =>
            reply(h, frame, "queue_receipt", {
              sessionID: "A",
              clientOpId: opIDOf(frame),
              outcome: "accepted",
              queueRevision: 3,
              queueProtocol: 1,
            }),
        });
      }
    }
  }

  const serverX = mutations(h.arrivals).filter(isX);
  assert.deepEqual(serverX.map(opIDOf), [xID]);
  assert.equal(h.client.view("A").pending, 0);
});

// Mutation: remove the replayParked() call after a missing receipt.
test("missing X replays before parked remove and idle mutations", () => {
  const h = harness("X");
  own(h, "A");
  h.arrivals.length = 0;
  h.writes.length = 0;
  assert.equal(h.client.enqueue("A", "X", []), true);
  const xWrite = mutations(h.writes)[0];
  assert.ok(xWrite);

  h.client.disconnect();
  h.setOnline(false);
  assert.equal(h.client.act("A", { id: "row", revision: 1 }, "remove"), false);
  assert.equal(h.client.act("A", { id: "row", revision: 1 }, "idle"), false);
  h.setOnline(true);
  h.client.connect();
  const probe = h.arrivals.find(isSnapshot);
  const status = h.arrivals.find(isStatus);
  assert.ok(probe);
  assert.ok(status);
  assert.equal(reply(h, probe, "queue_state", statePayload("A")), true);
  assert.equal(
    reply(h, status, "queue_receipt", {
      sessionID: "A",
      clientOpId: opIDOf(xWrite),
      outcome: "missing",
      queueRevision: 2,
      queueProtocol: 1,
    }),
    true,
  );
  assert.deepEqual(
    h.arrivals
      .filter(isMutation)
      .map(typeOf),
    ["queue_enqueue", "queue_remove", "queue_send"],
  );
});

// Mutation: remove the replayParked() call after a correlated error.
test("a correlated X error immediately releases parked Y", () => {
  const h = harness();
  own(h, "A");
  h.arrivals.length = 0;
  h.writes.length = 0;
  assert.equal(h.client.enqueue("A", "X", []), true);
  const xFrame = mutations(h.arrivals)[0];
  assert.ok(xFrame);
  h.setOnline(false);
  assert.equal(h.client.enqueue("A", "Y", []), true);
  h.setOnline(true);
  assert.equal(h.client.receive({ type: "error", id: xFrame.id, error: "refused" }), true);
  assert.deepEqual(mutations(h.arrivals).map(contentOf), ["X", "Y"]);
});

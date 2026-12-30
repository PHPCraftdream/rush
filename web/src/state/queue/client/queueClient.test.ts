// Native-Node tests for the v1 queue client core (plan §5.4/§2/§3): correlated
// probe handshake and sticky ownership, validated paged snapshots, CAS
// mutations, parked-op replay, receipts. Each test names its one mutation.
import assert from "node:assert/strict";
import { test } from "node:test";
import { QueueClient } from "./queueClient.ts";
import type { QueueItem, QueueStatePayload } from "./wire.ts";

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

/** A full queue_state payload with overrides. */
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

const item = (id: string, state: string, revision: number): QueueItem => ({
  id,
  clientOpId: "op",
  seq: 1,
  revision,
  state,
  content: "x",
});

const isEnqueue = (f: Frame): boolean => f.type === "queue_enqueue";
const isEdit = (f: Frame): boolean => f.type === "queue_edit";
const isStatus = (f: Frame): boolean => f.type === "queue_status";

const itemID = (i: QueueItem): string => i.id;

const noop = (): void => {};

/** Answers one recorded frame through the client, keeping the correlation. */
const reply = (
  h: Harness,
  frame: Frame,
  type: string,
  payload: unknown,
): boolean => h.client.receive({ type, id: frame.id, payload });

/** Selects s1 and answers its probe so the session is confirmed and owned. */
const owned = (h: Harness, items: QueueItem[] = []): void => {
  h.client.select("s1");
  reply(h, h.frames[0], "queue_state", statePayload({ items }));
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
    noop,
  );
  return { frames, client, setOnline: (v) => (online = v), setBlocked: (v) => (blocked = v) };
};

// Mutation: drop queueProtocol from the probe payload.
test("select probes with queueProtocol 1 as the first queue frame", () => {
  const h = harness();
  h.client.select("s1");
  assert.equal(h.frames[0].type, "queue_snapshot");
  assert.equal(h.frames[0].payload.queueProtocol, 1);
  assert.equal(h.frames[0].payload.sessionID, "s1");
});

// Mutation: clear ownership in disconnect().
test("the correlated probe reply grants sticky ownership that survives disconnect", () => {
  const h = harness();
  h.client.select("s1");
  reply(h, h.frames[0], "queue_state", statePayload({}));
  assert.equal(h.client.owns("s1"), true);
  h.client.disconnect();
  assert.equal(h.client.owns("s1"), true);
});

// Mutation: grant ownership regardless of capNormal.
test("a probe reply without capNormal grants no ownership", () => {
  const h = harness();
  h.client.select("s1");
  reply(h, h.frames[0], "queue_state", statePayload({ capabilities: { capNormal: false, capActive: true } }));
  assert.equal(h.client.owns("s1"), false);
});

// Mutation: grant ownership while the blocked gate holds.
test("a probe reply while blocked grants no ownership; refresh after the drain cuts over", () => {
  const h = harness();
  h.setBlocked(true);
  h.client.select("s1");
  reply(h, h.frames[0], "queue_state", statePayload({}));
  assert.equal(h.client.owns("s1"), false);
  h.setBlocked(false);
  h.client.refresh("s1");
  reply(h, h.frames[1], "queue_state", statePayload({}));
  assert.equal(h.client.owns("s1"), true);
});

// Mutation: drop confirmedWaiting from the blocked view check.
test("blocked shows in the view only after a valid probe while the gate blocks", () => {
  const h = harness();
  h.setBlocked(true);
  h.client.select("s1");
  assert.equal(h.client.view("s1").blocked, false, "an unprobed session never shows blocked");
  reply(h, h.frames[0], "queue_state", statePayload({}));
  assert.equal(h.client.view("s1").blocked, true, "a valid probe under the gate confirms waiting");
  assert.equal(h.client.owns("s1"), false);
  h.setBlocked(false);
  h.client.refresh("s1");
  reply(h, h.frames[1], "queue_state", statePayload({}));
  assert.equal(h.client.owns("s1"), true);
  h.setBlocked(true);
  // An already-owned session never switches back: confirmedWaiting drives blocked.
  assert.equal(h.client.view("s1").blocked, false);
  assert.equal(h.client.owns("s1"), true);
});

// Mutation: grant ownership on any uncorrelated queue_state.
test("an uncorrelated queue_state without a registered frame id grants nothing", () => {
  const h = harness();
  h.client.select("s1");
  h.client.receive({ type: "queue_state", payload: statePayload({}) });
  assert.equal(h.client.owns("s1"), false, "no id, no ownership");
  h.client.receive({ type: "queue_state", id: h.frames[0].id, payload: statePayload({ sessionID: "s2" }) });
  assert.equal(h.client.owns("s2"), false, "a mismatched session id grants nothing");
});

// Mutation: allow enqueue without ownership.
test("enqueue refuses before ownership", () => {
  const h = harness();
  h.client.select("s1");
  assert.equal(h.client.enqueue("s1", "hi", []), false);
  assert.equal(h.frames.length, 1, "only the probe went out");
});

// Mutation: pass legacy data through without converting to base64.
test("enqueue converts legacy data attachments to base64 on the wire", () => {
  const h = harness();
  owned(h);
  assert.equal(h.client.enqueue("s1", "hi", [{ fileName: "a.txt", mimeType: "text/plain", data: "YQ==" }]), true);
  assert.deepEqual(h.frames[0].payload.attachments, [{ fileName: "a.txt", mimeType: "text/plain", base64: "YQ==" }]);
});

// Mutation: return false when the enqueue frame write fails.
test("an offline owned enqueue parks the exact payload and returns true", () => {
  const h = harness();
  owned(h);
  h.setOnline(false);
  assert.equal(h.client.enqueue("s1", "keep me", [{ fileName: "a.txt", mimeType: "text/plain", data: "YQ==" }]), true);
  assert.equal(h.client.hasWork(), true);
  assert.equal(h.client.view("s1").rejected.length, 0, "a parked op is not a rejected draft");
});

// Mutation: drop parked ops from the post-handshake replay.
test("reconnect replays the parked op with the same clientOpId after the handshake", () => {
  const h = harness();
  owned(h);
  h.setOnline(false);
  h.client.enqueue("s1", "keep me", []);
  h.setOnline(true);
  h.frames.length = 0;
  h.client.connect();
  assert.equal(h.frames.length, 1, "a never-sent op has no status to ask");
  assert.equal(h.frames[0].type, "queue_snapshot", "the probe leads the reconnect");
  reply(h, h.frames[0], "queue_state", statePayload({}));
  assert.equal(h.frames[1].type, "queue_enqueue");
  assert.equal(h.frames[1].payload.content, "keep me");
  assert.equal(h.client.view("s1").pending, 1, "the replay is the same op, not a second one");
});

// Mutation: drop the clientOpIds list from queue_status.
test("a status accepted receipt settles a lost-ack op with no replay", () => {
  const h = harness();
  owned(h);
  h.client.enqueue("s1", "sent", []);
  h.client.disconnect();
  h.frames.length = 0;
  h.client.connect();
  reply(h, h.frames[0], "queue_state", statePayload({}));
  reply(h, h.frames[1], "queue_receipt", {
    sessionID: "s1",
    clientOpId: (h.frames[1].payload.clientOpIds as string[])[0],
    outcome: "accepted",
    queueRevision: 2,
    queueProtocol: 1,
  });
  const replays = h.frames.filter(isEnqueue);
  assert.equal(replays.length, 0, "an accepted op is never replayed");
  assert.equal(h.client.view("s1").pending, 0);
});

// Mutation: replay an accepted op or revise the snapshot on receipt.
test("an accepted receipt settles pending, refreshes, and never advances the snapshot revision", () => {
  const h = harness();
  owned(h);
  h.client.enqueue("s1", "hi", []);
  const opID = h.frames[0].payload.clientOpId;
  h.frames.length = 0;
  h.client.receive({
    type: "queue_receipt",
    payload: { sessionID: "s1", clientOpId: opID, outcome: "accepted", queueRevision: 9 },
  });
  assert.equal(h.client.view("s1").pending, 0);
  assert.equal(h.frames[0].type, "queue_snapshot", "a receipt refreshes, not revises");
  reply(h, h.frames[0], "queue_state", statePayload({ queueRevision: 9 }));
  assert.ok(h.client.view("s1").refusal === undefined);
});

// Mutation: drop the retained draft on a conflict receipt.
test("a conflict receipt retains the draft with a typed refusal persisting after refresh", () => {
  const h = harness();
  owned(h);
  h.client.enqueue("s1", "mine", [{ fileName: "a.txt", mimeType: "text/plain", data: "YQ==" }]);
  const opID = h.frames[0].payload.clientOpId;
  h.client.receive({
    type: "queue_receipt",
    payload: { sessionID: "s1", clientOpId: opID, outcome: "conflict", error: "conflict", queueRevision: 5 },
  });
  const view = h.client.view("s1");
  assert.equal(view.rejected.length, 1);
  assert.deepEqual(view.rejected[0].attachments, [{ fileName: "a.txt", mimeType: "text/plain", data: "YQ==" }]);
  assert.equal(view.refusal?.outcome, "conflict");
  h.client.refresh("s1");
  const refresh = h.frames[h.frames.length - 1];
  reply(h, refresh, "queue_state", statePayload({
    items: [item("wq_9", "pending", 6)],
    queueRevision: 5,
  }));
  assert.deepEqual(h.client.view("s1").items.map(itemID), ["wq_9"], "the distinct refresh row applied");
  assert.equal(h.client.view("s1").refusal?.outcome, "conflict", "the refusal survives the refresh");
});

// Mutation: retain a draft on an uncertain receipt.
test("an uncertain receipt settles without retaining a new draft", () => {
  const h = harness();
  owned(h);
  h.client.enqueue("s1", "maybe ran", []);
  const opID = h.frames[0].payload.clientOpId;
  h.client.receive({
    type: "queue_receipt",
    payload: { sessionID: "s1", clientOpId: opID, outcome: "uncertain", error: "generation gone", queueRevision: 3 },
  });
  assert.equal(h.client.view("s1").rejected.length, 0);
  assert.equal(h.client.view("s1").pending, 0);
});

// Mutation: omit content or attachments from queue_edit.
test("act edit sends content and converted attachments", () => {
  const h = harness();
  owned(h, [item("wq_1", "pending", 4)]);
  h.client.act("s1", { id: "wq_1", revision: 4 }, "edit", "new text", [
    { fileName: "a.txt", mimeType: "text/plain", data: "YQ==" },
  ]);
  assert.equal(h.frames[0].type, "queue_edit");
  assert.deepEqual(h.frames[0].payload.attachments, [{ fileName: "a.txt", mimeType: "text/plain", base64: "YQ==" }]);
  assert.equal(h.frames[0].payload.expectRevision, 4);
});

// Mutation: add a targetToken to the idle queue_send.
test("act idle sends queue_send without a targetToken", () => {
  const h = harness();
  owned(h, [item("wq_1", "pending", 4)]);
  h.client.act("s1", { id: "wq_1", revision: 4 }, "idle");
  const frame = h.frames[0];
  assert.equal(frame.type, "queue_send");
  assert.equal(frame.payload.mode, "idle");
  assert.equal("targetToken" in frame.payload, false);
  assert.deepEqual(frame.payload.itemRefs, [{ itemId: "wq_1", expectRevision: 4 }]);
});

// Mutation: allow inject without a live token.
test("act inject without a live token refuses", () => {
  const h = harness();
  owned(h);
  assert.equal(h.client.act("s1", { id: "wq_1", revision: 1 }, "inject"), false);
  assert.equal(h.frames.length, 0);
});

// Mutation: fold failed rows or split the fold into one op per row.
test("fold is one queue_send over pending rows only with the target token", () => {
  const h = harness();
  owned(h, [item("wq_1", "pending", 2), item("wq_2", "failed", 5)]);
  h.client.refresh("s1");
  reply(h, h.frames[0], "queue_state", statePayload({
    items: [item("wq_1", "pending", 2), item("wq_2", "failed", 5), item("wq_3", "pending", 6)],
    activeTarget: "tok-1",
    queueRevision: 3,
  }));
  h.frames.length = 0;
  assert.equal(h.client.fold("s1", "interrupt", "folded", []), true);
  assert.equal(h.frames.length, 1, "two eligible rows still fold into exactly one op");
  const frame = h.frames[0];
  assert.equal(frame.type, "queue_send");
  assert.deepEqual(
    frame.payload.itemRefs,
    [{ itemId: "wq_1", expectRevision: 2 }, { itemId: "wq_3", expectRevision: 6 }],
    "failed rows never fold",
  );
  assert.equal(frame.payload.mode, "interrupt");
  assert.equal(frame.payload.targetToken, "tok-1");
  assert.deepEqual(frame.payload.draft, { content: "folded", attachments: [] });
});

// Mutation: drop the draft instead of retaining it.
test("fold without a live token retains the draft", () => {
  const h = harness();
  owned(h);
  assert.equal(h.client.fold("s1", "interrupt", "folded", []), true);
  assert.equal(h.frames.length, 0);
  assert.equal(h.client.view("s1").rejected.length, 1);
});

// Mutation: refresh on stale hints too.
test("a hint above the snapshot revision refreshes a confirmed session", () => {
  const h = harness();
  owned(h);
  h.client.receive({ type: "queue_hint", payload: { sessionID: "s1", queueRevision: 9 } });
  assert.equal(h.frames[0].type, "queue_snapshot");
  h.client.receive({ type: "queue_hint", payload: { sessionID: "s1", queueRevision: 1 } });
  assert.equal(h.frames.length, 1, "a stale hint is ignored");
});

// Mutation: drop the page buffer instead of continuing at the token.
test("paging accumulates validated pages at a stable revision", () => {
  const h = harness();
  owned(h);
  h.client.refresh("s1");
  reply(h, h.frames[0], "queue_state", statePayload({
    items: [item("wq_1", "pending", 1)],
    hasMore: true,
    pageToken: "p1",
    queueRevision: 7,
    snapshotEpoch: 3,
  }));
  reply(h, h.frames[1], "queue_state", statePayload({
    items: [item("wq_2", "pending", 2)],
    pageToken: "p1",
    queueRevision: 7,
    snapshotEpoch: 3,
  }));
  assert.deepEqual(h.client.view("s1").items.map(itemID), ["wq_1", "wq_2"]);
  assert.equal(h.client.view("s1").items.length && h.client.view("s1").error, undefined);
});

// Mutation: continue paging across a revision change.
test("a stale page restarts paging from the head", () => {
  const h = harness();
  owned(h);
  h.client.refresh("s1");
  reply(h, h.frames[0], "queue_state", statePayload({
    items: [item("wq_1", "pending", 1)],
    hasMore: true,
    pageToken: "p1",
    queueRevision: 7,
  }));
  reply(h, h.frames[1], "queue_state", statePayload({
    items: [item("wq_2", "pending", 2)],
    pageToken: "p1",
    queueRevision: 8,
  }));
  const restart = h.frames[2];
  assert.equal(restart.type, "queue_snapshot");
  assert.equal("pageToken" in restart.payload, false, "the invalidated page restarts from the head");
  assert.deepEqual(h.client.view("s1").items, []);
});

// Mutation: ignore correlated probe errors.
test("a correlated probe error is consumed and leaves the session unowned", () => {
  const h = harness();
  h.client.select("s1");
  assert.equal(h.client.receive({ type: "error", id: h.frames[0].id, error: "queue wire disabled" }), true);
  assert.equal(h.client.owns("s1"), false);
  assert.equal(h.client.view("s1").error, "queue wire disabled");
});

// Mutation: reprobe periodically against an unknown server.
test("an unknown server probe reply stops the periodic reprobe", () => {
  const h = harness();
  h.client.select("s1");
  reply(h, h.frames[0], "queue_state", statePayload({ queueProtocol: 2 }));
  assert.equal(h.client.owns("s1"), false);
  h.frames.length = 0;
  h.client.refresh("s1");
  assert.equal(h.frames.length, 0, "an unknown server is not probed periodically");
  h.client.select("s1");
  assert.equal(h.frames.length, 1, "an explicit selection may retry");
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

// Mutation: keep activeTarget across disconnect.
test("disconnect clears the active target", () => {
  const h = harness();
  owned(h, [item("wq_1", "pending", 1)]);
  h.client.refresh("s1");
  reply(h, h.frames[0], "queue_state", statePayload({ activeTarget: "tok-1", queueRevision: 2 }));
  assert.equal(h.client.act("s1", { id: "wq_1", revision: 1 }, "inject"), true);
  h.client.disconnect();
  assert.equal(h.client.view("s1").activeTarget, undefined, "the token drops at disconnect");
  h.frames.length = 0;
  h.client.connect();
  reply(h, h.frames[0], "queue_state", statePayload({}));
  h.frames.length = 0;
  assert.equal(h.client.act("s1", { id: "wq_1", revision: 1 }, "inject"), false);
  assert.equal(h.frames.length, 0, "no mutation without a live token");
});

// Mutation: allow active control without capActive.
test("a probe reply without capActive refuses active-control mutations", () => {
  const h = harness();
  h.client.select("s1");
  reply(h, h.frames[0], "queue_state", statePayload({ capabilities: { capNormal: true, capActive: false } }));
  assert.equal(h.client.owns("s1"), true);
  h.client.refresh("s1");
  reply(h, h.frames[1], "queue_state", statePayload({
    capabilities: { capNormal: true, capActive: false },
    activeTarget: "tok-1",
  }));
  h.frames.length = 0;
  assert.equal(h.client.act("s1", { id: "wq_1", revision: 1 }, "inject"), false);
  assert.equal(h.frames.length, 0, "no active control without capActive");
});

// Mutation: settle a missing op without replaying it.
test("a status missing receipt replays the still-outstanding sent op with the same id", () => {
  const h = harness();
  owned(h);
  h.client.enqueue("s1", "unknown fate", []);
  h.client.disconnect();
  h.frames.length = 0;
  h.client.connect();
  const opID = (h.frames[1].payload.clientOpIds as string[])[0];
  assert.equal(h.frames[1].payload.reportMissing, true, "the status asks the server to report missing ops");
  reply(h, h.frames[0], "queue_state", statePayload({}));
  assert.equal(h.frames.length, 2, "nothing replays before the explicit status release");
  reply(h, h.frames[1], "queue_receipt", {
    sessionID: "s1",
    clientOpId: opID,
    outcome: "missing",
    queueRevision: 2,
    queueProtocol: 1,
  });
  assert.equal(h.frames[2].type, "queue_enqueue", "a missing op is replayed");
  assert.equal(h.frames[2].payload.clientOpId, opID, "the same op id replays");
});

// Mutation: settle all pending ops on one correlated error.
test("a mutation error settles only the correlated op", () => {
  const h = harness();
  owned(h);
  h.client.enqueue("s1", "first", []);
  h.client.enqueue("s1", "second", []);
  h.client.receive({ type: "error", id: h.frames[1].id, error: "bad frame" });
  const view = h.client.view("s1");
  assert.equal(view.pending, 1, "the uncorrelated op stays pending");
  assert.equal(view.rejected.length, 1);
  assert.equal(view.rejected[0].content, "second", "the correlated op's draft is retained");
});

// Mutation: skip the refusal when the op has no draft.
test("a conflict receipt without a draft sets the refusal and keeps the edit text", () => {
  const h = harness();
  owned(h, [item("wq_1", "pending", 4)]);
  h.client.act("s1", { id: "wq_1", revision: 4 }, "edit", "edited text");
  const opID = h.frames[0].payload.clientOpId;
  h.client.receive({
    type: "queue_receipt",
    payload: { sessionID: "s1", clientOpId: opID, outcome: "conflict", error: "stale", queueRevision: 5 },
  });
  const view = h.client.view("s1");
  assert.equal(view.refusal?.outcome, "conflict", "a draftless edit still refuses");
  assert.equal(view.rejected[0].content, "edited text", "the refused edit text survives");
});

// Mutation: ignore sent pending ops in hasWork.
test("hasWork counts a sent pending op", () => {
  const h = harness();
  owned(h);
  h.client.enqueue("s1", "in flight", []);
  assert.equal(h.client.hasWork(), true, "a sent op awaiting its receipt is local work");
});


// Mutation: drop the draft on a correlated mutation error.
test("a correlated mutation error retains the draft with a typed refusal", () => {
  const h = harness();
  owned(h);
  h.client.enqueue("s1", "hi", []);
  assert.equal(h.client.receive({ type: "error", id: h.frames[0].id, error: "queue protocol not negotiated" }), true);
  const view = h.client.view("s1");
  assert.equal(view.refusal?.outcome, "error");
  assert.equal(view.refusal?.error, "queue protocol not negotiated");
  assert.equal(view.rejected.length, 1);
  assert.equal(view.pending, 0);
});

// Mutation: consume errors with unknown ids.
test("an error with an unknown id is not consumed", () => {
  const h = harness();
  assert.equal(h.client.receive({ type: "error", id: "nope", error: "x" }), false);
});

// Mutation: ignore parked ops and drafts in hasWork.
test("hasWork counts local parked ops and drafts only", () => {
  const h = harness();
  owned(h, [item("wq_1", "pending", 1)]);
  assert.equal(h.client.hasWork(), false, "server items are not local work");
  h.setOnline(false);
  h.client.enqueue("s1", "parked", []);
  assert.equal(h.client.hasWork(), true);
});

// Mutation: omit edit ops from the reconnect status request.
test("all ops including edit are asked by reconnect status", () => {
  const h = harness();
  owned(h, [item("wq_1", "pending", 4)]);
  h.client.act("s1", { id: "wq_1", revision: 4 }, "edit", "new");
  const opID = h.frames[0].payload.clientOpId;
  h.client.disconnect();
  h.frames.length = 0;
  h.client.connect();
  assert.deepEqual(h.frames[1].payload.clientOpIds, [opID]);
});

// Mutation: keep the draft instead of dropping it in dismiss.
test("dismiss drops one retained draft", () => {
  const h = harness();
  owned(h);
  h.client.fold("s1", "interrupt", "held", []);
  const id = h.client.view("s1").rejected[0].id;
  h.client.dismiss("s1", id);
  assert.equal(h.client.view("s1").rejected.length, 0);
});

// Mutation: refresh does not probe an owned but unnegotiated session.
test("refresh re-probes an owned session left unnegotiated by reconnect", () => {
  const h = harness();
  owned(h);
  h.client.disconnect();
  // Reconnect while another session is selected: s1 is never re-probed there.
  h.client.select("s2");
  h.client.connect();
  h.frames.length = 0;
  assert.equal(h.client.owns("s1"), true, "ownership stays sticky");
  h.client.refresh("s1");
  assert.equal(h.frames[0].type, "queue_snapshot");
  assert.equal(h.frames[0].payload.queueProtocol, 1, "a probe went out, not a bare snapshot");
});

// Overlapping heads at the SAME revision, answered new-before-old: the
// superseded (lower-generation) head reply must not commit over the new one.
// Mutation: drop the generation check in SnapshotPager.applyHead (the revision
// guard cannot catch this pair, since both heads carry revision 5).
test("a superseded same-revision head reply never replaces the fresh head", () => {
  const h = harness();
  owned(h);
  h.client.refresh("s1"); // head gen 1 (frames[0])
  h.client.refresh("s1"); // head gen 2 (frames[1]); gen 1 is superseded
  reply(h, h.frames[1], "queue_state", statePayload({
    items: [item("wq_new", "pending", 5)],
    queueRevision: 5,
  }));
  reply(h, h.frames[0], "queue_state", statePayload({
    items: [item("wq_old", "pending", 5)],
    queueRevision: 5,
  }));
  assert.deepEqual(
    h.client.view("s1").items.map(itemID),
    ["wq_new"],
    "the stale same-revision head reply is dropped",
  );
});

// Mutation: drop the `p.queueRevision < target.revision` head guard in
// SnapshotPager.applyHead — the older committed snapshot would commit over
// the newer one.
test("a head reply older than the committed revision is ignored", () => {
  const h = harness();
  owned(h);
  h.client.refresh("s1");
  reply(h, h.frames[0], "queue_state", statePayload({
    items: [item("wq_fresh", "pending", 8)],
    queueRevision: 7,
  }));
  h.client.refresh("s1");
  reply(h, h.frames[1], "queue_state", statePayload({
    items: [item("wq_stale", "pending", 2)],
    queueRevision: 6,
  }));
  assert.deepEqual(
    h.client.view("s1").items.map(itemID),
    ["wq_fresh"],
    "an older committed revision never moves the head back",
  );
});

// Mutation: share one generation counter across sessions instead of one
// SnapshotPager per session — s2's fresh head would supersede s1's.
test("per-session heads are independent: one session's refresh never supersedes another's", () => {
  const h = harness();
  owned(h);
  h.client.select("s2");
  reply(h, h.frames[0], "queue_state", statePayload({ sessionID: "s2" }));
  assert.equal(h.client.owns("s2"), true);
  h.client.refresh("s1"); // s1 head (frames[1])
  h.client.refresh("s2"); // s2 head (frames[2])
  reply(h, h.frames[2], "queue_state", statePayload({
    sessionID: "s2",
    items: [item("wq_s2", "pending", 9)],
    queueRevision: 9,
  }));
  reply(h, h.frames[1], "queue_state", statePayload({
    items: [item("wq_s1", "pending", 5)],
    queueRevision: 5,
  }));
  assert.deepEqual(h.client.view("s1").items.map(itemID), ["wq_s1"], "s1's head still commits");
  assert.deepEqual(h.client.view("s2").items.map(itemID), ["wq_s2"]);
});

// Mutation: keep the open page buffer across requestHead (drop
// `state.page = undefined`) — the superseded continuation would settle the
// stale page list over the fresh head.
test("a dropped continuation is superseded: an actual refresh always starts a new head", () => {
  const h = harness();
  owned(h);
  h.client.refresh("s1"); // head (frames[0])
  reply(h, h.frames[0], "queue_state", statePayload({
    items: [item("wq_1", "pending", 4)],
    hasMore: true,
    pageToken: "p1",
    queueRevision: 4,
    snapshotEpoch: 2,
  }));
  const continuation = h.frames[1];
  h.client.refresh("s1"); // fresh head (frames[2]); drops the open buffer
  reply(h, continuation, "queue_state", statePayload({
    items: [item("wq_2", "pending", 5)],
    queueRevision: 4,
    snapshotEpoch: 2,
  }));
  assert.equal(h.frames.length, 3, "the superseded continuation sends nothing");
  reply(h, h.frames[2], "queue_state", statePayload({
    items: [item("wq_head", "pending", 6)],
    queueRevision: 4,
    snapshotEpoch: 2,
  }));
  assert.deepEqual(
    h.client.view("s1").items.map(itemID),
    ["wq_head"],
    "only the fresh head's list commits",
  );
});

// Mutation: drop the epoch comparison in SnapshotPager.apply's continuation
// check (`p.snapshotEpoch !== page.epoch`) — the stale-epoch page would settle.
test("a continuation with a mismatched epoch restarts paging from the head", () => {
  const h = harness();
  owned(h);
  h.client.refresh("s1"); // head (frames[0])
  reply(h, h.frames[0], "queue_state", statePayload({
    items: [item("wq_1", "pending", 4)],
    hasMore: true,
    pageToken: "p1",
    queueRevision: 4,
    snapshotEpoch: 2,
  }));
  reply(h, h.frames[1], "queue_state", statePayload({
    items: [item("wq_stale", "pending", 5)],
    queueRevision: 4,
    snapshotEpoch: 3, // the epoch moved under the pinned page
  }));
  const restart = h.frames[2];
  assert.equal(restart.type, "queue_snapshot");
  assert.equal("pageToken" in restart.payload, false, "the mismatch restarts from the head");
  reply(h, restart, "queue_state", statePayload({
    items: [item("wq_fresh", "pending", 6)],
    queueRevision: 4,
    snapshotEpoch: 3,
  }));
  assert.deepEqual(
    h.client.view("s1").items.map(itemID),
    ["wq_fresh"],
    "the stale-epoch page row never commits",
  );
});

// Mutation: drop the canceled filter in SnapshotPager.append — the canceled
// rows of both pages would reach the view.
test("canceled rows are filtered from the head page and every continuation page", () => {
  const h = harness();
  owned(h);
  h.client.refresh("s1"); // head (frames[0])
  reply(h, h.frames[0], "queue_state", statePayload({
    items: [item("wq_1", "pending", 4), item("wq_x", "canceled", 5)],
    hasMore: true,
    pageToken: "p1",
    queueRevision: 4,
    snapshotEpoch: 2,
  }));
  reply(h, h.frames[1], "queue_state", statePayload({
    items: [item("wq_c", "canceled", 6), item("wq_2", "pending", 7)],
    queueRevision: 4,
    snapshotEpoch: 2,
  }));
  assert.deepEqual(
    h.client.view("s1").items.map(itemID),
    ["wq_1", "wq_2"],
    "canceled rows are filtered across pages",
  );
});

// Breaking change: losing the filtered session-stop count hides the cancellation status.
test("session-stopped cancellations remain visible as status while canceled rows stay filtered", () => {
  const h = harness();
  owned(h);
  h.client.refresh("s1"); // head (frames[0])
  reply(h, h.frames[0], "queue_state", statePayload({
    items: [
      { ...item("wq_stopped_1", "canceled", 5), lastError: "session_stopped" },
      item("wq_removed", "canceled", 6),
      item("wq_1", "pending", 7),
    ],
    hasMore: true,
    pageToken: "p1",
    queueRevision: 4,
    snapshotEpoch: 2,
  }));
  reply(h, h.frames[1], "queue_state", statePayload({
    items: [{ ...item("wq_stopped_2", "canceled", 8), lastError: "session_stopped" }],
    queueRevision: 4,
    snapshotEpoch: 2,
  }));
  const view = h.client.view("s1");
  assert.deepEqual(view.items.map(itemID), ["wq_1"], "canceled rows remain absent from actionable queue view");
  assert.equal(view.sessionStoppedCount, 2, "the real snapshot path retains session-stop status across pages");
});

/** Owns s1 with a served active target and one pending row. */
const armed = (h: Harness): void => {
  owned(h);
  h.client.refresh("s1");
  reply(h, h.frames[0], "queue_state", statePayload({
    items: [item("wq_1", "pending", 2)],
    activeTarget: "tok-1",
    queueRevision: 2,
  }));
  h.frames.length = 0;
};

const receipt = (h: Harness, clientOpId: unknown, outcome: string): boolean =>
  h.client.receive({
    type: "queue_receipt",
    payload: { sessionID: "s1", clientOpId, outcome, queueRevision: 3 },
  });

// Mutation: in applyReceipt settle an accepted active send like any other op.
test("an accepted inject stays open and hands its draft back when it expires", () => {
  const h = harness();
  armed(h);
  h.client.fold("s1", "inject", "late words", []);
  const opID = h.frames[0].payload.clientOpId;
  receipt(h, opID, "accepted");
  assert.equal(h.client.view("s1").pending, 1, "accepted is not final");
  assert.equal(h.client.view("s1").rejected.length, 0);
  h.frames.length = 0;
  receipt(h, opID, "missing");
  assert.equal(h.frames.length, 0, "an armed send is never replayed");
  receipt(h, opID, "expired");
  assert.equal(h.client.view("s1").pending, 0);
  assert.equal(h.client.view("s1").rejected[0].content, "late words");
});

// Mutation: in applyReceipt retain the draft of an uncertain outcome.
test("an uncertain inject hands nothing back: the server row stays visible", () => {
  const h = harness();
  armed(h);
  h.client.fold("s1", "inject", "maybe sent", []);
  const opID = h.frames[0].payload.clientOpId;
  receipt(h, opID, "accepted");
  receipt(h, opID, "uncertain");
  assert.equal(h.client.view("s1").pending, 0);
  assert.equal(h.client.view("s1").rejected.length, 0);
});

// Mutation: park an edit whose frame was not sent.
test("an unsent edit is not queued, so cancelling the editor cancels it", () => {
  const h = harness();
  owned(h, [item("wq_1", "pending", 4)]);
  h.setOnline(false);
  assert.equal(h.client.act("s1", { id: "wq_1", revision: 4 }, "edit", "typed"), false);
  assert.equal(h.client.view("s1").pending, 0);
  h.setOnline(true);
  h.frames.length = 0;
  h.client.connect();
  reply(h, h.frames[0], "queue_state", statePayload({}));
  assert.equal(h.frames.some(isEdit), false);
});

// Mutation: drop the draft from the edit op.
test("an edit answered by an error keeps its text", () => {
  const h = harness();
  owned(h, [item("wq_1", "pending", 4)]);
  h.client.act("s1", { id: "wq_1", revision: 4 }, "edit", "typed");
  h.client.receive({ type: "error", id: h.frames[0].id, error: "overloaded" });
  const view = h.client.view("s1");
  assert.equal(view.rejected[0].content, "typed");
  assert.equal(view.rejected[0].uncertain, true);
});

// Mutation: in applyReceipt record the refusal before looking the op up.
test("a receipt for an op no longer outstanding changes nothing", () => {
  const h = harness();
  owned(h);
  receipt(h, "wqop-gone", "conflict");
  assert.equal(h.client.view("s1").refusal, undefined);
  assert.equal(h.frames.length, 0);
});

// Mutation: keep every status registration in pollStatus.
test("a newer status poll replaces the older registration", () => {
  const h = harness();
  owned(h);
  h.client.enqueue("s1", "in flight", []);
  h.frames.length = 0;
  h.client.recoverOwned("s1");
  h.client.recoverOwned("s1");
  const polls = h.frames.filter(isStatus);
  assert.equal(polls.length, 2);
  assert.equal(h.client.receive({ type: "error", id: polls[0].id, error: "x" }), false);
  assert.equal(h.client.receive({ type: "error", id: polls[1].id, error: "x" }), true);
});

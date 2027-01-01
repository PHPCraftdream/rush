import assert from "node:assert/strict";
import { test } from "node:test";
import { QueueClient } from "./queueClient.ts";
import { isPermanentRefusal } from "./wire.ts";
import type { AttachmentDescriptor, QueueItem, QueueStatePayload, WireAttachment } from "./wire.ts";

interface Frame {
  type: string;
  payload: Record<string, unknown>;
  id: string;
}
const statePayload = (over: Partial<QueueStatePayload> = {}): QueueStatePayload => ({
  sessionID: "s",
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
const attachment: WireAttachment = { fileName: "a.txt", mimeType: "text/plain", data: "YQ==" };
const stored: AttachmentDescriptor = { fileName: "a.txt", mimeType: "text/plain", sha256: "x" };
const files = (count: number): WireAttachment[] => new Array<WireAttachment>(count).fill(attachment);
const row = (attachments: number): QueueItem => ({
  id: "row",
  clientOpId: "row-op",
  seq: 1,
  revision: 1,
  state: "pending",
  content: "queued",
  attachments: new Array<AttachmentDescriptor>(attachments).fill(stored),
});
const idOf = (item: QueueItem): string => item.id;
const isSnapshot = (frame: Frame): boolean => frame.type === "queue_snapshot";
const isEnqueue = (frame: Frame): boolean => frame.type === "queue_enqueue";
const notBlocked = (): boolean => false;
const ignoreChange = (): void => undefined;

/** A client that owns session "s", and the frames it sent since. */
const harness = (): { frames: Frame[]; client: QueueClient } => {
  const frames: Frame[] = [];
  const send = (type: string, payload: Record<string, unknown>, id: string): boolean => {
    frames.push({ type, payload, id });
    return true;
  };
  const client = new QueueClient(send, notBlocked, ignoreChange);
  client.select("s");
  client.receive({ type: "queue_state", id: frames[0].id, payload: statePayload() });
  frames.length = 0;
  return { frames, client };
};

// Breaking change: drop the snapshotRecent check from recoverOwned; the slow answer is then superseded.
test("the periodic recovery leaves a slow snapshot alone and its answer updates the view", (t) => {
  t.mock.timers.enable({ apis: ["Date"], now: 0 });
  const { frames, client } = harness();
  client.refresh("s");
  t.mock.timers.setTime(5_000);
  client.recoverOwned("s");
  assert.equal(frames.filter(isSnapshot).length, 1);
  t.mock.timers.setTime(6_000);
  client.receive({
    type: "queue_state",
    id: frames[0].id,
    payload: statePayload({ queueRevision: 2, items: [row(0)] }),
  });
  assert.deepEqual(client.view("s").items.map(idOf), ["row"]);
});

// Breaking change: never let SNAPSHOT_PATIENCE_MS run out; a lost answer then stops the updates.
test("a snapshot without an answer is asked for again", (t) => {
  t.mock.timers.enable({ apis: ["Date"], now: 0 });
  const { frames, client } = harness();
  client.refresh("s");
  t.mock.timers.setTime(14_999);
  client.recoverOwned("s");
  assert.equal(frames.filter(isSnapshot).length, 1);
  t.mock.timers.setTime(15_000);
  client.recoverOwned("s");
  assert.equal(frames.filter(isSnapshot).length, 2);
});

// Breaking change: drop the count check from enqueue.
test("the queue takes ten attachments and refuses eleven", () => {
  const { frames, client } = harness();
  assert.equal(client.enqueue("s", "ten", files(10)), true);
  assert.equal(client.enqueue("s", "eleven", files(11)), false);
  assert.equal(frames.filter(isEnqueue).length, 1);
});

// Breaking change: count only the new draft in fitsTogether.
test("a fold counts the attachments of the queued rows too", () => {
  const { frames, client } = harness();
  client.refresh("s");
  client.receive({
    type: "queue_state",
    id: frames[0].id,
    payload: statePayload({ queueRevision: 2, activeTarget: "turn", items: [row(10)] }),
  });
  frames.length = 0;
  assert.equal(client.fold("s", "inject", "one more", files(1)), false);
  assert.equal(frames.length, 0);
  assert.equal(client.fold("s", "inject", "text only", []), true);
});

// Breaking change: leave the entry in `rejected` in restoreDraft, or send it again.
test("a refused draft goes back to the composer once", () => {
  const { frames, client } = harness();
  client.enqueue("s", "kept", files(10));
  client.receive({
    type: "queue_receipt",
    payload: {
      sessionID: "s",
      clientOpId: frames[0].payload.clientOpId,
      outcome: "quota_limited",
      error: "attachment_cap",
      queueRevision: 2,
    },
  });
  const [draft] = client.view("s").rejected;
  assert.equal(isPermanentRefusal(draft.refusal), true);
  assert.equal(client.restoreDraft("s", draft.id), true);
  assert.equal(client.view("s").rejected.length, 0);
  assert.equal(client.takeRestoredDraft("s")?.content, "kept");
  assert.equal(client.takeRestoredDraft("s"), undefined);
  assert.equal(frames.filter(isEnqueue).length, 1);
});

// Breaking change: call every refusal permanent; an expired send could not be queued again.
test("only the attachment cap is a permanent refusal", () => {
  assert.equal(isPermanentRefusal({ error: "queue op refused: quota_limited (attachment_cap)" }), true);
  assert.equal(isPermanentRefusal({ error: "expired" }), false);
  assert.equal(isPermanentRefusal({ error: "pending_cap" }), false);
  assert.equal(isPermanentRefusal(undefined), false);
});

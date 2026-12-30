import { test, expect, Page } from "@playwright/test";
import { setupMockWS } from "./helpers";
import { sendMockWSMessage } from "./helpers";
import { waitForWSSend } from "./helpers";
import { makeSession } from "./helpers";
import { fulfillAuthOk } from "./helpers";
import { createQueueBackend, attachQueueV1Mock } from "./helpers";
import type { QueueBackend } from "./helpers";

// Regression coverage for review F4 (P1): a send landing while the /ws
// socket is down used to vanish silently — ws.send() no-opped and
// ChatInput cleared the composer anyway. Now the composer only clears when
// the frame was written or parked in the offline outbox, the strip above
// the input announces the outage, and parked frames flush in FIFO order
// on reconnect.

test.beforeEach(async ({ page }) => {
  await setupMockWS(page);
  await page.route("/auth/check", fulfillAuthOk);
});

/** Opens the app with the session injected and waits for an enabled composer. */
async function openSession(page: Page, id: string, title: string) {
  await page.goto("/");
  await sendMockWSMessage(page, {
    type: "sessions_list",
    payload: [makeSession({ ID: id, Title: title })],
  });
  await expect(page.getByText(title).first()).toBeVisible({ timeout: 5000 });
  await page.getByText(title).first().click();
  await expect(page.getByTestId("chat-input-textarea")).toBeEnabled({ timeout: 5000 });
}

/** Delivers an agent_busy frame for the session. */
async function setBusy(page: Page, sessionID: string, busy: boolean) {
  await sendMockWSMessage(page, {
    type: "agent_busy",
    payload: { SessionID: sessionID, Busy: busy },
  });
}

/** Browser-side: drops a file onto the composer drop area. */
function dropFileOnComposer({ name: fileName, contents: fileContents }: { name: string; contents: string }) {
  const dropArea = document.querySelector("div[class*='rounded-2xl'][class*='bg-base-overlay']");
  if (!dropArea) throw new Error("composer drop area not found");
  const file = new File([fileContents], fileName, { type: "image/png" });
  const dt = new DataTransfer();
  dt.items.add(file);
  dropArea.dispatchEvent(new DragEvent("drop", { dataTransfer: dt, bubbles: true }));
}

/** Drop a file onto the composer and wait for its badge. */
async function dropFile(page: Page, name: string, contents: string) {
  await page.evaluate(dropFileOnComposer, { name, contents });
  await expect(page.getByText(name).first()).toBeVisible({ timeout: 5000 });
}

/** Browser-side: closes the mock /ws socket via its real onclose path. */
function closeMockSocket() {
  const mock = ((window as unknown) as Record<string, unknown>)["__mockWS"] as { close: () => void } | null;
  if (!mock) throw new Error("mock WS not created yet");
  mock.close();
}

/**
 * Kill the /ws socket from the inside, exactly like a network blip: the
 * mock's close() runs the real onclose path, so the client drops the
 * socket, flips $connected off and schedules its normal ~1s reconnect.
 *
 * Resolve the composer work (typing, attachments, busy flags) BEFORE
 * calling this — server→client pushes are impossible while offline.
 */
async function goOffline(page: Page) {
  await page.evaluate(closeMockSocket);
  await expect(page.getByTestId("chat-input-offline-indicator")).toBeVisible({ timeout: 5000 });
}

/** Browser-side: the sent frames of the given type. */
function pickSentFrames(t: string) {
  const sent = (((window as unknown) as Record<string, unknown>)["__wsSent"] as Array<{
    type: string;
    payload?: unknown;
  }>) ?? [];
  return sent.filter((m) => m.type === t);
}

/** All frames of the given type the page has sent so far. */
async function framesOfType(page: Page, type: string) {
  return page.evaluate(pickSentFrames, type);
}

/** The payload of a frame, or an empty object. */
function payloadOf(msg: { payload?: unknown }): Record<string, unknown> {
  return (msg.payload ?? {}) as Record<string, unknown>;
}

/** The file name of an attachment. */
function fileNameOf(a: { fileName: string }) {
  return a.fileName;
}

// ── Idle send: held while offline, delivered on reconnect ──────────────────

test("idle send during a disconnect is held in the outbox and delivered on reconnect", async ({ page }) => {
  await openSession(page, "off-idle", "Offline Idle");
  await dropFile(page, "held.png", "hello");
  await page.getByTestId("chat-input-textarea").fill("held message");

  await goOffline(page);
  await page.getByTestId("chat-input-send-button").click();

  // The frame did NOT reach the wire while offline…
  expect(await framesOfType(page, "send_message")).toHaveLength(0);
  // …but the composer was still cleared honestly: the message is parked
  // and counted on the offline strip, not vanished.
  await expect(page.getByTestId("chat-input-textarea")).toHaveValue("");
  await expect(page.getByText("held.png")).toBeHidden();
  await expect(page.getByTestId("chat-input-offline-indicator")).toContainText("1 queued");

  // The ~1s auto-reconnect flushes the outbox with content + attachment.
  const msg = await waitForWSSend(page, "send_message", 15_000);
  expect(payloadOf(msg).content).toBe("held message");
  expect((payloadOf(msg).attachments as { fileName: string }[]).map(fileNameOf)).toEqual(["held.png"]);
  await expect(page.getByTestId("chat-input-offline-indicator")).toBeHidden({ timeout: 5000 });
});

// ── Fast-send: draft must survive a dead socket ────────────────────────────

test("fast-send during a disconnect keeps the draft instead of dropping it", async ({ page }) => {
  await openSession(page, "off-fast", "Offline Fast");
  await page.getByTestId("chat-input-textarea").fill("fast draft");

  await goOffline(page);
  await page.locator('button[title="Send with lightweight model"]').click();

  // Nothing sent, nothing cleared: the draft stays editable and reports why.
  await expect(page.getByTestId("chat-input-textarea")).toHaveValue("fast draft");
  await expect(
    page.getByText("Cannot quick-send while offline. Your draft is still here.", { exact: true }),
  ).toBeVisible();
  expect(await framesOfType(page, "send_message")).toHaveLength(0);

  // Even after the socket comes back the frame must not appear from nowhere.
  await expect(page.getByTestId("chat-input-offline-indicator")).toBeHidden({ timeout: 5000 });
  await page.waitForTimeout(300);
  expect(await framesOfType(page, "send_message")).toHaveLength(0);
  await expect(page.getByTestId("chat-input-textarea")).toHaveValue("fast draft");
});

// ── Interrupt: held while offline, delivered on reconnect ───────────────────

test("interrupt during a disconnect is held and delivered on reconnect", async ({ page }) => {
  await openSession(page, "off-int", "Offline Interrupt");
  await setBusy(page, "off-int", true);
  await page.getByTestId("chat-input-textarea").fill("interrupt me");

  await goOffline(page);
  await page.getByTestId("chat-input-interrupt-button").click();

  expect(await framesOfType(page, "interrupt_and_send")).toHaveLength(0);
  await expect(page.getByTestId("chat-input-textarea")).toHaveValue("");

  const msg = await waitForWSSend(page, "interrupt_and_send", 15_000);
  expect(payloadOf(msg).content).toBe("interrupt me");
});

/** The content field of a frame payload. */
function contentOf(m: { payload?: unknown }) {
  return payloadOf(m).content;
}

// ── FIFO order across multiple offline sends ────────────────────────────────

test("offline sends flush in FIFO order", async ({ page }) => {
  await openSession(page, "off-fifo", "Offline FIFO");

  await goOffline(page);
  await page.getByTestId("chat-input-textarea").fill("first offline");
  await page.getByTestId("chat-input-send-button").click();
  await page.getByTestId("chat-input-textarea").fill("second offline");
  await page.getByTestId("chat-input-send-button").click();

  await expect(page.getByTestId("chat-input-offline-indicator")).toContainText("2 queued");

  await waitForWSSend(page, "send_message", 15_000);
  const frames = await framesOfType(page, "send_message");
  expect(frames.map(contentOf)).toEqual(["first offline", "second offline"]);
});

// ── §5.4 v1 cutover: exactly-once and the legacy drain gate ──────────────
//
// Failing-first anchors for the §5.4 cutover, run against the opt-in
// Node-side queue mock (helpers/ws/queue-backend.ts). The file-level
// beforeEach already installed the base mock + auth route, so openV1 only
// attaches the queue backend -- no double setup. Every mutation oracle
// names a PRODUCTION TS line (the mock never runs Go). The mock's seams
// (dropNextReceipt, holdProbes, gates) are released in afterEach.

let queueBackend: QueueBackend | undefined;

test.afterEach(() => {
  queueBackend?.reset();
  queueBackend = undefined;
});

/**
 * Opens the app on a page wired to the shared queue backend and waits for
 * the negotiated empty snapshot (Queue · 0) unless probes are held.
 */
async function openV1(page: Page, backend: QueueBackend, id: string, title: string, negotiated = true) {
  await attachQueueV1Mock(page, backend);
  await page.goto("/");
  await sendMockWSMessage(page, {
    type: "sessions_list",
    payload: [makeSession({ ID: id, Title: title })],
  });
  await expect(page.getByText(title).first()).toBeVisible({ timeout: 5000 });
  await page.getByText(title).first().click();
  await expect(page.getByTestId("chat-input-textarea")).toBeEnabled({ timeout: 5000 });
  if (negotiated) {
    // The empty server drawer proves the probe was answered.
    await expect(page.getByText("Queue · 0")).toBeVisible({ timeout: 5000 });
  }
}

/**
 * Poll oracle for backend admission: the item count for one session.
 * Module-level so the polled closure isn't rebuilt per call.
 */
function backendItemCount(backend: QueueBackend, sessionID: string) {
  return () => backend.items(sessionID).length;
}

// Mutation: replay only the selected session's parked queue op after reconnect.
test("§5.4 reconnect recovers parked owned A after switching to B and admits once", async ({ page }) => {
  queueBackend = createQueueBackend();
  await page.clock.install({ time: new Date("2025-01-01T00:00:00.000Z") });
  await attachQueueV1Mock(page, queueBackend);
  await page.goto("/");
  await sendMockWSMessage(page, {
    type: "sessions_list",
    payload: [makeSession({ ID: "parked-A", Title: "Parked A" }), makeSession({ ID: "parked-B", Title: "Parked B" })],
  });
  await page.getByText("Parked A").first().click();
  await expect(page.getByText("Queue · 0")).toBeVisible({ timeout: 5_000 });
  await page.clock.pauseAt(new Date("2025-01-01T00:01:00.000Z"));
  await goOffline(page);
  await page.getByTestId("chat-input-textarea").fill("owned A parked once");
  await page.getByTestId("chat-input-send-button").click();
  await expect(page.getByTestId("chat-input-textarea")).toHaveValue("");
  await expect(page.getByTestId("chat-input-offline-indicator")).toContainText("1 queued");
  await page.getByText("Parked B").first().click();
  await page.clock.runFor(2_000);
  await expect(page.getByText("Parked B").first()).toBeVisible({ timeout: 5_000 });
  await expect(page.getByTestId("chat-input-offline-indicator")).toBeHidden({ timeout: 15_000 });
  await expect.poll(backendItemCount(queueBackend, "parked-A"), { timeout: 5_000 }).toBe(1);
  expect(queueBackend.items("parked-A")[0].content).toBe("owned A parked once");
  const sent = await framesOfType(page, "queue_enqueue");
  expect(sent).toHaveLength(1);
  expect(payloadOf(sent[0]).sessionID).toBe("parked-A");
});

// Mutation (one production TS line, must fail this test): in QueueClient
// connect() (web/src/state/queue/client/queueClient.ts) delete the queue_status
// send over the outstanding op ids -- the lost-ack op never settles and the
// drawer's pending marker never clears.
test("§5.4 reconnect after a lost ack settles the op once", async ({ page }) => {
  queueBackend = createQueueBackend();
  await openV1(page, queueBackend, "eo-1", "Exactly Once");

  // Deterministic seam: swallow the queue_receipt -- the server accepts but
  // the client never learns (the lost-ack window), so the op stays pending.
  queueBackend.dropNextReceipt = true;
  await page.getByTestId("chat-input-textarea").fill("ack never arrived");
  await page.getByTestId("chat-input-send-button").click();
  const first = await waitForWSSend(page, "queue_enqueue", 5_000);
  const opID = payloadOf(first).clientOpId;
  expect(typeof opID).toBe("string");

  // The op is admitted exactly once and its pending marker is visible.
  await expect
    .poll(backendItemCount(queueBackend, "eo-1"), { timeout: 5_000 })
    .toBe(1);
  await expect(page.getByTestId("queue-pending")).toBeVisible({ timeout: 5_000 });

  // Close the socket directly (no narrow offline-indicator window): the
  // outstanding op must settle by queue_status on reconnect, not by a
  // second enqueue.
  await page.evaluate(closeMockSocket);
  const st = await waitForWSSend(page, "queue_status", 15_000);
  expect(payloadOf(st).clientOpIds).toEqual([opID]);

  // Exactly-once: the stored receipt replays, the pending marker clears,
  // the drawer shows ONE row, and the op never went out a second time.
  await expect(page.getByTestId("queue-pending")).toBeHidden({ timeout: 5_000 });
  expect(await framesOfType(page, "queue_enqueue")).toHaveLength(1);
  expect(queueBackend.items("eo-1")).toHaveLength(1);
  await expect(page.getByText("Queue · 1")).toBeVisible({ timeout: 5_000 });
});

// Mutation (one production TS line, must fail this test): in web/src/state/
// queue/serverQueue.ts delete the blocked callback wiring
// "(sessionID) => hasTrackedLegacyWork(sessionID)" -- the client would cut
// over (and mutate the server queue) while legacy work is still pending.
test("§5.4 cutover is refused while legacy work is pending", async ({ page }) => {
  queueBackend = createQueueBackend();

  // Deterministic probe-gate seam: hold the first snapshot so the tab is
  // NOT negotiated yet -- the composer send below takes the legacy path.
  queueBackend.holdProbes = true;
  await openV1(page, queueBackend, "cut-drain", "Cut Drain", false);

  // Pending legacy work: a tab-local queued row on a busy session.
  await setBusy(page, "cut-drain", true);
  await page.getByTestId("chat-input-textarea").fill("legacy pending");
  await page.getByTestId("chat-input-send-button").click();
  await expect(page.getByText("Queue · 1")).toBeVisible();

  // Release the snapshot: the client negotiates and cutover becomes
  // possible -- but the tracked legacy row must block it.
  queueBackend.releaseProbes();
  await waitForWSSend(page, "queue_snapshot", 5_000);
  await expect(page.getByTestId("queue-blocked-banner")).toContainText(
    "Resolve queued/unconfirmed messages to switch",
    { timeout: 5_000 },
  );

  // While blocked the legacy idle flush is the ONLY drain: the turn ends,
  // the legacy row leaves as a plain send_message -- never a queue op.
  await setBusy(page, "cut-drain", false);
  const flushed = await waitForWSSend(page, "send_message", 5_000);
  expect(payloadOf(flushed).content).toBe("legacy pending");
  expect(await framesOfType(page, "queue_enqueue")).toHaveLength(0);
  expect(await framesOfType(page, "queue_send")).toHaveLength(0);

  // Confirm the legacy send: the tracked set empties and the cutover gate
  // opens (the banner clears with no parked/unconfirmed work left).
  await sendMockWSMessage(page, { type: "response", id: flushed.id, payload: { status: "queued" } });
  // The banner refreshes on the 5s blocked poll; allow two refresh periods.
  await expect(page.getByTestId("queue-blocked-banner")).toBeHidden({ timeout: 12_000 });
  // The legacy drain left nothing behind: the negotiated drawer settles at
  // the empty server queue.
  await expect(page.getByText("Queue · 0")).toBeVisible({ timeout: 12_000 });
  await expect
    .poll(backendItemCount(queueBackend, "cut-drain"), { timeout: 5_000 })
    .toBe(0);
});

// ── §5.4 the lost-ack window: no replay before the explicit status release ──
//
// On reconnect the client asks queue_status with reportMissing for every
// outstanding op and NOTHING replays until the status receipts answer: an
// accepted receipt settles the op (no replay ever), a missing one is the
// explicit release that replays it with its exact stored payload and op id.
// The holdStatuses seam keeps those receipts undelivered while the snapshot
// lands, proving the old snapshot-barrier replay is really gone.

type SentFrame = Awaited<ReturnType<typeof framesOfType>>[number];
const contentOfFrame = (frame: SentFrame): unknown => payloadOf(frame).content;
const isHeadFrame = (frame: SentFrame): boolean => payloadOf(frame).queueProtocol === undefined;
const headCount = async (page: Page): Promise<number> =>
  (await framesOfType(page, "queue_snapshot")).filter(isHeadFrame).length;
const headCountAfterTick = (page: Page) => async (): Promise<number> => {
  await page.clock.runFor(1_000);
  return headCount(page);
};
const contentOfItem = (item: { content: string }): string => item.content;
const backendContents = (backend: QueueBackend, sessionID: string) => (): string[] =>
  backend.items(sessionID).map(contentOfItem);

// Mutation: remove this.waiting.has(id) from Recovery.blocked and Y passes X's held-status barrier.
test("§5.4 offline Y waits for X's missing status before replaying", async ({ page }) => {
  queueBackend = createQueueBackend();
  await page.clock.install({ time: new Date("2025-01-01T00:00:00.000Z") });
  await openV1(page, queueBackend, "xy-1", "Offline XY");
  await page.clock.pauseAt(new Date("2025-01-01T00:01:00.000Z"));

  queueBackend.holdStatuses = true;
  queueBackend.dropNextMutation = true;
  await page.getByTestId("chat-input-textarea").fill("X");
  await page.getByTestId("chat-input-send-button").click();
  const originalX = await waitForWSSend(page, "queue_enqueue", 5_000);
  const xOpID = payloadOf(originalX).clientOpId as string;
  await expect(page.getByTestId("queue-pending")).toBeVisible();
  expect(queueBackend.items("xy-1")).toHaveLength(0);

  await goOffline(page);
  await page.getByTestId("chat-input-textarea").fill("Y");
  await page.getByTestId("chat-input-send-button").click();
  await expect(page.getByTestId("chat-input-offline-indicator")).toContainText("1 queued");
  expect((await framesOfType(page, "queue_enqueue")).map(contentOfFrame)).toEqual(["X"]);

  await page.clock.runFor(2_000);
  const status = await waitForWSSend(page, "queue_status", 5_000);
  expect(payloadOf(status).clientOpIds).toEqual([xOpID]);
  // Only a session negotiated on this connection asks for a head without
  // queueProtocol, so a new one proves that the reconnect snapshot was applied.
  const headsBefore = await headCount(page);
  await expect
    .poll(headCountAfterTick(page), { timeout: 10_000 })
    .toBeGreaterThan(headsBefore);
  await expect(page.getByTestId("queue-pending")).toBeVisible();
  expect((await framesOfType(page, "queue_enqueue")).map(contentOfFrame)).toEqual(["X"]);

  queueBackend.releaseStatuses();
  await expect.poll(backendContents(queueBackend, "xy-1")).toEqual(["X", "Y"]);
  await expect(page.getByTestId("queue-pending")).toBeHidden({ timeout: 5_000 });
  const enqueues = await framesOfType(page, "queue_enqueue");
  expect(enqueues.map(contentOfFrame)).toEqual(["X", "X", "Y"]);
  expect(payloadOf(enqueues[1]).clientOpId).toBe(xOpID);
  expect(backendContents(queueBackend, "xy-1")()).toEqual(["X", "Y"]);
});

// Mutation (one production TS line, must fail this test): in QueueClient's
// onState probe branch (web/src/state/queue/client/queueClient.ts) replay the
// session's still-outstanding sent ops right after the handshake (restoring
// the removed snapshot-barrier replay) -- the op would go out a second time
// before the held status settles it.
test("§5.4 a lost-ack op does not replay while its status reply is held, then settles once", async ({ page }) => {
  queueBackend = createQueueBackend();
  await openV1(page, queueBackend, "la-1", "Lost Ack Hold");

  // Hold statuses BEFORE sending: a periodic status recovery must never
  // settle this op mid-test.
  queueBackend.holdStatuses = true;
  // The server accepts but the client never learns (the lost-ack window).
  queueBackend.dropNextReceipt = true;
  await page.getByTestId("chat-input-textarea").fill("accepted, ack lost");
  await page.getByTestId("chat-input-send-button").click();
  await waitForWSSend(page, "queue_enqueue", 5_000);
  await expect
    .poll(backendItemCount(queueBackend, "la-1"), { timeout: 5_000 })
    .toBe(1);

  // Take the socket down: the reconnect's status receipts stay held.
  await page.evaluate(closeMockSocket);
  const status = await waitForWSSend(page, "queue_status", 15_000);
  expect(payloadOf(status).reportMissing).toBe(true);

  // The snapshot lands (the drawer renders) while the status is still held:
  // the outstanding op must NOT replay on the handshake or the snapshot.
  await expect(page.getByText("Queue · 1")).toBeVisible({ timeout: 5_000 });
  await expect(page.getByTestId("queue-pending")).toBeVisible();
  expect(await framesOfType(page, "queue_enqueue")).toHaveLength(1);

  // Explicit release: the stored accepted receipt settles the op once.
  queueBackend.releaseStatuses();
  await expect(page.getByTestId("queue-pending")).toBeHidden({ timeout: 5_000 });
  await expect(page.getByText("Queue · 1")).toBeVisible({ timeout: 5_000 });
  expect(await framesOfType(page, "queue_enqueue")).toHaveLength(1);
  expect(queueBackend.items("la-1")).toHaveLength(1);
});

// Mutation (one production TS line, must fail this test): in QueueClient's
// connect() (web/src/state/queue/client/queueClient.ts) drop the `reportMissing:
// true` flag from the queue_status payload -- the server stays silent about
// an op it never saw and that op is never released for replay.
test("§5.4 an op the server never saw replays only when its status reports missing", async ({ page }) => {
  queueBackend = createQueueBackend();
  await openV1(page, queueBackend, "miss-1", "Missing Release");

  // The frame is written but the server never receives it: the op is
  // outstanding client-side and unknown server-side. Statuses are held
  // BEFORE sending so no periodic recovery can settle this op mid-test.
  queueBackend.holdStatuses = true;
  queueBackend.dropNextMutation = true;
  await page.getByTestId("chat-input-textarea").fill("never arrived");
  await page.getByTestId("chat-input-send-button").click();
  const first = await waitForWSSend(page, "queue_enqueue", 5_000);
  const opID = payloadOf(first).clientOpId as string;
  await expect
    .poll(backendItemCount(queueBackend, "miss-1"), { timeout: 5_000 })
    .toBe(0);

  // Reconnect with the status replies still held: the snapshot lands, no
  // replay.
  await page.evaluate(closeMockSocket);
  await waitForWSSend(page, "queue_status", 15_000);
  await expect(page.getByText("Queue · 0")).toBeVisible({ timeout: 5_000 });
  await expect(page.getByTestId("queue-pending")).toBeVisible();
  expect(await framesOfType(page, "queue_enqueue")).toHaveLength(1);

  // Explicit release: the missing receipt is the replay's release, and the
  // replay carries the SAME op id (the receipt spine settles it).
  queueBackend.releaseStatuses();
  await expect(page.getByText("Queue · 1")).toBeVisible({ timeout: 5_000 });
  await expect(page.getByTestId("queue-pending")).toBeHidden({ timeout: 5_000 });
  const enqueues = await framesOfType(page, "queue_enqueue");
  expect(enqueues).toHaveLength(2);
  expect(payloadOf(enqueues[1]).clientOpId).toBe(opID);
  expect(queueBackend.items("miss-1")).toHaveLength(1);
});

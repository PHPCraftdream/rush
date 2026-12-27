import { test, expect, Page, Dialog } from "@playwright/test";
import { setupMockWS } from "./helpers";
import { sendMockWSMessage } from "./helpers";
import { waitForWSSend } from "./helpers";
import { makeSession } from "./helpers";
import { fulfillAuthOk } from "./helpers";
import { createQueueBackend, attachQueueV1Mock } from "./helpers";
import type { QueueBackend, QueueBackendItem } from "./helpers";

// Coverage for task #1057: per-queued-message "Send now" (inject_message,
// merges into the running turn), "Interrupt & send" (interrupt_and_send,
// cancels the turn and starts a new one), and -- once the session is idle --
// a plain "Send" (send_message).
//
// The core contract under test: QueueCarburetor.take
// (web/src/state/transcript/QueueCarburetor.ts) removes
// the item from $messageQueue SYNCHRONOUSLY, before the wsRequest round-trip
// starts -- so the item can never be picked up a second time by the
// agent_busy=false flush (flushQueuedMessagesOnIdle in
// web/src/actions/queue/flushQueuedMessagesOnIdle.ts, driven from web/src/app/useWS.ts), no matter how the
// two race. A failed send restores the item to its original queue position
// with a visible error.
//
// Review follow-up (same task): a DEFINITE failure (server error reply, or
// the frame never leaving the browser) restores the item with that error, as
// above. An AMBIGUOUS one -- a client-side timeout, or a disconnect after
// the frame was written -- means the server may have already acted on it,
// so the restored error says so instead of "failed" (WSRequestError in
// web/src/backend/ws/requests/WSRequestError.ts). interrupt_and_send's client timeout (40s) is kept above the
// server's own 30s bound so a merely-slow success is never misread as a
// timeout.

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

/**
 * Queues one message the way a busy composer does: fill + click the
 * "Queue" send button (agentBusy makes send() call enqueueMessage instead
 * of sending immediately -- see ChatInput.tsx's send()).
 */
async function queueMessage(page: Page, text: string) {
  await page.getByTestId("chat-input-textarea").fill(text);
  await page.getByTestId("chat-input-send-button").click();
  await expect(page.getByTestId("chat-input-textarea")).toHaveValue("");
}

/** The payload of a frame, or an empty object. */
function payloadOf(msg: { payload?: unknown }): Record<string, unknown> {
  return (msg.payload ?? {}) as Record<string, unknown>;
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

// ── Visibility: buttons only show while the session is busy ────────────────

const readPageTime = () => Date.now();

const TAB_ONLY_WARNING =
  "Queued messages live only in this tab and are lost if you reload or close it.";

test("send-now / interrupt-and-send buttons only show while the session is busy", async ({ page }) => {
  await openSession(page, "vis-1", "Visibility Session");
  await setBusy(page, "vis-1", true);
  await queueMessage(page, "queued while busy");
  await expect(page.getByTestId("queued-message-send-now")).toBeVisible();
  await expect(page.getByTestId("queued-message-interrupt-send")).toBeVisible();

  // Busy flipping false drains the queue via the normal flush -- the whole
  // row (and with it the buttons) disappears.
  await setBusy(page, "vis-1", false);
  await waitForWSSend(page, "send_message");
  await expect(page.getByTestId("queued-message-send-now")).toBeHidden();
  await expect(page.getByTestId("queued-message-interrupt-send")).toBeHidden();
});

// Mutation (one production TS line, must fail this test): in QueueClient's
// queue_state handler (web/src/state/queue/client/queueClient.ts) delete the
// snapshot items assignment (`state.items = ...`) -- after a reload the
// drawer would come back empty instead of rendering the server's rows.
test("§5.4 reloading the tab restores its queued row from the server snapshot", async ({ page }) => {
  queueBackend = createQueueBackend();
  await openV1(page, queueBackend, "rel-v1", "Reload V1");
  await setBusy(page, "rel-v1", true);
  await queueMessage(page, "survives reload");
  await waitForWSSend(page, "queue_enqueue", 5_000);
  const row = page.locator("[data-revision]");
  await expect(row).toContainText("survives reload", { timeout: 5_000 });
  const revisionBefore = await row.getAttribute("data-revision");

  await page.reload();
  // No openV1 here (its exposeFunction would throw on the reloaded document):
  // the init scripts from the first attach survive the reload, so just
  // reselect the session.
  await sendMockWSMessage(page, {
    type: "sessions_list",
    payload: [makeSession({ ID: "rel-v1", Title: "Reload V1" })],
  });
  await expect(page.getByText("Reload V1").first()).toBeVisible({ timeout: 5000 });
  await page.getByText("Reload V1").first().click();

  // The SAME row comes back from the queue_state snapshot, revision intact,
  // and nothing was enqueued a second time by the reload.
  await expect(page.locator("[data-revision]")).toContainText("survives reload", { timeout: 5_000 });
  await expect(page.locator("[data-revision]")).toHaveAttribute(
    "data-revision",
    String(revisionBefore),
  );
  expect(await framesOfType(page, "queue_enqueue")).toHaveLength(0);
});

// Mutation (one production TS line, must fail this test): in QueueClient's
// queue_state handler (web/src/state/queue/client/queueClient.ts) delete the
// snapshot items assignment (`state.items = ...`) -- tab B would never
// learn about tab A's enqueue and its drawer would stay empty.
test("§5.4 two tabs share one server queue", async ({ page }) => {
  queueBackend = createQueueBackend();
  const tabA = page;
  const tabB = await page.context().newPage();
  // beforeEach only wires the default page; a newPage needs its own mock.
  await setupMockWS(tabB);
  await tabB.route("/auth/check", fulfillAuthOk);
  await openV1(tabA, queueBackend, "share-v1", "Shared Queue");
  await openV1(tabB, queueBackend, "share-v1", "Shared Queue");
  // Both empty before anything is sent.
  await expect(tabA.getByText("Queue · 0")).toBeVisible();
  await expect(tabB.getByText("Queue · 0")).toBeVisible();

  await setBusy(tabA, "share-v1", true);
  await queueMessage(tabA, "from tab A");
  await waitForWSSend(tabA, "queue_enqueue", 5_000);

  const rowA = tabA.locator("[data-revision]");
  await expect(rowA).toContainText("from tab A", { timeout: 5_000 });
  // B learns via the hint-triggered re-snapshot: same text, same revision.
  const rowB = tabB.locator("[data-revision]");
  await expect(rowB).toContainText("from tab A", { timeout: 5_000 });
  await expect(rowB).toHaveAttribute(
    "data-revision",
    String(await rowA.getAttribute("data-revision")),
  );
});

// A message restored by a FAILED send-now can land back in the queue after
// the session already went idle -- e.g. the turn legitimately ended right
// before the error reply arrived. Inject/interrupt must stay hidden for it
// (they only make sense against a running turn), but it must NOT be
// stranded: a plain "Send" (send_message) takes over so it isn't stuck
// until some unrelated future turn happens to flush it (task #1057 review).
test("a message restored after the session already went " +
  "idle gets a plain Send instead of being stranded", async ({ page }) => {
  await openSession(page, "vis-2", "Race Visibility Session");
  await setBusy(page, "vis-2", true);
  await queueMessage(page, "a");
  await queueMessage(page, "b");

  await page.getByTestId("queued-message-send-now").nth(0).click();
  const cmd = await waitForWSSend(page, "inject_message");
  expect(payloadOf(cmd).content).toBe("a");

  // The turn ends (and "b", the only thing still queued, is flushed) before
  // the reply to "a"'s send-now attempt comes back.
  await setBusy(page, "vis-2", false);
  await waitForWSSend(page, "send_message");

  await sendMockWSMessage(page, { type: "error", id: cmd.id, error: "turn already ended" });

  await expect(page.getByText("Queue · 1")).toBeVisible();
  await expect(page.getByTestId("queued-message-error")).toBeVisible();
  await expect(page.getByTestId("queued-message-send-now")).toBeHidden();
  await expect(page.getByTestId("queued-message-interrupt-send")).toBeHidden();
  await expect(page.getByTestId("queued-message-send")).toBeVisible();

  // The idle Send button fires send_message once and removes the item --
  // it is not auto-resent, and inject/interrupt are never used for it.
  await page.getByTestId("queued-message-send").click();
  const flushed = await waitForWSSend(page, "send_message");
  expect(payloadOf(flushed).content).toBe("a");
  await expect(page.getByText("Queue ·")).toBeHidden();
  expect(await framesOfType(page, "send_message")).toHaveLength(2); // "b"'s flush + this one
  expect(await framesOfType(page, "interrupt_and_send")).toHaveLength(0);
});

// ── Send now: inject_message, atomic removal, no double-send on flush ──────

test("send now sends via inject_message, removes only " +
  "that item, and it never goes out again on flush", async ({ page }) => {
  await openSession(page, "now-1", "Send Now Session");
  await setBusy(page, "now-1", true);
  await queueMessage(page, "first message");
  await queueMessage(page, "second message");
  await expect(page.getByText("Queue · 2")).toBeVisible();

  await page.getByTestId("queued-message-send-now").first().click();

  const cmd = await waitForWSSend(page, "inject_message");
  expect(payloadOf(cmd).sessionID).toBe("now-1");
  expect(payloadOf(cmd).content).toBe("first message");

  // Removed the instant it was claimed -- before any reply arrived.
  await expect(page.getByText("Queue · 1")).toBeVisible();
  await expect(page.getByText("first message")).toBeHidden();
  await expect(page.getByText("second message")).toBeVisible();

  await sendMockWSMessage(page, { type: "response", id: cmd.id, payload: { status: "injected" } });

  // The turn is still running (inject doesn't end it); the remaining item
  // stays queued until the turn actually finishes.
  await expect(page.getByText("Queue · 1")).toBeVisible();

  await setBusy(page, "now-1", false);
  const flushed = await waitForWSSend(page, "send_message");
  // Only the still-queued message goes out -- "first message" must never
  // reappear on this or any later frame.
  expect(payloadOf(flushed).content).toBe("second message");
  expect(await framesOfType(page, "inject_message")).toHaveLength(1);
});

// ── Interrupt & send: interrupt_and_send, same atomicity contract ──────────

test("interrupt & send sends via interrupt_and_send and removes only that item", async ({ page }) => {
  await openSession(page, "int-1", "Interrupt Session");
  await setBusy(page, "int-1", true);
  await queueMessage(page, "alpha");
  await queueMessage(page, "beta");
  await expect(page.getByText("Queue · 2")).toBeVisible();

  // Act on the SECOND item -- proves order/position addressing, not just
  // "the first one in the DOM".
  await page.getByTestId("queued-message-interrupt-send").nth(1).click();

  const cmd = await waitForWSSend(page, "interrupt_and_send");
  expect(payloadOf(cmd).content).toBe("beta");

  await expect(page.getByText("Queue · 1")).toBeVisible();
  await expect(page.getByText("alpha")).toBeVisible();
  await expect(page.getByText("beta")).toBeHidden();

  await sendMockWSMessage(page, { type: "response", id: cmd.id, payload: { status: "queued" } });
  await expect(page.getByText("Queue · 1")).toBeVisible();

  await setBusy(page, "int-1", false);
  const flushed = await waitForWSSend(page, "send_message");
  expect(payloadOf(flushed).content).toBe("alpha");
  expect(await framesOfType(page, "interrupt_and_send")).toHaveLength(1);
});

// ── Failure: the message returns to its original position with an error ───

test("a failed send-now restores the message to its original queue position with a visible error", async ({ page }) => {
  await openSession(page, "fail-1", "Failure Session");
  await setBusy(page, "fail-1", true);
  await queueMessage(page, "one");
  await queueMessage(page, "two");
  await queueMessage(page, "three");

  // Act on the middle item.
  await page.getByTestId("queued-message-send-now").nth(1).click();
  const cmd = await waitForWSSend(page, "inject_message");
  expect(payloadOf(cmd).content).toBe("two");
  await expect(page.getByText("Queue · 2")).toBeVisible();

  await sendMockWSMessage(page, { type: "error", id: cmd.id, error: "session busy elsewhere" });

  // Restored, error visible, and back at its ORIGINAL index (between "one"
  // and "three"), not appended at the end.
  await expect(page.getByText("Queue · 3")).toBeVisible();
  await expect(page.getByTestId("queued-message-error")).toContainText("session busy elsewhere");
  await expect(page.getByText(TAB_ONLY_WARNING, { exact: true })).toBeVisible();
  const bubbles = page.locator(".group\\/qi");
  await expect(bubbles).toHaveCount(3);
  await expect(bubbles.nth(0)).toContainText("one");
  await expect(bubbles.nth(1)).toContainText("two");
  await expect(bubbles.nth(2)).toContainText("three");

  // Nothing was double-sent: exactly one inject_message frame went out for
  // the failed attempt. The restored message is NOT a normal queued message
  // again: the busy=false flush carries only the clean items (a failed item
  // may already have been acted on, so auto-resending it risks a duplicate;
  // see drainSendableQueue in web/src/backend/queue/drainSendableQueue.ts).
  expect(await framesOfType(page, "inject_message")).toHaveLength(1);
  await setBusy(page, "fail-1", false);
  const flushed = await waitForWSSend(page, "send_message");
  expect(payloadOf(flushed).content).toBe("one\n\nthree");

  // "two" is retained, not lost: still queued with its error, and only an
  // explicit user action (the idle plain Send) sends it, exactly once.
  await expect(page.getByText("Queue · 1")).toBeVisible();
  await expect(page.getByTestId("queued-message-error")).toContainText("session busy elsewhere");
  await expect(bubbles).toHaveCount(1);
  await expect(bubbles.first()).toContainText("two");
  expect(await framesOfType(page, "send_message")).toHaveLength(1);
  await page.getByTestId("queued-message-send").click();
  await expect(page.getByText("Queue ·")).toBeHidden();
  const retried = await framesOfType(page, "send_message");
  expect(retried).toHaveLength(2);
  expect(payloadOf(retried[1]).content).toBe("two");
});

/** Browser-side: closes the mock /ws socket via its real onclose path. */
function closeMockSocket() {
  const mock = ((window as unknown) as Record<string, unknown>)["__mockWS"] as { close: () => void } | null;
  if (!mock) throw new Error("mock WS not created yet");
  mock.close();
}

test("the queue warns while offline and flushes once when the agent goes idle after reconnect", async ({ page }) => {
  await page.clock.install();
  await openSession(page, "banner-1", "Queue Banner Session");
  await setBusy(page, "banner-1", true);
  await queueMessage(page, "held until idle");

  const warning = page.getByText(TAB_ONLY_WARNING, { exact: true });
  await expect(page.getByText("Queue · 1")).toBeVisible();
  await expect(warning).toBeHidden();

  const now = await page.evaluate(readPageTime);
  await page.clock.pauseAt(new Date(now + 1000));
  await page.evaluate(closeMockSocket);
  await page.clock.runFor(50);
  await expect(warning).toBeVisible();
  expect(await framesOfType(page, "send_message")).toHaveLength(0);

  await page.clock.resume();
  await expect(warning).toBeHidden();
  await expect(page.getByText("Queue · 1")).toBeVisible();
  expect(await framesOfType(page, "send_message")).toHaveLength(0);

  await setBusy(page, "banner-1", false);
  const flushed = await waitForWSSend(page, "send_message");
  expect(payloadOf(flushed).content).toBe("held until idle");
  await expect(page.getByText("Queue · 1")).toBeHidden();
  expect(await framesOfType(page, "send_message")).toHaveLength(1);
});

// ── An already-dead socket fails immediately and restores the message ──────

test("send now with an already-dead socket fails fast and restores the message", async ({ page }) => {
  await openSession(page, "dead-1", "Dead Socket Session");
  await setBusy(page, "dead-1", true);
  await queueMessage(page, "only message");

  await page.evaluate(closeMockSocket);

  await page.getByTestId("queued-message-send-now").click();

  await expect(page.getByTestId("queued-message-error")).toContainText("Not connected", { timeout: 3000 });
  await expect(page.getByText("Queue · 1")).toBeVisible();
  expect(await framesOfType(page, "inject_message")).toHaveLength(0);
});

// ── Ambiguous timeout: the server may have delivered it anyway ─────────────
//
// interrupt_and_send's own server-side work is bounded at 30s
// (handleInterruptAndSend's context.WithTimeout, review task #1057): a slow
// but successful interrupt (e.g. cancelling a turn stuck in a tool) can take
// up to that long. The client's wait must sit ABOVE 30s -- and when it DOES
// give up, that must read as "unclear, don't just resend" rather than
// "failed", because the server may deliver the message anyway right after
// the client stops waiting. page.clock lets the test jump the wait forward
// instantly instead of sleeping 40 real seconds.

test("interrupt & send timeout restores the message as ambiguous, not a definite failure", async ({ page }) => {
  await setupMockWS(page);
  await page.route("/auth/check", fulfillAuthOk);
  // Installed before navigation so the mock socket's own connect timer still
  // fires on schedule; time only jumps when fastForward is called below.
  await page.clock.install();
  await openSession(page, "timeout-1", "Timeout Session");
  await setBusy(page, "timeout-1", true);
  await queueMessage(page, "slow interrupt");

  await page.getByTestId("queued-message-interrupt-send").click();
  await waitForWSSend(page, "interrupt_and_send");

  // Past the client's timeout (above the server's own 30s bound) with no
  // reply -- wsRequest's timer fires.
  await page.clock.fastForward(41_000);

  await expect(page.getByTestId("queued-message-error")).toBeVisible({ timeout: 3000 });
  await expect(page.getByTestId("queued-message-error")).toContainText("already be sent");
  await expect(page.getByTestId("queued-message-error")).not.toContainText("Timed out");
  await expect(page.getByText("Queue · 1")).toBeVisible();

  // Not auto-resent: exactly one interrupt_and_send frame went out.
  expect(await framesOfType(page, "interrupt_and_send")).toHaveLength(1);
});

test("send now timeout restores the message as ambiguous, not a definite failure", async ({ page }) => {
  await setupMockWS(page);
  await page.route("/auth/check", fulfillAuthOk);
  await page.clock.install();
  await openSession(page, "timeout-2", "Inject Timeout Session");
  await setBusy(page, "timeout-2", true);
  await queueMessage(page, "slow inject");

  await page.getByTestId("queued-message-send-now").click();
  await waitForWSSend(page, "inject_message");

  // Past inject_message's own (shorter, no server-side bound) client timeout.
  await page.clock.fastForward(16_000);

  await expect(page.getByTestId("queued-message-error")).toBeVisible({ timeout: 3000 });
  await expect(page.getByTestId("queued-message-error")).toContainText("already be sent");
  await expect(page.getByText("Queue · 1")).toBeVisible();
  expect(await framesOfType(page, "inject_message")).toHaveLength(1);
});

// ── §5.4 v1 cutover: server-owned queue via the opt-in queue mock ───────────
//
// These specs are the failing-first anchors for the §5.4 UI cutover: they
// run against the opt-in Node-side mock backend (helpers/ws/queue-backend.ts)
// whose wire shapes mirror internal/serve/server/ws/wsapi/queue.go. The
// file-level beforeEach already installed the base mock + auth route, so
// openV1 only attaches the queue backend — no double setup. Every mutation
// oracle names a PRODUCTION TS line (the mock never runs Go).
//
// The mock's deterministic seams (gates.wired, dropNextReceipt, holdProbes,
// revision bumps) are released in afterEach via backend.reset().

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
    // The empty server drawer proves the probe was answered: mutations
    // negotiated, drawer rendered from queue_state.
    await expect(page.getByText("Queue · 0")).toBeVisible({ timeout: 5000 });
  }
}

// Mutation (one production TS line, must fail this test): in ServerQueueItem
// save() (web/src/ui/chat/Chat/queue/ServerQueueItem.tsx) pass the item's
// CURRENT props revision instead of the revision captured at startEdit -- the
// stale edit would apply silently instead of answering typed conflict.
test("§5.4 a stale edit answers typed conflict", async ({ page }) => {
  queueBackend = createQueueBackend();
  const tabA = page;
  const tabB = await page.context().newPage();
  // beforeEach only wires the default page; a newPage needs its own mock.
  await setupMockWS(tabB);
  await tabB.route("/auth/check", fulfillAuthOk);
  await openV1(tabA, queueBackend, "cut-cas", "Cut CAS");
  await openV1(tabB, queueBackend, "cut-cas", "Cut CAS");
  await queueMessage(tabA, "original text");
  await waitForWSSend(tabA, "queue_enqueue", 5_000);

  // Both tabs converge on the same single row (A by its own receipt, B via
  // the hint re-snapshot).
  await expect(tabA.getByText("Queue · 1")).toBeVisible({ timeout: 5_000 });
  await waitForWSSend(tabB, "queue_snapshot", 5_000);
  await expect(tabB.getByText("Queue · 1")).toBeVisible({ timeout: 5_000 });

  // Tab B opens the editor: it captures the item's opening revision (R1).
  const rowB = tabB.locator("[data-revision]");
  await rowB.getByTitle("Edit queued message").click();
  await expect(rowB.getByRole("button", { name: "Save" })).toBeVisible();
  // Captured BEFORE A edits, so the poll below cannot pass vacuously.
  const revisionBefore = await rowB.getAttribute("data-revision");

  // Tab A edits the row to new text UNDER B's open editor: accepted CAS at
  // the same revision B captured, so B's draft is now stale.
  const rowA = tabA.locator("[data-revision]");
  await rowA.getByTitle("Edit queued message").click();
  await rowA.getByRole("textbox").fill("edited by A");
  await rowA.getByRole("button", { name: "Save" }).click();
  await waitForWSSend(tabA, "queue_edit", 5_000);

  // Wait until B's snapshot refresh (the hint fired by A's accepted edit)
  // has landed: B is editing, so it cannot SHOW A's text -- instead wait
  // for the row's data-revision to move to the post-edit revision.
  await waitForWSSend(tabB, "queue_snapshot", 5_000);
  await expect
    .poll(() => rowB.getAttribute("data-revision"), { timeout: 5_000 })
    .not.toBe(revisionBefore);

  // B submits its different draft against the captured (now stale) revision.
  await rowB.getByRole("textbox").fill("edited by B");
  await rowB.getByRole("button", { name: "Save" }).click();
  const staleEdit = await waitForWSSend(tabB, "queue_edit", 5_000);
  expect(Number(payloadOf(staleEdit).expectRevision)).toBeLessThan(
    queueBackend.items("cut-cas")[0].revision,
  );

  // The typed conflict surfaces on B's composer refusal row (a mutation
  // receipt lands in serverView.refusal, not serverView.error), and A's
  // edit -- never B's stale draft -- is what the server retains.
  await expect(tabB.getByTestId("queue-view-refusal")).toContainText("conflict", { timeout: 5_000 });
  expect(queueBackend.items("cut-cas")[0].content).toBe("edited by A");
});

/** The content field of a queue item. */
function itemContent(i: QueueBackendItem) {
  return i.content;
}

/** Poll oracle: pipe-joined item contents for one session (module-level). */
function joinedContents(backend: QueueBackend, sessionID: string) {
  return () => backend.items(sessionID).map(itemContent).join("|");
}

/** Poll oracle: state of one item by id (module-level; "" when absent). */
function itemState(backend: QueueBackend, sessionID: string, itemID: string) {
  return () => backend.items(sessionID).find((i) => i.id === itemID)?.state ?? "";
}

/** Poll oracle: count of canceled history rows for one session (module-level). */
function canceledCount(backend: QueueBackend, sessionID: string) {
  return () => backend.history(sessionID).filter(isCanceled).length;
}

/** Item state predicates (module-level so inline callbacks stay hoistable). */
function isCanceled(i: QueueBackendItem) {
  return i.state === "canceled";
}

/** Whether the item is in the failed state. */
function isFailed(i: QueueBackendItem) {
  return i.state === "failed";
}

/** Whether the item is in the uncertain state. */
function isUncertain(i: QueueBackendItem) {
  return i.state === "uncertain";
}

/** Whether the item is in the pending state. */
function isPending(i: QueueBackendItem) {
  return i.state === "pending";
}

/** Accepts one browser dialog (the uncertain-retry confirm). */
function acceptDialog(d: Dialog) {
  void d.accept();
}

/** Declines a native dialog. */
function dismissDialog(d: Dialog) {
  void d.dismiss();
}

// ── §5.4 active controls, canceled rows, retry and uncertainty ───────────
//
// Browser coverage for the server-owned drawer's per-row controls, run
// against the extended queue mock: inject/interrupt need the served
// activeTarget token, removed rows survive as canceled items that
// snapshots.ts filters out of the drawer, folds fold their refs and the
// draft into one aggregate, failed/uncertain rows retry by adding a fresh
// pending row beside the kept source, and an accepted inject whose intent
// later expires is release-restored.

/**
 * Queues one row and returns its backend id; the composer's busy Queue
 * button is the only admission path while the session is busy.
 */
async function queueRow(page: Page, backend: QueueBackend, sessionID: string, text: string) {
  await queueMessage(page, text);
  await waitForWSSend(page, "queue_enqueue", 5_000);
  await expect
    .poll(() => backend.items(sessionID).find((i) => i.content === text), { timeout: 5_000 })
    .toBeDefined();
  return backend.items(sessionID).find((i) => i.content === text) as QueueBackendItem;
}

// Mutation (one production TS line, must fail this test): in ServerQueueItem
// renderSendActions (web/src/ui/chat/Chat/queue/ServerQueueItem.tsx) replace
// the `view.activeTarget` emptiness check with `true` -- idle rows would
// render inject/interrupt controls the client itself refuses to send.
test("§5.4 row active controls follow the served activeTarget token", async ({ page }) => {
  queueBackend = createQueueBackend();
  await openV1(page, queueBackend, "act-1", "Active Controls");
  await setBusy(page, "act-1", true);
  await queueRow(page, queueBackend, "act-1", "active row");

  // No served token (busy mid-flight): no send control at all -- an idle send
  // would race the running turn and there is nothing to inject against.
  const row = page.locator("[data-revision]");
  await expect(row).toContainText("active row", { timeout: 5_000 });
  await expect(page.getByTestId("queued-message-send-now")).toBeHidden();
  await expect(page.getByTestId("queued-message-interrupt-send")).toBeHidden();
  await expect(page.getByTestId("queued-message-send")).toBeHidden();

  // The token is served: inject/interrupt appear on the row.
  queueBackend.setActiveTarget("act-1", "tok-act-1");
  await expect(page.getByTestId("queued-message-send-now")).toBeVisible({ timeout: 5_000 });
  await expect(page.getByTestId("queued-message-interrupt-send")).toBeVisible();
  await expect(page.getByTestId("queued-message-send")).toBeHidden();

  // The turn ends (honest absence, no guessing): the controls disappear again.
  queueBackend.setActiveTarget("act-1", "");
  await expect(page.getByTestId("queued-message-send-now")).toBeHidden({ timeout: 5_000 });
  await expect(page.getByTestId("queued-message-interrupt-send")).toBeHidden({ timeout: 5_000 });
});

// Mutation (one production TS line, must fail this test): in ChatInput's
// render (web/src/ui/chat/ChatInput/composer/ChatInput.tsx) pass
// `foldDisabled={false}` -- the composer Interrupt/Inject buttons would stay
// enabled for a busy server-owned session without a served token and the
// fold handler would silently keep the draft.
test("§5.4 composer fold buttons disable without a served token and fold with one", async ({ page }) => {
  queueBackend = createQueueBackend();
  await openV1(page, queueBackend, "fold-1", "Composer Fold");
  await setBusy(page, "fold-1", true);
  await page.getByTestId("chat-input-textarea").fill("composer draft");

  const interrupt = page.getByTestId("chat-input-interrupt-button");
  const inject = page.getByTestId("chat-input-inject-button");
  await expect(interrupt).toBeDisabled();
  await expect(inject).toBeDisabled();

  queueBackend.setActiveTarget("fold-1", "tok-fold-1");
  await expect(interrupt).toBeEnabled({ timeout: 5_000 });
  await expect(inject).toBeEnabled();

  await inject.click();
  const fold = await waitForWSSend(page, "queue_send", 5_000);
  expect(payloadOf(fold).mode).toBe("inject");
  expect(payloadOf(fold).targetToken).toBe("tok-fold-1");
  expect(payloadOf(fold).draft).toMatchObject({ content: "composer draft" });
  await expect(page.getByTestId("chat-input-textarea")).toHaveValue("");
});

// Mutation (one production TS line, must fail this test): in snapshots.ts
// (web/src/state/queue/client/snapshots.ts) delete the canceled-items filter from
// the page builder -- the backend keeps canceled rows IN items, so they
// would reappear in the drawer after every refresh.
test("§5.4 a removed row leaves the queue and hides as canceled history", async ({ page }) => {
  queueBackend = createQueueBackend();
  await openV1(page, queueBackend, "cxl-1", "Canceled History");
  await setBusy(page, "cxl-1", true);
  await queueRow(page, queueBackend, "cxl-1", "doomed row");
  await expect(page.getByText("Queue · 1")).toBeVisible({ timeout: 5_000 });

  const row = page.locator("[data-revision]");
  await row.getByTitle("Remove from queue").click();
  await waitForWSSend(page, "queue_remove", 5_000);

  // The actionable row is gone from the drawer, but server-side the canceled
  // form STAYS IN items -- snapshots.ts is what filters it from rendering.
  await expect(page.getByText("Queue · 0")).toBeVisible({ timeout: 5_000 });
  await expect(page.locator("[data-revision]")).toBeHidden();
  await expect
    .poll(canceledCount(queueBackend, "cxl-1"), { timeout: 5_000 })
    .toBe(1);
  expect(queueBackend.history("cxl-1").find(isCanceled)?.content ?? "").toBe("doomed row");
});

// Mutation (one production TS line, must fail this test): in QueueClient's
// fold (web/src/state/queue/client/queueClient.ts) send the combined op with an
// empty itemRefs list -- the folded rows would never be consumed and would
// stay in the queue beside the promoted draft.
test("§5.4 an accepted interrupt fold folds its rows and the draft into one aggregate", async ({ page }) => {
  queueBackend = createQueueBackend();
  await openV1(page, queueBackend, "fold-2", "Row Fold");
  await setBusy(page, "fold-2", true);
  await queueRow(page, queueBackend, "fold-2", "fold me");
  await queueRow(page, queueBackend, "fold-2", "and me");
  queueBackend.setActiveTarget("fold-2", "tok-fold-2");
  // Fill the draft BEFORE expecting the fold buttons enabled.
  await page.getByTestId("chat-input-textarea").fill("the draft");
  await expect(page.getByTestId("chat-input-interrupt-button")).toBeEnabled({ timeout: 5_000 });

  await page.getByTestId("chat-input-interrupt-button").click();
  const fold = await waitForWSSend(page, "queue_send", 5_000);
  expect(payloadOf(fold).mode).toBe("interrupt");
  expect((payloadOf(fold).itemRefs as unknown[]).length).toBe(2);

  // The ref rows were consumed into ONE aggregate that joins them and the
  // draft with blank lines.
  await expect(page.getByText("Queue · 1")).toBeVisible({ timeout: 5_000 });
  await expect(page.getByText("fold me", { exact: true })).toBeHidden({ timeout: 5_000 });
  await expect(page.getByText("and me", { exact: true })).toBeHidden({ timeout: 5_000 });
  const aggregate = "fold me\n\nand me\n\nthe draft";
  await expect(page.locator("[data-revision]")).toContainText(aggregate, { timeout: 5_000 });
  await expect
    .poll(joinedContents(queueBackend, "fold-2"), { timeout: 5_000 })
    .toBe(aggregate);
});

// Mutation (one production TS line, must fail this test): in ServerQueueItem
// (web/src/ui/chat/Chat/queue/ServerQueueItem.tsx) make isRetryable return
// false -- a failed row would strand with no retry control at all.
test("§5.4 a failed row offers retry and retrying adds a fresh pending row", async ({ page }) => {
  queueBackend = createQueueBackend();
  await openV1(page, queueBackend, "rty-1", "Retry Row");
  await setBusy(page, "rty-1", true);
  const item = await queueRow(page, queueBackend, "rty-1", "failed once");
  await expect(page.getByText("Queue · 1")).toBeVisible({ timeout: 5_000 });

  queueBackend.setItemState("rty-1", item.id, "failed");
  const row = page.locator("[data-revision]");
  await expect(row.getByTestId("queued-message-retry")).toBeVisible({ timeout: 5_000 });
  // Captured BEFORE the retry: the retry's CAS must run against the failed
  // source's current revision.
  const expectedRev = item.revision;

  await row.getByTestId("queued-message-retry").click();
  const retried = await waitForWSSend(page, "queue_retry", 5_000);
  expect(payloadOf(retried).itemId).toBe(item.id);
  expect(Number(payloadOf(retried).expectRevision)).toBe(expectedRev);

  // The source STAYS failed (revision bumped) beside a FRESH pending row
  // with the same content.
  await expect(page.getByText("Queue · 2")).toBeVisible({ timeout: 5_000 });
  const states = queueBackend.items("rty-1");
  expect(states.filter(isFailed)).toHaveLength(1);
  expect(states.find(isFailed)?.revision ?? -1).toBeGreaterThan(expectedRev);
  expect(states.find(isPending)?.content ?? "").toBe("failed once");
  // The fresh pending row is editable; the failed source keeps its retry.
  await expect(page.getByTitle("Edit queued message")).toBeVisible({ timeout: 5_000 });
  await expect(page.getByTestId("queued-message-retry")).toBeVisible();
});

// Mutation (one production TS line, must fail this test): in ServerQueueItem
// renderBubble (web/src/ui/chat/Chat/queue/ServerQueueItem.tsx) delete the
// `item.state === "uncertain"` badge block -- an uncertain row would render
// with no marker that its outcome is unknown. Dropping the confirm in
// handleRetry also fails it.
test("§5.4 an uncertain row announces its uncertainty and retries behind a confirm", async ({ page }) => {
  queueBackend = createQueueBackend();
  await openV1(page, queueBackend, "unc-1", "Uncertain Row");
  await setBusy(page, "unc-1", true);
  const item = await queueRow(page, queueBackend, "unc-1", "maybe delivered");
  await expect(page.getByText("Queue · 1")).toBeVisible({ timeout: 5_000 });

  queueBackend.setItemState("unc-1", item.id, "uncertain");
  await expect(page.getByTestId("queue-uncertain")).toBeVisible({ timeout: 5_000 });
  await expect(page.getByTestId("queued-message-retry")).toBeVisible();

  // Retrying an uncertain row may duplicate it: the row confirms first, and
  // the expected revision is captured BEFORE the retry.
  const expectedRev = item.revision;
  // Declining the confirm retries nothing.
  page.once("dialog", dismissDialog);
  const asked = page.waitForEvent("dialog", { timeout: 5_000 });
  await page.getByTestId("queued-message-retry").click();
  await asked;
  expect(queueBackend.items("unc-1")).toHaveLength(1);
  page.once("dialog", acceptDialog);
  await page.getByTestId("queued-message-retry").click();
  await waitForWSSend(page, "queue_retry", 5_000);

  // The uncertain SOURCE stays (badge still up, revision bumped) beside a
  // FRESH pending row with the same content.
  await expect(page.getByTestId("queue-uncertain")).toBeVisible({ timeout: 5_000 });
  await expect(page.getByText("Queue · 2")).toBeVisible({ timeout: 5_000 });
  const states = queueBackend.items("unc-1");
  expect(states.filter(isUncertain)).toHaveLength(1);
  expect(states.find(isUncertain)?.revision ?? -1).toBeGreaterThan(expectedRev);
  expect(states.find(isPending)?.content ?? "").toBe("maybe delivered");
});

// Mutation (one production TS line, must fail this test): in ServerQueueItem
// (web/src/ui/chat/Chat/queue/ServerQueueItem.tsx) make isFrozen return
// false -- a leased/executing row would render live edit/remove/retry
// controls the server refuses with typed frozen.
test("§5.4 a frozen row locks its controls behind the freeze line", async ({ page }) => {
  queueBackend = createQueueBackend();
  await openV1(page, queueBackend, "frz-1", "Frozen Row");
  await setBusy(page, "frz-1", true);
  const item = await queueRow(page, queueBackend, "frz-1", "being dispatched");
  await expect(page.getByText("Queue · 1")).toBeVisible({ timeout: 5_000 });

  queueBackend.setItemState("frz-1", item.id, "leased");
  const row = page.locator("[data-revision]");
  await expect(page.getByTestId("queued-message-frozen")).toContainText("Dispatching", { timeout: 5_000 });
  await expect(page.getByTestId("queued-message-retry")).toBeHidden();
  await expect(page.getByTestId("queued-message-send-now")).toBeHidden();
  await expect(page.getByTestId("queued-message-send")).toBeHidden();
  await expect(row.getByTitle("Edit queued message")).toBeHidden();
  await expect(row.getByTitle("Remove from queue")).toBeHidden();
});

// Mutation (one production TS line, must fail this test): in QueueClient's
// onReceipt (web/src/state/queue/client/queueClient.ts) treat the "expired" outcome
// as settled -- the release-restored inject would never surface its expired
// refusal nor the recoverable draft intent.
test("§5.4 an accepted composer inject reserves refs and intent, then expiry restores both", async ({ page }) => {
  queueBackend = createQueueBackend();
  await openV1(page, queueBackend, "exp-1", "Inject Expiry");
  await setBusy(page, "exp-1", true);
  const item = await queueRow(page, queueBackend, "exp-1", "ephemeral row");
  queueBackend.setActiveTarget("exp-1", "tok-exp-1");
  // Fill the draft BEFORE expecting the inject button enabled.
  await page.getByTestId("chat-input-textarea").fill("the injected draft");
  await expect(page.getByTestId("queued-message-send-now")).toBeVisible({ timeout: 5_000 });
  await expect(page.getByTestId("chat-input-inject-button")).toBeEnabled();

  await page.getByTestId("chat-input-inject-button").click();
  const inject = await waitForWSSend(page, "queue_send", 5_000);
  expect(payloadOf(inject).mode).toBe("inject");
  const opID = payloadOf(inject).clientOpId as string;

  // Accepted: the row's ref AND the draft intent are reserved (leased) --
  // TWO frozen rows render and the composer clears.
  await expect(page.getByTestId("chat-input-textarea")).toHaveValue("");
  await expect
    .poll(itemState(queueBackend, "exp-1", item.id), { timeout: 5_000 })
    .toBe("leased");
  await expect(page.getByTestId("queued-message-frozen")).toHaveCount(2, { timeout: 5_000 });
  await expect(page.locator("[data-revision]")).toHaveCount(2);

  // The intent later expires (generation gone): the status answers expired
  // WITHOUT an error, the ref is released back to pending, and the canceled
  // draft intent stays recoverable.
  queueBackend.expireInject("exp-1", opID);
  await expect
    .poll(itemState(queueBackend, "exp-1", item.id), { timeout: 5_000 })
    .toBe("pending");
  await expect(page.getByTestId("queued-message-frozen")).toHaveCount(0, { timeout: 12_000 });
  await expect(page.locator("[data-revision]")).toHaveCount(1, { timeout: 12_000 });
  await expect(page.locator("[data-revision]")).toContainText("ephemeral row");
  await expect(page.getByTestId("queue-view-refusal")).toContainText("expired", { timeout: 12_000 });
  await expect(page.getByTestId("queue-view-refusal")).not.toContainText("undefined");
  // The canceled draft intent surfaces as a recoverable rejected draft.
  await expect(page.getByTestId("queued-message-recover")).toBeVisible({ timeout: 12_000 });
  await page.getByTestId("queued-message-recover").click();
  // Just the recovered row: filter by its text instead of the (single) count.
  await expect(
    page.locator("[data-revision]").filter({ hasText: "the injected draft" }),
  ).toHaveCount(1, { timeout: 12_000 });
});

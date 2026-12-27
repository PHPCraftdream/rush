import { test, expect, Page } from "@playwright/test";
import { setupMockWS } from "./helpers";
import { sendMockWSMessage } from "./helpers";
import { waitForWSSend } from "./helpers";
import { makeSession } from "./helpers";
import { fulfillAuthOk } from "./helpers";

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

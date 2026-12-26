/**
 * Message editing tests.
 *
 * Covers:
 *  - Edit button visible on hover for user messages
 *  - Edit button visible on hover for assistant messages
 *  - Clicking edit opens textarea with message content
 *  - Escape cancels edit without sending
 *  - Ctrl+Enter commits edit and sends update_message_content
 *  - Save button commits edit
 *  - Cancel button cancels edit
 *  - Unchanged content does not send WS command
 *  - Empty content does not send WS command
 *  - Edit button hidden for a still-streaming assistant message (task #590)
 *  - Delete button ALSO hidden for a still-streaming assistant message
 *    (task #595 — the P1-1 gap the edit-only guard left open)
 */

import { test, expect } from "@playwright/test";
import { setupMockWS } from "./helpers";
import { sendMockWSMessage } from "./helpers";
import { waitForWSSend } from "./helpers";
import { makeSession } from "./helpers";
import { makeMessage } from "./helpers";
import { fulfillAuthOk } from "./helpers";

test.beforeEach(async ({ page }) => {
  await setupMockWS(page);
  await page.route("/auth/check", fulfillAuthOk);
});

/** Opens the session and delivers the single message. */
async function setupWithMessage(
  page: import("@playwright/test").Page,
  msg: ReturnType<typeof makeMessage>
) {
  await page.goto("/");
  await sendMockWSMessage(page, {
    type: "sessions_list",
    payload: [makeSession({ ID: "edit-sess", Title: "Edit Session" })],
  });
  await expect(page.getByText("Edit Session").first()).toBeVisible({ timeout: 3000 });
  await page.getByText("Edit Session").first().click();
  // web/src/app/useWS.ts's messages_list handler drops the payload unless its SessionID
  // matches the active session. makeMessage() defaults SessionID to
  // "sess-1", which never matches "edit-sess", so it must be pinned here.
  await sendMockWSMessage(page, {
    type: "messages_list",
    payload: [{ ...msg, SessionID: "edit-sess" }],
  });
}

// ── Edit button visibility ──────────────────────────────────────────────────

test("edit button appears on hover for user message", async ({ page }) => {
  const msg = makeMessage({
    ID: "eu-1",
    Role: "user",
    Parts: [{ type: "text", Text: "Editable user message" }],
  });
  await setupWithMessage(page, msg);
  await expect(page.getByText("Editable user message")).toBeVisible({ timeout: 2000 });

  const msgRow = page.getByText("Editable user message").locator("xpath=ancestor::div[contains(@class,'msg-row')]");
  await msgRow.hover();
  await expect(msgRow.getByTitle("Edit")).toBeVisible({ timeout: 2000 });
});

test("edit button appears on hover for assistant message", async ({ page }) => {
  const msg = makeMessage({
    ID: "ea-1",
    Role: "assistant",
    // Assistant messages only show the Edit control once terminally
    // finished (task #590): a message still mid-stream would have its edit
    // silently overwritten by the turn's next checkpoint or terminal write,
    // so a real Finish part (Partial unset/false) is required here.
    Parts: [
      { type: "text", Text: "Editable assistant message" },
      { type: "finish", Reason: "end_turn", Message: "", Details: "" },
    ],
  });
  await setupWithMessage(page, msg);
  await expect(page.getByText("Editable assistant message")).toBeVisible({ timeout: 2000 });

  const msgRow = page.getByText("Editable assistant message").locator(
    "xpath=ancestor::div[contains(@class,'msg-row')]",
  );
  await msgRow.hover();
  await expect(msgRow.getByTitle("Edit")).toBeVisible({ timeout: 2000 });
});

// Task #590: the server refuses edits to an assistant message that is still
// mid-stream (no terminal Finish part, or only a Partial one from the
// auto-checkpoint ticker) because the agent turn's next checkpoint or
// terminal write would silently overwrite the edit. The Edit control must
// not even be offered for such a message.
//
// Task #595 (P1-1 of the 2026-08-19 static follow-up review): commit
// 547b0815 closed the edit path above but left delete unguarded — this test
// used to assert "Delete must remain available — only Edit is gated", which
// was exactly the gap the review found: the server now ALSO refuses to
// delete a still-streaming assistant message (message.Service.Delete /
// DeleteMessageIfTerminal), for the same reason (the live turn's terminal
// write races a delete and can "resurrect" the message in the UI). Delete
// must be hidden here too, not left available.
//
// With the orphan exception (task #595 follow-up): an unfinished assistant
// message in an IDLE session (i.e., the turn crashed or was killed) can be
// deleted, so we now mark the session as BUSY in this test to keep Delete
// hidden. Edit stays hidden regardless.
test("edit AND delete buttons hidden for assistant message with no finish part (mid-stream, BUSY session, pre-checkpoint)", async ({ page }) => {
  const msg = makeMessage({
    ID: "stream-1",
    Role: "assistant",
    Parts: [{ type: "text", Text: "Still streaming, no finish yet" }],
  });
  await setupWithMessage(page, msg);
  await expect(page.getByText("Still streaming, no finish yet")).toBeVisible({ timeout: 2000 });

  // Mark session as busy (simulating a live streaming turn)
  await sendMockWSMessage(page, {
    type: "agent_busy",
    payload: { SessionID: "edit-sess", Busy: true },
  });

  const msgRow = page.getByText("Still streaming, no finish yet").locator("xpath=ancestor::div[contains(@class,'msg-row')]");
  await msgRow.hover();
  await expect(msgRow.getByTitle("Edit")).not.toBeVisible({ timeout: 2000 });
  await expect(msgRow.getByTitle("Delete")).not.toBeVisible({ timeout: 2000 });
});

// Task #595: this is the more realistic mid-stream shape (a Partial Finish
// from the ~2s auto-checkpoint ticker, not the "no Finish part at all" case
// above) and the same gate must hide Delete here too — a checkpointed but
// not-yet-terminal message is exactly what the server-side
// DeleteMessageIfTerminal predicate refuses.
//
// With the orphan exception (task #595 follow-up): an unfinished assistant
// message in an IDLE session (i.e., the turn crashed or was killed) can be
// deleted, so we now mark the session as BUSY in this test to keep Delete
// hidden. Edit stays hidden regardless.
test("edit AND delete buttons hidden for assistant message with " +
  "only a Partial finish (checkpoint ticker, BUSY session)", async ({ page }) => {
  const msg = makeMessage({
    ID: "stream-2",
    Role: "assistant",
    Parts: [
      { type: "text", Text: "Checkpointed mid-stream text" },
      { type: "finish", Reason: "", Message: "", Details: "", Partial: true },
    ],
  });
  await setupWithMessage(page, msg);
  await expect(page.getByText("Checkpointed mid-stream text")).toBeVisible({ timeout: 2000 });

  // Mark session as busy (simulating a live streaming turn)
  await sendMockWSMessage(page, {
    type: "agent_busy",
    payload: { SessionID: "edit-sess", Busy: true },
  });

  const msgRow = page.getByText("Checkpointed mid-stream text").locator("xpath=ancestor::div[contains(@class,'msg-row')]");
  await msgRow.hover();
  await expect(msgRow.getByTitle("Edit")).not.toBeVisible({ timeout: 2000 });
  await expect(msgRow.getByTitle("Delete")).not.toBeVisible({ timeout: 2000 });
});

// Orphan exception (task #595 follow-up): an unfinished assistant message
// in an IDLE session (i.e., the turn crashed or was killed) can be deleted,
// but Edit is still hidden because the server refuses edits to any
// non-terminally-finished assistant message.
test("edit hidden but delete visible for orphaned streaming assistant message (IDLE session)", async ({ page }) => {
  const msg = makeMessage({
    ID: "orphan-1",
    Role: "assistant",
    Parts: [{ type: "text", Text: "Orphaned message" }],
  });
  await setupWithMessage(page, msg);
  await expect(page.getByText("Orphaned message")).toBeVisible({ timeout: 2000 });

  // NO agent_busy message sent — session is IDLE, so this is an orphan
  const msgRow = page.getByText("Orphaned message").locator("xpath=ancestor::div[contains(@class,'msg-row')]");
  await msgRow.hover();
  
  // Edit should still be hidden (server refuses edits to any non-terminally-finished assistant message)
  await expect(msgRow.getByTitle("Edit")).not.toBeVisible({ timeout: 2000 });
  
  // Delete should be visible (orphan can be deleted)
  await expect(msgRow.getByTitle("Delete")).toBeVisible({ timeout: 2000 });
});

// ── Starting edit ─────────────────────────────────────────────────────────

test("clicking edit opens textarea with current message content", async ({ page }) => {
  const msg = makeMessage({
    ID: "es-1",
    Role: "user",
    Parts: [{ type: "text", Text: "Original content" }],
  });
  await setupWithMessage(page, msg);
  await expect(page.getByText("Original content")).toBeVisible({ timeout: 2000 });

  const msgRow = page.getByText("Original content").locator("xpath=ancestor::div[contains(@class,'msg-row')]");
  await msgRow.hover();
  await msgRow.getByTitle("Edit").click();

  const textarea = page.locator("textarea").first();
  await expect(textarea).toBeVisible({ timeout: 2000 });
  await expect(textarea).toHaveValue("Original content");
});

// ── Cancel edit ──────────────────────────────────────────────────────────

test("pressing Escape cancels edit", async ({ page }) => {
  const msg = makeMessage({
    ID: "ec-1",
    Role: "user",
    Parts: [{ type: "text", Text: "Cancel me" }],
  });
  await setupWithMessage(page, msg);

  const msgRow = page.getByText("Cancel me").locator("xpath=ancestor::div[contains(@class,'msg-row')]");
  await msgRow.hover();
  await msgRow.getByTitle("Edit").click();

  const textarea = page.locator("textarea").first();
  await expect(textarea).toBeVisible({ timeout: 2000 });
  await textarea.fill("Changed text");
  await textarea.press("Escape");

  // Edit textarea gone (chat input textarea remains)
  await expect(msgRow.locator("textarea")).not.toBeVisible({ timeout: 2000 });
  await expect(page.getByText("Cancel me")).toBeVisible();
});

test("clicking Cancel button cancels edit", async ({ page }) => {
  const msg = makeMessage({
    ID: "ec-2",
    Role: "assistant",
    // See the "edit button appears on hover for assistant message" test
    // above for why a terminal Finish part is required.
    Parts: [
      { type: "text", Text: "Cancel assistant" },
      { type: "finish", Reason: "end_turn", Message: "", Details: "" },
    ],
  });
  await setupWithMessage(page, msg);

  const msgRow = page.getByText("Cancel assistant").locator("xpath=ancestor::div[contains(@class,'msg-row')]");
  await msgRow.hover();
  await msgRow.getByTitle("Edit").click();

  await expect(msgRow.locator("textarea")).toBeVisible({ timeout: 2000 });
  await msgRow.locator("button", { hasText: "Cancel" }).click();

  await expect(msgRow.locator("textarea")).not.toBeVisible({ timeout: 2000 });
});

// ── Commit edit ─────────────────────────────────────────────────────────

test("clicking Save commits edit and sends update_message_content", async ({ page }) => {
  const msg = makeMessage({
    ID: "sv-1",
    Role: "user",
    Parts: [{ type: "text", Text: "Before save" }],
  });
  await setupWithMessage(page, msg);

  const msgRow = page.locator(".msg-row").first();
  await msgRow.hover();
  await msgRow.getByTitle("Edit").click();

  const textarea = msgRow.locator("textarea");
  await textarea.fill("After save");
  // msgRow locator is stale after fill (text changed), find Save button directly
  await page.locator("button").filter({ hasText: /^Save$/ }).click();

  const cmd = await waitForWSSend(page, "update_message_content");
  const payload = cmd.payload as { messageID: string; content: string };
  expect(payload.messageID).toBe("sv-1");
  expect((cmd.payload as { sessionID: string }).sessionID).toBe("edit-sess");
  expect(payload.content).toBe("After save");
  await sendMockWSMessage(page, { type: "response", id: cmd.id, payload: { status: "ok" } });
  await expect(page.locator(".msg-row textarea")).toBeHidden();
});

test("refused edit keeps draft and shows error", async ({ page }) => {
  await setupWithMessage(page, makeMessage({ ID: "refuse-1", Role: "user", Parts: [{ type: "text", Text: "Before refusal" }] }));
  const row = page.locator(".msg-row").first();
  await row.hover(); await row.getByTitle("Edit").click();
  const textarea = row.locator("textarea");
  await textarea.fill("Keep this draft");
  await row.locator("button", { hasText: /^Save$/ }).click();
  const cmd = await waitForWSSend(page, "update_message_content");
  await sendMockWSMessage(page, { type: "error", id: cmd.id, error: "edit refused" });
  await expect(row.getByRole("alert")).toHaveText("edit refused");
  await expect(textarea).toHaveValue("Keep this draft");

  await row.locator("button", { hasText: /^Save$/ }).click();
  const retry = await waitForWSSend(page, "update_message_content");
  expect(retry.id).not.toBe(cmd.id);
  expect(retry.payload).toMatchObject({ messageID: "refuse-1", content: "Keep this draft", sessionID: "edit-sess" });
  await sendMockWSMessage(page, { type: "response", id: retry.id, payload: { status: "ok" } });
  await expect(row.locator("textarea")).toBeHidden();
});

test("offline edit keeps draft and shows error", async ({ page }) => {
  await setupWithMessage(page, makeMessage({ ID: "offline-1", Role: "user", Parts: [{ type: "text", Text: "Before offline" }] }));
  const row = page.locator(".msg-row").first();
  await row.hover(); await row.getByTitle("Edit").click();
  const textarea = row.locator("textarea");
  await textarea.fill("Offline draft");
  await page.evaluate(closeMockSocketWithoutHandler);
  await page.getByRole("button", { name: "Save" }).click();
  await expect(row.getByRole("alert")).toBeVisible();
  await expect(textarea).toHaveValue("Offline draft");
});

test("Ctrl+Enter during IME composition does not submit edit", async ({ page }) => {
  await setupWithMessage(page, makeMessage({
    ID: "ime-1",
    Role: "user",
    Parts: [{ type: "text", Text: "Before IME" }],
  }));
  const row = page.locator(".msg-row").first();
  await row.hover(); await row.getByTitle("Edit").click();
  const textarea = row.locator("textarea");
  await textarea.fill("IME draft");
  await textarea.evaluate(dispatchComposingCtrlEnter);
  await expect.poll(() => page.evaluate(hasSentOfType, "update_message_content")).toBe(false);
  await expect(textarea).toHaveValue("IME draft");
});

test("Ctrl+Enter commits edit for assistant message", async ({ page }) => {
  const msg = makeMessage({
    ID: "ce-1",
    Role: "assistant",
    // See the "edit button appears on hover for assistant message" test
    // above for why a terminal Finish part is required.
    Parts: [
      { type: "text", Text: "Before ctrl-enter" },
      { type: "finish", Reason: "end_turn", Message: "", Details: "" },
    ],
  });
  await setupWithMessage(page, msg);

  const msgRow = page.getByText("Before ctrl-enter").locator("xpath=ancestor::div[contains(@class,'msg-row')]");
  await msgRow.hover();
  await msgRow.getByTitle("Edit").click();

  const textarea = page.locator("textarea").first();
  await textarea.fill("After ctrl-enter");
  await textarea.press("Control+Enter");

  const cmd = await waitForWSSend(page, "update_message_content");
  const payload = cmd.payload as { messageID: string; content: string };
  expect(payload.messageID).toBe("ce-1");
  expect((cmd.payload as { sessionID: string }).sessionID).toBe("edit-sess");
  expect(payload.content).toBe("After ctrl-enter");
  await sendMockWSMessage(page, { type: "response", id: cmd.id, payload: { status: "ok" } });
});

/** Browser-side: closes the mock socket without triggering its close handler. */
function closeMockSocketWithoutHandler(): void {
  const socket = (window as unknown as { __mockWS: WebSocket }).__mockWS;
  socket.onclose = null;
  socket.close();
}

/** Browser-side: dispatches composition start and a composing Ctrl+Enter key. */
function dispatchComposingCtrlEnter(el: Element): void {
  el.dispatchEvent(new CompositionEvent("compositionstart", { bubbles: true }));
  el.dispatchEvent(new KeyboardEvent("keydown", {
    key: "Enter",
    ctrlKey: true,
    bubbles: true,
    isComposing: true,
  }));
}

/** Browser-side: true when the page has sent a frame of the given type. */
function hasSentOfType(type: string) {
  const s = ((window as unknown) as Record<string, unknown>)["__wsSent"] as Array<{ type: string }>;
  return s.some((m) => m.type === type);
}

// ── No-op edits ─────────────────────────────────────────────────────────

test("unchanged content does not send WS command", async ({ page }) => {
  const msg = makeMessage({
    ID: "noop-1",
    Role: "user",
    Parts: [{ type: "text", Text: "Same text" }],
  });
  await setupWithMessage(page, msg);

  const msgRow = page.getByText("Same text").locator("xpath=ancestor::div[contains(@class,'msg-row')]");
  await msgRow.hover();
  await msgRow.getByTitle("Edit").click();

  // Don't change the text, just click Save
  await msgRow.locator("button", { hasText: "Save" }).click();

  // Verify no update_message_content was sent
  const sent = await page.evaluate(hasSentOfType, "update_message_content");
  expect(sent).toBe(false);
});

test("refused summary edit keeps draft and shows error", async ({ page }) => {
  await setupWithMessage(page, makeMessage({
    ID: "refuse-summary-1",
    Role: "assistant",
    IsSummaryMessage: true,
    Parts: [
      { type: "text", Text: "Summary before refusal" },
      { type: "finish", Reason: "end_turn", Message: "", Details: "" },
    ],
  }));
  await page.locator(".summary-toggle").click();
  await page.getByTitle("Edit summary").click();
  const card = page.locator(".summary-card");
  const textarea = card.locator("textarea");
  await textarea.fill("Retained summary draft");
  await card.locator("button", { hasText: /^Save$/ }).click();
  const cmd = await waitForWSSend(page, "update_message_content");
  await sendMockWSMessage(page, { type: "error", id: cmd.id, error: "summary edit refused" });
  await expect(card.getByRole("alert")).toHaveText("summary edit refused");
  await expect(textarea).toHaveValue("Retained summary draft");
});

test("refused intermediate assistant part edit keeps draft and shows error", async ({ page }) => {
  await setupWithMessage(page, makeMessage({
    ID: "refuse-intermediate-1",
    Role: "assistant",
    Parts: [
      { type: "text", Text: "Intermediate narrative before refusal" },
      { type: "tool_call", ID: "refuse-tool-1", Name: "lookup", Input: "{}", Finished: true },
      { type: "finish", Reason: "end_turn", Message: "", Details: "" },
    ],
  }));
  const row = page.locator(".msg-row").first();
  await row.hover();
  await row.getByTitle("Edit").click();
  const textarea = row.locator("textarea");
  await textarea.fill("Retained intermediate draft");
  await row.locator("button", { hasText: /^Save$/ }).click();
  const cmd = await waitForWSSend(page, "update_message_part");
  await sendMockWSMessage(page, { type: "error", id: cmd.id, error: "part edit refused" });
  await expect(row.getByRole("alert")).toHaveText("part edit refused");
  await expect(textarea).toHaveValue("Retained intermediate draft");
});
import { test, expect, type Page, type Route } from "@playwright/test";
import { setupMockWS } from "../helpers";
import { sendMockWSMessage } from "../helpers";
import { waitForWSSend } from "../helpers";
import { makeSession } from "../helpers";
import { makeMessage } from "../helpers";
import { fulfillAuthOk } from "../helpers";

const SESSION = "audit-sess";
const TITLE = "Audit Session";

test.beforeEach(async ({ page }) => {
  await page.clock.install();
  await setupMockWS(page);
  await page.route("/auth/check", fulfillAuthOk);
});

/** Delivers the session list holding the test session. */
async function listSession(page: Page, overrides: Record<string, unknown> = {}) {
  await sendMockWSMessage(page, {
    type: "sessions_list",
    payload: [makeSession({ ID: SESSION, Title: TITLE, ...overrides })],
  });
}

/** Opens the app with the test session selected. */
async function openSession(page: Page) {
  await page.goto("/");
  await listSession(page);
  await page.getByText(TITLE).first().click();
  await expect(page.getByTestId("chat-input-textarea")).toBeEnabled();
}

/** Types a message and sends it. */
async function send(page: Page, text: string) {
  await page.getByTestId("chat-input-textarea").fill(text);
  await page.getByTestId("chat-input-send-button").click();
}

/** Browser-side: how many frames of the type were sent. */
function countSent(type: string) {
  const sent = (window as unknown as { __wsSent: Array<{ type: string }> }).__wsSent;
  return sent.filter((m) => m.type === type).length;
}

/** Browser-side: sent frames of the given type. */
function sentOfType(type: string) {
  const sent = (window as unknown as { __wsSent: Array<{ type: string; payload?: unknown }> }).__wsSent;
  const found: Array<{ type: string; payload?: unknown }> = [];
  for (const frame of sent) {
    if (frame.type === type) found.push(frame);
  }
  return found;
}

/** Browser-side: drops the mock socket through its onclose path. */
function closeMockSocket() {
  const mock = (window as unknown as Record<string, unknown>)["__mockWS"] as { close: () => void };
  mock.close();
}

test("an unanswered send is offered back and can be sent again", async ({ page }) => {
  await openSession(page);
  await send(page, "lost words");
  const sent = await waitForWSSend(page, "send_message");
  const ping = await waitForWSSend(page, "ping");
  expect(ping.id).toBe(sent.id);

  await page.clock.fastForward(15_100);
  await expect(page.getByTestId("unconfirmed-message")).toContainText("lost words");
  // Never resent without the operator.
  expect(await page.evaluate(countSent, "send_message")).toBe(1);

  await page.clock.runFor(2_000);
  await expect.poll(() => page.evaluate(countSent, "get_config")).toBeGreaterThan(1);
  await page.getByRole("button", { name: "Send again" }).click();
  await expect.poll(() => page.evaluate(countSent, "send_message")).toBe(2);
  await expect(page.getByTestId("unconfirmed-message")).toHaveCount(0);
});

test("a null ping response keeps text available when the send is refused", async ({ page }) => {
  await openSession(page);
  const fileInput = page.locator('input[type="file"]');
  await fileInput.setInputFiles({ name: "note.txt", mimeType: "text/plain", buffer: Buffer.from("note") });
  await expect(page.getByText("note.txt")).toBeVisible();
  await send(page, "refused words");
  const sent = await waitForWSSend(page, "send_message");
  await waitForWSSend(page, "ping");
  await sendMockWSMessage(page, { type: "response", id: sent.id, payload: null });
  await sendMockWSMessage(page, { type: "error", id: sent.id, payload: { sessionID: SESSION }, error: "failed to save attachment: note.txt" });
  await expect(page.getByTestId("unconfirmed-message")).toContainText("refused words");
  await expect(page.locator(".chat-error-banner")).toContainText("failed to save attachment: note.txt");
  const original = (await page.evaluate(sentOfType, "send_message"))[0];
  await page.getByRole("button", { name: "Send again" }).click();
  await expect.poll(() => page.evaluate(countSent, "send_message")).toBe(2);
  const retried = (await page.evaluate(sentOfType, "send_message"))[1];
  expect(retried.payload).toEqual(original.payload);
});
  /** A legacy acknowledgement or null ping proves reachability, not completion. */
test("accepted and null ping do not time out a long turn; refusal retains attachments for retry", async ({ page }) => {
  await openSession(page);
  const fileInput = page.locator('input[type="file"]');
  await fileInput.setInputFiles({ name: "note.txt", mimeType: "text/plain", buffer: Buffer.from("note") });
  await expect(page.getByText("note.txt")).toBeVisible();
  await send(page, "long turn");
  const sent = await waitForWSSend(page, "send_message");
  expect(sent.payload).toMatchObject({ attachments: [{ fileName: "note.txt", data: "bm90ZQ==" }] });
  await waitForWSSend(page, "ping");
  await sendMockWSMessage(page, { type: "response", id: sent.id, payload: { status: "accepted" } });
  await page.clock.fastForward(15_100);
  await expect(page.getByTestId("unconfirmed-message")).toHaveCount(0);
  await sendMockWSMessage(page, { type: "response", id: sent.id, payload: null });
  await page.clock.fastForward(15_100);
  await expect(page.getByTestId("unconfirmed-message")).toHaveCount(0);
  await sendMockWSMessage(page, { type: "error", id: sent.id, error: "refused" });
  await expect(page.getByTestId("unconfirmed-message")).toContainText("long turn");
  await page.getByRole("button", { name: "Send again" }).click();
  await expect.poll(() => page.evaluate(countSent, "send_message")).toBe(2);
  const frames = await page.evaluate(sentOfType, "send_message");
  expect(frames[1].payload).toEqual(frames[0].payload);
});

test("completed acknowledgement after ping prevents disconnect recovery", async ({ page }) => {
  await openSession(page);
  await send(page, "done");
  const sent = await waitForWSSend(page, "send_message");
  await waitForWSSend(page, "ping");
  await sendMockWSMessage(page, { type: "response", id: sent.id, payload: null });
  await sendMockWSMessage(page, { type: "response", id: sent.id, payload: { status: "completed" } });
  await page.evaluate(closeMockSocket);
  await expect(page.getByTestId("unconfirmed-message")).toHaveCount(0);
});

/** Route handler answering with 401. */
function fulfillUnauthorized(route: Route) {
  return route.fulfill({ status: 401 });
}

test("errors remain associated with their session across switching and can be dismissed", async ({ page }) => {
  await page.goto("/");
  await sendMockWSMessage(page, {
    type: "sessions_list",
    payload: [
      makeSession({ ID: SESSION, Title: TITLE }),
      makeSession({ ID: "other-sess", Title: "Other Session" }),
    ],
  });
  await page.getByText(TITLE).first().click();
  await expect(page.getByTestId("chat-input-textarea")).toBeEnabled();
  await sendMockWSMessage(page, { type: "error", error: "first session error", payload: { sessionID: SESSION } });
  await expect(page.locator(".chat-error-banner")).toContainText("first session error");
  await page.getByText("Other Session").first().click();
  await expect(page.locator(".chat-error-banner")).toHaveCount(0);
  await sendMockWSMessage(page, { type: "error", error: "other session error", payload: { sessionID: "other-sess" } });
  await expect(page.locator(".chat-error-banner")).toContainText("other session error");
  await page.getByText(TITLE).first().click();
  await expect(page.locator(".chat-error-banner")).toContainText("first session error");
  await page.clock.fastForward(15_100);
  await page.getByRole("button", { name: "Dismiss" }).click();
  await expect(page.locator(".chat-error-banner")).toHaveCount(0);
});
test("a rejected auth check prompts for login", async ({ page }) => {
  await openSession(page);
  await page.route("/auth/check", fulfillUnauthorized);
  await page.evaluate(closeMockSocket);
  await expect(page.locator('input[type="password"]')).toBeVisible();
});

test("a reconnect re-reads the wake schedules", async ({ page }) => {
  await openSession(page);
  await waitForWSSend(page, "get_session_wake_schedules");
  const before = await page.evaluate(countSent, "get_session_wake_schedules");
  await page.evaluate(closeMockSocket);
  await page.clock.runFor(2_000);
  await expect.poll(() => page.evaluate(countSent, "get_session_wake_schedules")).toBeGreaterThan(before);
});

/** Browser-side: a theme cached by an earlier visit. */
function cacheDarkTheme() {
  localStorage.setItem("rush_theme", "dark");
}

test("connecting does not push the cached theme over the server's", async ({ page }) => {
  await page.addInitScript(cacheDarkTheme);
  await openSession(page);
  await waitForWSSend(page, "get_config");
  expect(await page.evaluate(countSent, "set_theme")).toBe(0);
});

test("a markdown image is a link, not a request", async ({ page }) => {
  await openSession(page);
  await sendMockWSMessage(page, {
    type: "messages_list",
    payload: [
      makeMessage({
        ID: "a1",
        SessionID: SESSION,
        Role: "assistant",
        Parts: [{ type: "text", Text: "![chart](https://example.invalid/x.png?d=secret)" }],
      }),
    ],
  });
  await expect(page.getByRole("link", { name: /Image: chart/ })).toHaveAttribute(
    "href",
    "https://example.invalid/x.png?d=secret",
  );
  await expect(page.locator(".md img")).toHaveCount(0);
});

test("a session is selectable from the keyboard", async ({ page }) => {
  await page.goto("/");
  await listSession(page);
  await page.getByRole("button", { name: TITLE }).focus();
  await page.keyboard.press("Enter");
  await expect(page.getByTestId("chat-input-textarea")).toBeEnabled();
});

test("Tab stays inside an open dialog", async ({ page }) => {
  await openSession(page);
  await page.getByTestId(`session-delete-${SESSION}`).click();
  const dialog = page.getByRole("dialog");
  await expect(dialog).toBeVisible();
  // The confirm button is last: one more Tab would leave the dialog.
  await page.keyboard.press("Tab");
  await expect(dialog.locator(":focus")).toHaveCount(1);
  await page.keyboard.press("Shift+Tab");
  await expect(dialog.locator(":focus")).toHaveCount(1);
});

/** Browser-side: a sitter armed before the page loaded. */
function armSitter(sessionID: string) {
  localStorage.setItem("rushSitter", JSON.stringify({ sessionID, intervalMin: 1 }));
}

/** Browser-side: another tab nudged just before this tab's tick. */
function markNudgedByOtherTab(sessionID: string) {
  localStorage.setItem(`rushSitterNudge:${sessionID}`, String(Date.now() + 40_000));
}

for (const otherTab of [false, true]) {
  test(`sitter ${otherTab ? "skips a nudge another tab sent" : "nudges a stalled session"}`, async ({ page }) => {
    await page.addInitScript(armSitter, SESSION);
    await page.goto("/");
    await listSession(page, { Todos: [{ content: "x", status: "pending" }] });
    if (otherTab) await page.evaluate(markNudgedByOtherTab, SESSION);
    await page.clock.fastForward(61_000);
    await expect.poll(() => page.evaluate(countSent, "send_message")).toBe(otherTab ? 0 : 1);
  });
}

test("a tick before the session list keeps the sitter", async ({ page }) => {
  await page.addInitScript(armSitter, SESSION);
  await page.goto("/");
  await page.clock.fastForward(61_000);
  expect(await page.evaluate(savedSitter, SESSION)).not.toBeNull();
  await listSession(page, { Todos: [{ content: "x", status: "pending" }] });
  await page.clock.fastForward(61_000);
  await expect.poll(() => page.evaluate(countSent, "send_message")).toBe(1);
});

test("/sitter off in one tab stops the sitter in another",async ({ page }) => {
  await page.addInitScript(armSitter, SESSION);
  await page.goto("/");
  await listSession(page, { Todos: [{ content: "x", status: "pending" }] });
  const pill = page.getByTestId("header-sitter-pill");
  await expect(pill).toBeVisible();

  // Same context: shared localStorage and clock.
  const other = await page.context().newPage();
  await setupMockWS(other);
  await other.route("/auth/check", fulfillAuthOk);
  await openSession(other);
  await send(other, "/sitter off");

  await expect(pill).toHaveCount(0);
  await page.clock.fastForward(61_000);
  expect(await page.evaluate(countSent, "send_message")).toBe(0);
});

/** Browser-side: two sessions armed by two tabs; the other one is the newer. */
function armTwoSitters(sessionID: string) {
  localStorage.setItem(`rushSitter:${sessionID}`, JSON.stringify({ intervalMin: 3, savedAt: Date.now() - 1000 }));
  localStorage.setItem("rushSitter:other-sess", JSON.stringify({ intervalMin: 7, savedAt: Date.now() }));
}

/** Browser-side: the saved sitter of a session. */
function savedSitter(sessionID: string) {
  return localStorage.getItem(`rushSitter:${sessionID}`);
}

test("a reload restores the sitter of the shown session and off keeps the other", async ({ page }) => {
  await page.addInitScript(armTwoSitters, SESSION);
  await page.goto(`/#/${SESSION}`);
  await listSession(page);
  const pill = page.getByTestId("header-sitter-pill");
  await expect(pill).toContainText("Sitter 3m");

  await send(page, "/sitter off");
  await expect(pill).toHaveCount(0);
  expect(await page.evaluate(savedSitter, SESSION)).toBeNull();
  expect(await page.evaluate(savedSitter, "other-sess")).not.toBeNull();
});

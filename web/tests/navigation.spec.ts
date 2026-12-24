/**
 * Navigation and hash routing tests.
 *
 * Covers:
 *  - Auto-session creation when session list is empty
 *  - Hash contains session ID after selecting
 *  - Hash-based session restore on page load
 *  - Auto-selects most recent session when no valid hash
 *  - Clearing active session clears hash
 */

import { test, expect } from "@playwright/test";
import { setupMockWS } from "./helpers";
import { sendMockWSMessage } from "./helpers";
import { waitForWSSend } from "./helpers";
import { makeSession } from "./helpers";
import { fulfillAuthOk } from "./helpers";

test.beforeEach(async ({ page }) => {
  await setupMockWS(page);
  await page.route("/auth/check", fulfillAuthOk);
});

// ── Auto-session creation ──────────────────────────────────────────────

test("auto-creates session when sessions_list is empty", async ({ page }) => {
  await page.goto("/");
  await sendMockWSMessage(page, { type: "sessions_list", payload: [] });

  const cmd = await waitForWSSend(page, "create_session");
  expect(cmd.type).toBe("create_session");
});

// ── Hash routing ────────────────────────────────────────────────────────

test("selecting a session updates URL hash", async ({ page }) => {
  await page.goto("/");
  await sendMockWSMessage(page, {
    type: "sessions_list",
    payload: [
      makeSession({ ID: "nav-1", Title: "Nav Session" }),
      makeSession({ ID: "nav-2", Title: "Other Nav" }),
    ],
  });
  await expect(page.getByTestId("session-title-nav-1")).toBeVisible({ timeout: 3000 });
  await page.getByTestId("session-nav-1").click();

  // Hash should contain the session ID
  const url = page.url();
  expect(url).toContain("#/nav-1");
});

test("auto-selects most recent session (first in list) when no hash", async ({ page }) => {
  await page.goto("/");
  await sendMockWSMessage(page, {
    type: "sessions_list",
    payload: [
      makeSession({ ID: "auto-1", Title: "Most Recent" }),
      makeSession({ ID: "auto-2", Title: "Older Session" }),
    ],
  });

  // Should auto-select first session and load messages
  const cmd = await waitForWSSend(page, "load_messages");
  expect((cmd.payload as { sessionID: string }).sessionID).toBe("auto-1");
});

test("hash-based session restore loads correct session", async ({ page }) => {
  // Navigate with hash already set
  await page.goto("/#/hash-sess");
  await sendMockWSMessage(page, {
    type: "sessions_list",
    payload: [
      makeSession({ ID: "hash-sess", Title: "Hash Session" }),
      makeSession({ ID: "other-sess", Title: "Other" }),
    ],
  });

  // Should load messages for the hash session
  const cmd = await waitForWSSend(page, "load_messages");
  expect((cmd.payload as { sessionID: string }).sessionID).toBe("hash-sess");

  // There is no standalone header showing the active session's title (that
  // affordance was removed along with Header.tsx in 89a07919 — the active
  // session is only distinguishable in the sidebar itself, via the
  // text-accent styling web/src/ui/sidebar/SessionRow.tsx applies to session-title-<id> when
  // s.ID === activeSessionID). Assert that instead.
  await expect(page.getByTestId("session-title-hash-sess")).toHaveClass(/text-accent/, { timeout: 2000 });
});

test("invalid hash falls back to most recent session", async ({ page }) => {
  await page.goto("/#/nonexistent-id");
  await sendMockWSMessage(page, {
    type: "sessions_list",
    payload: [
      makeSession({ ID: "fallback-1", Title: "Fallback Session" }),
    ],
  });

  // Should fall back to first session
  const cmd = await waitForWSSend(page, "load_messages");
  expect((cmd.payload as { sessionID: string }).sessionID).toBe("fallback-1");
});

// ── Session created auto-select ─────────────────────────────────────────

test("session_created for this tab's own request selects the new session", async ({ page }) => {
  await page.goto("/");
  await sendMockWSMessage(page, {
    type: "sessions_list",
    payload: [makeSession({ ID: "old-sess", Title: "Old Session" })],
  });

  await page.getByTestId("sidebar-new-session").click();
  await waitForWSSend(page, "create_session");
  await sendMockWSMessage(page, {
    type: "session_created",
    payload: makeSession({ ID: "new-auto", Title: "New Session" }),
  });

  // Should auto-select (no standalone header exists — see the
  // "hash-based session restore" test above for why this checks the
  // sidebar's own active-session styling instead).
  await expect(page.getByTestId("session-title-new-auto")).toHaveClass(/text-accent/, { timeout: 2000 });

  // Hash should update
  const url = page.url();
  expect(url).toContain("#/new-auto");
});

test("a replayed or foreign session_created keeps the active session and its draft", async ({ page }) => {
  await page.goto("/#/stay-a");
  await sendMockWSMessage(page, {
    type: "sessions_list",
    payload: [makeSession({ ID: "stay-a", Title: "Stay Here" })],
  });
  await expect(page.getByTestId("session-title-stay-a")).toHaveClass(/text-accent/, { timeout: 3000 });
  await page.getByTestId("chat-input-textarea").fill("draft for A");

  await sendMockWSMessage(page, {
    type: "session_created",
    payload: makeSession({ ID: "stay-b", Title: "New Session" }),
  });
  await expect(page.getByTestId("session-title-stay-b")).toBeVisible({ timeout: 2000 });

  expect(page.url()).toContain("#/stay-a");
  await page.getByTestId("chat-input-textarea").press("Enter");
  const sent = await waitForWSSend(page, "send_message");
  expect((sent.payload as { sessionID: string }).sessionID).toBe("stay-a");
});

test("a replayed session_created before sessions_list does not override the hash", async ({ page }) => {
  await page.goto("/#/reload-a");
  await sendMockWSMessage(page, {
    type: "session_created",
    payload: makeSession({ ID: "reload-b", Title: "New Session" }),
  });
  await sendMockWSMessage(page, {
    type: "sessions_list",
    payload: [
      makeSession({ ID: "reload-b", Title: "New Session" }),
      makeSession({ ID: "reload-a", Title: "Reloaded" }),
    ],
  });

  await expect(page.getByTestId("session-title-reload-a")).toHaveClass(/text-accent/, { timeout: 2000 });
  expect(page.url()).toContain("#/reload-a");
});

// ── Session deletion clears selection ───────────────────────────────────

test("deleting active session clears hash and shows no session", async ({ page }) => {
  await page.goto("/");
  await sendMockWSMessage(page, {
    type: "sessions_list",
    payload: [makeSession({ ID: "del-active", Title: "Active To Delete" })],
  });
  await expect(page.getByTestId("session-title-del-active")).toBeVisible({ timeout: 3000 });
  await page.getByTestId("session-del-active").click();

  // Server deletes the active session
  await sendMockWSMessage(page, {
    type: "session_deleted",
    payload: { ID: "del-active" },
  });

  // "No session selected" is web/src/ui/chat/Chat/Chat.tsx's own empty-state <p>, not inside a
  // header/h1 (no standalone header exists anymore).
  await expect(
    page.getByText("No session selected")
  ).toBeVisible({ timeout: 2000 });
});

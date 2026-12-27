/**
 * Model-switch + chat integration tests.
 *
 * Uses two "real" (in terms of mock config) providers:
 *   - cliprovider / claude-cli
 *   - glm / glm-5
 *
 * Tests verify:
 *  1. Selecting a model sends set_session_models (not a per-message override).
 *  2. send_message payload contains only sessionID and content.
 *  3. The assistant's response appears in the chat after the model is switched.
 *  4. Error events from the backend are surfaced as an inline banner.
 *  5. Error banner can be dismissed.
 */

import { test, expect } from "@playwright/test";
import { setupMockWS } from "./helpers";
import { sendMockWSMessage } from "./helpers";
import { waitForWSSend } from "./helpers";
import { makeSession } from "./helpers";
import { makeMessage } from "./helpers";
import { makeConfig } from "./helpers";
import { fulfillAuthOk } from "./helpers";

/** Config with two models under one provider. */
function makeTwoModelConfig() {
  return makeConfig({
    enabled: true,
    models: {
      smart: { Provider: "cliprovider", Model: "claude-cli" },
      fast: { Provider: "glm", Model: "glm-5" },
    },
    providers: {
      cliprovider: {
        enabled: true,
        models: [{ id: "claude-cli", name: "claude-cli", contextWindow: 200000 }],
      },
      glm: {
        enabled: true,
        models: [{ id: "glm-5", name: "glm-5", contextWindow: 128000 }],
      },
    },
  });
}

test.beforeEach(async ({ page }) => {
  await setupMockWS(page);
  await page.route("/auth/check", fulfillAuthOk);
});

/** Opens the session and injects the two-model config. */
async function setupSessionAndConfig(
  page: import("@playwright/test").Page,
  sessionID: string,
  title: string
) {
  await page.goto("/");
  await sendMockWSMessage(page, {
    type: "sessions_list",
    payload: [makeSession({ ID: sessionID, Title: title })],
  });
  await sendMockWSMessage(page, { type: "config", payload: makeTwoModelConfig() });
  await expect(page.getByText(title).first()).toBeVisible({ timeout: 3000 });
  await page.getByText(title).first().click();
}

/** Browser-side: the payloads of the sent frames of the given type. */
function pickSentPayloads(type: string) {
  const sent = ((window as unknown) as Record<string, unknown>)["__wsSent"] as Array<{
    type: string;
    payload: unknown;
  }>;
  const payloads: Array<Record<string, unknown>> = [];
  for (const m of sent) {
    if (m.type === type) payloads.push(m.payload as Record<string, unknown>);
  }
  return payloads;
}

/** The payload of the last send_message frame the page sent. */
async function getLastSentMessage(page: import("@playwright/test").Page) {
  const payloads = await page.evaluate(pickSentPayloads, "send_message");
  return payloads[payloads.length - 1];
}

// ── Default model — no DB model set ──────────────────────────────────────────

test("default model: send_message has no overrides and response appears in chat", async ({ page }) => {
  await setupSessionAndConfig(page, "mc-def", "Default Chat");

  await page.locator('[data-test-id="chat-input-textarea"]').fill("hello");
  await page.locator('[data-test-id="chat-input-send-button"]').click();

  const sent = await waitForWSSend(page, "send_message");
  const payload = sent.payload as Record<string, unknown>;
  expect(payload.content).toBe("hello");
  // No model overrides — backend reads from session record in DB
  expect(payload.smartModel).toBeUndefined();
  expect(payload.fastModel).toBeUndefined();

  await sendMockWSMessage(page, {
    type: "message_created",
    payload: makeMessage({
      ID: "resp-def",
      SessionID: "mc-def",
      Role: "assistant",
      Parts: [{ type: "text", Text: "Hi there!" }],
      Model: "claude-cli",
      Provider: "cliprovider",
    }),
  });
  await expect(page.getByText("Hi there!")).toBeVisible({ timeout: 3000 });
});

// ── Switch large model, verify set_session_models + response visible ──────────

test("switching large model sends set_session_models and response appears in chat", async ({ page }) => {
  await setupSessionAndConfig(page, "mc-cli", "CLI Claude Chat");

  await expect(
    page.locator('[data-test-id="model-selector-smart"]')
  ).toBeVisible({ timeout: 3000 });
  await page.locator('[data-test-id="model-selector-smart"]').click();
  await page.locator('[data-test-id="model-dropdown"]').getByText("claude-cli").click();

  // Verify set_session_models was sent
  const modelsCmd = await waitForWSSend(page, "set_session_models");
  const mp = modelsCmd.payload as { smartModel: { provider: string; model: string } };
  expect(mp.smartModel).toEqual({ provider: "cliprovider", model: "claude-cli" });

  // Simulate server confirming session model update
  await sendMockWSMessage(page, {
    type: "session_updated",
    payload: makeSession({
      ID: "mc-cli",
      Title: "CLI Claude Chat",
      SmartModelProvider: "cliprovider",
      SmartModelID: "claude-cli",
    }),
  });

  await expect(
    page.locator('[data-test-id="model-selector-smart"]').filter({ hasText: "claude-cli" })
  ).toBeVisible({ timeout: 2000 });

  // Send a message — no override in payload
  await page.locator('[data-test-id="chat-input-textarea"]').fill("what model are you?");
  await page.locator('[data-test-id="chat-input-send-button"]').click();

  await waitForWSSend(page, "send_message");
  const payload = await getLastSentMessage(page);
  expect(payload.content).toBe("what model are you?");
  expect(payload.smartModel).toBeUndefined();

  // Simulate assistant response
  await sendMockWSMessage(page, {
    type: "message_created",
    payload: makeMessage({
      ID: "resp-cli",
      SessionID: "mc-cli",
      Role: "assistant",
      Parts: [{ type: "text", Text: "I am claude-cli." }],
      Model: "claude-cli",
      Provider: "cliprovider",
    }),
  });
  await expect(page.getByText("I am claude-cli.")).toBeVisible({ timeout: 3000 });
});

// ── Switch small model ────────────────────────────────────────────────────────

test("switching small model sends set_session_models and response appears in chat", async ({ page }) => {
  await setupSessionAndConfig(page, "mc-glm", "GLM Chat");

  await page.locator('[data-test-id="model-selector-fast"]').getByText("glm-5", { exact: true }).click();
  await page.locator('[data-test-id="model-dropdown"]').getByText("glm-5").click();

  const modelsCmd = await waitForWSSend(page, "set_session_models");
  const mp = modelsCmd.payload as { fastModel: { provider: string; model: string } };
  expect(mp.fastModel).toEqual({ provider: "glm", model: "glm-5" });

  await page.locator('[data-test-id="chat-input-textarea"]').fill("respond fast");
  await page.locator('[data-test-id="chat-input-send-button"]').click();

  await waitForWSSend(page, "send_message");
  const payload = await getLastSentMessage(page);
  expect(payload.content).toBe("respond fast");
  expect(payload.fastModel).toBeUndefined();

  await sendMockWSMessage(page, {
    type: "message_created",
    payload: makeMessage({
      ID: "resp-glm",
      SessionID: "mc-glm",
      Role: "assistant",
      Parts: [{ type: "text", Text: "GLM-5 response here." }],
      Model: "glm-5",
      Provider: "glm",
    }),
  });
  await expect(page.getByText("GLM-5 response here.")).toBeVisible({ timeout: 3000 });
});

/** Browser-side: true once at least two frames of the given type were sent. */
function hasTwoSentOfType(type: string) {
  const sent = ((window as unknown) as Record<string, unknown>)["__wsSent"] as Array<{
    type: string;
  }>;
  return sent.filter((m) => m.type === type).length >= 2;
}

// ── Switch between models mid-session ────────────────────────────────────────

test("switching model mid-session: set_session_models sent each time, no send_message override", async ({ page }) => {
  await setupSessionAndConfig(page, "mc-switch", "Mid-Session Switch");

  // First message — no model switch yet
  await page.locator('[data-test-id="chat-input-textarea"]').fill("first message");
  await page.locator('[data-test-id="chat-input-send-button"]').click();
  await waitForWSSend(page, "send_message");
  const first = await getLastSentMessage(page);
  expect(first.smartModel).toBeUndefined();

  await sendMockWSMessage(page, {
    type: "message_created",
    payload: makeMessage({
      ID: "r1",
      SessionID: "mc-switch",
      Role: "assistant",
      Parts: [{ type: "text", Text: "Reply one." }],
    }),
  });
  await expect(page.getByText("Reply one.")).toBeVisible({ timeout: 3000 });

  // Switch large model to glm-5
  await page.locator('[data-test-id="model-selector-smart"]').click();
  await page.locator('[data-test-id="model-dropdown"]').getByText("glm-5").click();
  await waitForWSSend(page, "set_session_models");

  // Second message — still no override in payload
  await page.locator('[data-test-id="chat-input-textarea"]').fill("second message");
  await page.locator('[data-test-id="chat-input-send-button"]').click();

  await page.waitForFunction(hasTwoSentOfType, "send_message", { timeout: 5000 });

  const second = await getLastSentMessage(page);
  expect(second.content).toBe("second message");
  expect(second.smartModel).toBeUndefined();

  await sendMockWSMessage(page, {
    type: "message_created",
    payload: makeMessage({
      ID: "r2",
      SessionID: "mc-switch",
      Role: "assistant",
      Parts: [{ type: "text", Text: "Reply two." }],
    }),
  });
  await expect(page.getByText("Reply two.")).toBeVisible({ timeout: 3000 });
});

test("unscoped correlated edit error stays with the originating session after switching", async ({ page }) => {
  await page.goto("/");
  await sendMockWSMessage(page, {
    type: "sessions_list",
    payload: [makeSession({ ID: "mc-edit-a", Title: "Edit Session A" }), makeSession({ ID: "mc-edit-b", Title: "Edit Session B" })],
  });
  await sendMockWSMessage(page, { type: "config", payload: makeTwoModelConfig() });
  await expect(page.getByText("Edit Session A").first()).toBeVisible({ timeout: 3000 });
  await page.getByText("Edit Session A").first().click();
  await sendMockWSMessage(page, {
    type: "message_created",
    payload: makeMessage({ ID: "edit-a-message", SessionID: "mc-edit-a", Role: "user", Parts: [{ type: "text", Text: "original" }] }),
  });
  const row = page.locator('.msg-row').first();
  await row.hover();
  await row.getByTitle('Edit').click();
  await row.locator('textarea').fill('edited text');
  await row.getByRole('button',{name:'Save',exact:true}).click();
  const edit = await waitForWSSend(page,'update_message_content');
  expect(edit.id).toBeTruthy();
  expect(edit.payload).toMatchObject({ sessionID: "mc-edit-a", content: "edited text" });
  const requestID = edit.id;
  await page.getByText("Edit Session B").first().click();
  await expect(page).toHaveURL(/#\/mc-edit-b$/);
  await sendMockWSMessage(page, { type: "error", id: requestID, error: "Edit failed", payload: null });
  await expect(page.getByText("Edit failed")).not.toBeVisible();
  await page.getByText("Edit Session A").first().click();
  await expect(page).toHaveURL(/#\/mc-edit-a$/);
  await sendMockWSMessage(page, {
    type: "message_created",
    payload: makeMessage({ ID: "edit-a-message", SessionID: "mc-edit-a", Role: "user", Parts: [{ type: "text", Text: "original" }] }),
  });
  await expect(page.locator('.msg-row').first().locator('textarea')).toHaveValue('edited text');
  await expect(page.locator('.msg-row').first().getByRole("alert")).toHaveText("Edit failed");
  await expect(page.locator(".chat-error-banner")).toHaveText(/Edit failed/);
  await page.getByText("Edit Session B").first().click();
  await expect(page).toHaveURL(/#\/mc-edit-b$/);
  await sendMockWSMessage(page, { type: "error", id: requestID, error: "Late edit failed", payload: null });
  await expect(page.locator(".chat-error-banner")).toHaveCount(0);
});

// ── Error banner ──────────────────────────────────────────────────────────────

test("agent error event shows inline error banner in chat", async ({ page }) => {
  await setupSessionAndConfig(page, "mc-err", "Error Test");

  await page.locator('[data-test-id="chat-input-textarea"]').fill("trigger error");
  await page.locator('[data-test-id="chat-input-send-button"]').click();
  await waitForWSSend(page, "send_message");

  await sendMockWSMessage(page, {
    type: "error",
    id: "err-1",
    payload: null,
  });

  // Error banner with ⚠ icon should appear in the chat area
  await expect(page.getByText("Unknown error")).toBeVisible({ timeout: 3000 });
});

test("error banner shows the error message text", async ({ page }) => {
  await setupSessionAndConfig(page, "mc-err-txt", "Error Text Test");

  await sendMockWSMessage(page, {
    type: "error",
    id: "err-2",
    error: "API rate limit exceeded",
    payload: null,
  });

  await expect(page.getByText("API rate limit exceeded")).toBeVisible({ timeout: 3000 });
});

test("error banner can be dismissed with × button", async ({ page }) => {
  await setupSessionAndConfig(page, "mc-err2", "Dismiss Test");

  await sendMockWSMessage(page, { type: "error" });
  await expect(page.getByText(/Unknown error/)).toBeVisible({ timeout: 3000 });

  // Click the dismiss button in the error banner
  await page.getByRole("button", { name: "Dismiss", exact: true }).click();
  await expect(page.getByText(/Unknown error/)).not.toBeVisible({ timeout: 2000 });
});

test("error banner persists until dismissed", async ({ page }) => {
  await setupMockWS(page);
  await page.route("/auth/check", fulfillAuthOk);
  await page.clock.install();
  await page.goto("/");
  await sendMockWSMessage(page, {
    type: "sessions_list",
    payload: [makeSession({ ID: "mc-err3", Title: "Auto Dismiss" })],
  });
  await sendMockWSMessage(page, { type: "config", payload: makeConfig() });
  await expect(page.getByText("Auto Dismiss").first()).toBeVisible({ timeout: 3000 });
  await page.getByText("Auto Dismiss").first().click();

  await sendMockWSMessage(page, { type: "error" });
  await expect(page.getByText("Unknown error")).toBeVisible({ timeout: 3000 });

  await page.clock.fastForward(9000);

  await expect(page.getByText("Unknown error")).toBeVisible({ timeout: 3000 });
});

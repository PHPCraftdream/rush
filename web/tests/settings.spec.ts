import { test, expect } from "@playwright/test";
import { setupMockWS } from "./helpers";
import { sendMockWSMessage } from "./helpers";
import { waitForWSSend } from "./helpers";
import { makeConfig } from "./helpers";
import { fulfillAuthOk, closeMockSocket, mockSocketIsOpen } from "./helpers";

/** Counts sent frames matching a message type. */
function countWSSends(type: string): number {
  const frames = (window as unknown as { __wsSent: Array<{ type: string }> }).__wsSent ?? [];
  return frames.filter((frame) => frame.type === type).length;
}

test.beforeEach(async ({ page }) => {
  await setupMockWS(page);
  await page.route("/auth/check", fulfillAuthOk);
});

/** Opens the header More menu. */
async function openMoreMenu(page: import("@playwright/test").Page) {
  await page.getByTestId("header-more-button").click();
  await expect(page.getByTestId("header-logs-button")).toBeVisible({ timeout: 2000 });
}

// ── Settings modal ─────────────────────────────────────────────────────────

test("Settings button opens settings modal", async ({ page }) => {
  await page.goto("/");
  await sendMockWSMessage(page, { type: "config", payload: makeConfig() });
  await openMoreMenu(page);
  await page.getByTestId("header-settings-button").click();
  await expect(page.getByTestId("settings-modal")).toBeVisible({ timeout: 3000 });
  await expect(page.getByTestId("settings-modal-header")).toContainText("Settings");
});

test("Settings modal closes on Escape", async ({ page }) => {
  await page.goto("/");
  await sendMockWSMessage(page, { type: "config", payload: makeConfig() });
  await openMoreMenu(page);
  await page.getByTestId("header-settings-button").click();
  await expect(page.getByTestId("settings-modal")).toBeVisible({ timeout: 2000 });
  await page.keyboard.press("Escape");
  await expect(page.getByTestId("settings-modal")).not.toBeVisible({ timeout: 2000 });
});

test("Settings modal closes on backdrop click", async ({ page }) => {
  await page.goto("/");
  await sendMockWSMessage(page, { type: "config", payload: makeConfig() });
  await openMoreMenu(page);
  await page.getByTestId("header-settings-button").click();
  await expect(page.getByTestId("settings-modal")).toBeVisible({ timeout: 2000 });
  await page.mouse.click(10, 10);
  await expect(page.getByTestId("settings-modal")).not.toBeVisible({ timeout: 2000 });
});

// ── Debug toggle ──────────────────────────────────────────────────────────

// Debug toggles have been moved to MCP/LSP settings modal, not main Settings modal

// ── Context paths ─────────────────────────────────────────────────────────

test("Context Paths section shows existing paths", async ({ page }) => {
  await page.goto("/");
  await sendMockWSMessage(page, {
    type: "config",
    payload: makeConfig({ contextPaths: ["docs/arch.md", ".cursorrules"] }),
  });
  await openMoreMenu(page);
  await page.getByTestId("header-settings-button").click();
  await expect(page.getByTestId("settings-section-context")).toBeVisible({ timeout: 2000 });
  await expect(page.getByTestId("settings-context-paths")).toContainText("docs/arch.md");
  await expect(page.getByTestId("settings-context-paths")).toContainText(".cursorrules");
});

test("Adding a context path sends add_context_path command", async ({ page }) => {
  await page.goto("/");
  await sendMockWSMessage(page, { type: "config", payload: makeConfig() });
  await openMoreMenu(page);
  await page.getByTestId("header-settings-button").click();
  await page.getByTestId("settings-context-paths-input").fill("myfile.md");
  await page.getByTestId("settings-context-paths-input").press("Enter");
  const msg = await waitForWSSend(page, "add_context_path");
  expect((msg.payload as Record<string, unknown>).path).toBe("myfile.md");
});

test("Removing a context path sends remove_context_path command", async ({ page }) => {
  await page.goto("/");
  await sendMockWSMessage(page, {
    type: "config",
    payload: makeConfig({ contextPaths: ["docs/arch.md"] }),
  });
  await openMoreMenu(page);
  await page.getByTestId("header-settings-button").click();
  await expect(page.getByTestId("settings-context-paths-item-0")).toContainText("docs/arch.md");
  await page.getByTestId("settings-context-paths-remove-0").click();
  const msg = await waitForWSSend(page, "remove_context_path");
  expect((msg.payload as Record<string, unknown>).path).toBe("docs/arch.md");
});

test("Offline context path add keeps its draft and reports the failed send", async ({ page }) => {
  // Breaking edit: clear the draft in PathList.add without the send result.
  await page.goto("/");
  await sendMockWSMessage(page, { type: "config", payload: makeConfig() });
  await openMoreMenu(page);
  await page.getByTestId("header-settings-button").click();
  await page.clock.install();
  await page.clock.pauseAt(new Date(Date.now() + 60_000));
  await page.evaluate(closeMockSocket);
  const input = page.getByTestId("settings-context-paths-input");
  await input.fill("docs/offline.md");
  await input.press("Enter");
  await expect(input).toHaveValue("docs/offline.md");
  await expect(page.getByTestId("settings-context-paths-error")).toContainText("Path was not changed");
  await page.clock.runFor(1_050);
  await page.clock.resume();
  await page.waitForFunction(mockSocketIsOpen, null, { timeout: 5000 });
  await input.press("Enter");
  await waitForWSSend(page, "add_context_path");
  expect(await page.evaluate(countWSSends, "add_context_path")).toBe(1);
  await sendMockWSMessage(page, { type: "config", payload: makeConfig({ contextPaths: ["docs/offline.md"] }) });
  await expect(page.getByTestId("settings-context-paths").getByText("docs/offline.md")).toHaveCount(1);
  await expect(input).toHaveValue("");
});

test("Offline context path removal keeps the configured path and reports the failed send", async ({ page }) => {
  // Breaking edit: ignore the result in PathList.onRemove.
  await page.goto("/");
  await sendMockWSMessage(page, { type: "config", payload: makeConfig({ contextPaths: ["docs/keep.md"] }) });
  await openMoreMenu(page);
  await page.getByTestId("header-settings-button").click();
  await page.clock.install();
  await page.clock.pauseAt(new Date(Date.now() + 60_000));
  await page.evaluate(closeMockSocket);
  await page.getByTestId("settings-context-paths-remove-0").click();
  await expect(page.getByTestId("settings-context-paths-item-0")).toContainText("docs/keep.md");
  await expect(page.getByTestId("settings-context-paths-error")).toContainText("Path was not changed");
  await page.clock.runFor(1_050);
  await page.clock.resume();
  await page.waitForFunction(mockSocketIsOpen, null, { timeout: 5000 });
  await page.getByTestId("settings-context-paths-remove-0").click();
  await waitForWSSend(page, "remove_context_path");
  expect(await page.evaluate(countWSSends, "remove_context_path")).toBe(1);
  await sendMockWSMessage(page, { type: "config", payload: makeConfig({ contextPaths: [] }) });
  await expect(page.getByTestId("settings-context-paths-item-0")).toHaveCount(0);
});

// ── Skills paths ──────────────────────────────────────────────────────────

test("Skills Paths section shows existing paths", async ({ page }) => {
  await page.goto("/");
  await sendMockWSMessage(page, {
    type: "config",
    payload: makeConfig({ skillsPaths: ["./my-skills"] }),
  });
  await openMoreMenu(page);
  await page.getByTestId("header-settings-button").click();
  await expect(page.getByTestId("settings-section-skills")).toBeVisible({ timeout: 2000 });
  await expect(page.getByTestId("settings-skills-paths")).toContainText("./my-skills");
});

test("Adding a skills path sends add_skills_path command", async ({ page }) => {
  await page.goto("/");
  await sendMockWSMessage(page, { type: "config", payload: makeConfig() });
  await openMoreMenu(page);
  await page.getByTestId("header-settings-button").click();
  await page.getByTestId("settings-skills-paths-input").fill("./new-skills");
  await page.getByTestId("settings-skills-paths-input").press("Enter");
  const msg = await waitForWSSend(page, "add_skills_path");
  expect((msg.payload as Record<string, unknown>).path).toBe("./new-skills");
});

test("Offline skills path add keeps its draft and reports the failed send", async ({ page }) => {
  // Breaking edit: clear the draft in PathList.add without the send result.
  await page.goto("/");
  await sendMockWSMessage(page, { type: "config", payload: makeConfig() });
  await openMoreMenu(page);
  await page.getByTestId("header-settings-button").click();
  await page.clock.install();
  await page.clock.pauseAt(new Date(Date.now() + 60_000));
  await page.evaluate(closeMockSocket);
  const input = page.getByTestId("settings-skills-paths-input");
  await input.fill("./offline-skills");
  await input.press("Enter");
  await expect(input).toHaveValue("./offline-skills");
  await expect(page.getByTestId("settings-skills-paths-error")).toContainText("Path was not changed");
  await page.clock.runFor(1_050);
  await page.clock.resume();
  await page.waitForFunction(mockSocketIsOpen, null, { timeout: 5000 });
  await input.press("Enter");
  await waitForWSSend(page, "add_skills_path");
  expect(await page.evaluate(countWSSends, "add_skills_path")).toBe(1);
  await sendMockWSMessage(page, { type: "config", payload: makeConfig({ skillsPaths: ["./offline-skills"] }) });
  await expect(page.getByTestId("settings-skills-paths").getByText("./offline-skills")).toHaveCount(1);
  await expect(input).toHaveValue("");
});

test("Offline skills path removal keeps the configured path and reports the failed send", async ({ page }) => {
  // Breaking edit: ignore the result in PathList.onRemove.
  await page.goto("/");
  await sendMockWSMessage(page, { type: "config", payload: makeConfig({ skillsPaths: ["./keep-skills"] }) });
  await openMoreMenu(page);
  await page.getByTestId("header-settings-button").click();
  await page.clock.install();
  await page.clock.pauseAt(new Date(Date.now() + 60_000));
  await page.evaluate(closeMockSocket);
  await page.getByTestId("settings-skills-paths-remove-0").click();
  await expect(page.getByTestId("settings-skills-paths-item-0")).toContainText("./keep-skills");
  await expect(page.getByTestId("settings-skills-paths-error")).toContainText("Path was not changed");
  await page.clock.runFor(1_050);
  await page.clock.resume();
  await page.waitForFunction(mockSocketIsOpen, null, { timeout: 5000 });
  await page.getByTestId("settings-skills-paths-remove-0").click();
  await waitForWSSend(page, "remove_skills_path");
  expect(await page.evaluate(countWSSends, "remove_skills_path")).toBe(1);
  await sendMockWSMessage(page, { type: "config", payload: makeConfig({ skillsPaths: [] }) });
  await expect(page.getByTestId("settings-skills-paths-item-0")).toHaveCount(0);
});

// ── Project initialization ────────────────────────────────────────────────

test("Initialize Project button sends initialize_project command", async ({ page }) => {
  await page.goto("/");
  await sendMockWSMessage(page, { type: "config", payload: makeConfig() });
  await openMoreMenu(page);
  await page.getByTestId("header-settings-button").click();
  await expect(page.getByTestId("settings-init-button")).toBeVisible({ timeout: 2000 });
  await page.getByTestId("settings-init-button").click();
  await waitForWSSend(page, "initialize_project");
});

// ── Providers modal ───────────────────────────────────────────────────────

test("Providers button opens providers modal", async ({ page }) => {
  await page.goto("/");
  await sendMockWSMessage(page, { type: "config", payload: makeConfig() });
  await openMoreMenu(page);
  await page.getByTestId("header-providers-button").click();
  await expect(page.getByTestId("providers-modal")).toBeVisible({ timeout: 3000 });
  // ProvidersModal.tsx's <h2> now reads "Providers" (with a "N provider(s)"
  // count subtitle below it) rather than "Custom Providers" — the modal
  // lists every configured provider (built-in + custom), not just custom
  // ones (see the "Show every configured provider" comment in source).
  await expect(page.getByTestId("providers-modal-header")).toContainText("Providers");
});

test("Providers modal shows custom providers", async ({ page }) => {
  await page.goto("/");
  await sendMockWSMessage(page, {
    type: "config",
    payload: makeConfig({
      providers: {
        anthropic: { name: "Anthropic", enabled: true, models: [] },
        ollama: {
          name: "Ollama",
          enabled: true,
          isCustom: true,
          baseUrl: "http://localhost:11434/v1/",
          type: "openai-compat",
          models: [{ id: "qwen3:30b", name: "Qwen 3 30B" }],
        },
      },
    }),
  });
  await openMoreMenu(page);
  await page.getByTestId("header-providers-button").click();
  await expect(page.getByTestId("providers-modal")).toBeVisible({ timeout: 3000 });
  await expect(page.getByTestId("providers-modal")).toContainText("Ollama");
});

test("Providers modal - add custom provider sends command", async ({ page }) => {
  await page.goto("/");
  await sendMockWSMessage(page, { type: "config", payload: makeConfig() });
  await openMoreMenu(page);
  await page.getByTestId("header-providers-button").click();
  await page.getByTestId("providers-modal-add").click();
  // Fill provider fields
  await page.getByPlaceholder("e.g. ollama", { exact: true }).fill("myollama");
  await page.getByPlaceholder("e.g. Ollama", { exact: true }).fill("My Ollama");
  await page.getByPlaceholder("e.g. http://localhost:11434/v1/").fill("http://localhost:11434/v1/");
  // Fill model fields (required for form validation)
  await page.getByPlaceholder("ID (e.g. qwen3:30b)").first().fill("model-id");
  await page.getByPlaceholder("Display name").first().fill("Model Name");
  await page.getByRole("button", { name: "Add Provider", exact: true }).click();
  const msg = await waitForWSSend(page, "add_custom_provider");
  const payload = msg.payload as Record<string, unknown>;
  expect(payload.id).toBe("myollama");
  expect(payload.baseUrl).toBe("http://localhost:11434/v1/");
});

test("Providers modal - remove custom provider sends command", async ({ page }) => {
  await page.goto("/");
  await sendMockWSMessage(page, {
    type: "config",
    payload: makeConfig({
      providers: {
        ollama: {
          name: "Ollama Local",
          enabled: true,
          isCustom: true,
          baseUrl: "http://localhost:11434/v1/",
          type: "openai-compat",
          models: [],
        },
      },
    }),
  });
  await openMoreMenu(page);
  await page.getByTestId("header-providers-button").click();
  await expect(page.getByTestId("providers-modal")).toContainText("Ollama Local", { timeout: 2000 });
  await page.getByTitle("Remove provider").click();
  // The confirm step is no longer a plain "Yes"/"Cancel" pair — it's a
  // scope picker ("Remove from: Global | Local | No") reflecting the
  // fork's global-vs-local config scoping (ProvidersModal.tsx). Either
  // scope calls removeCustomProvider(id, scope), which sends
  // remove_custom_provider; "Global" is the more common real-world choice.
  await page.getByTestId("provider-remove-global").click();
  const msg = await waitForWSSend(page, "remove_custom_provider");
  expect((msg.payload as Record<string, unknown>).id).toBe("ollama");
});

test("Offline provider removal keeps its scope prompt and reports the failed send", async ({ page }) => {
  // Breaking edit: close the prompt in ProviderRow.removeGlobal without the send result.
  await page.goto("/");
  await sendMockWSMessage(page, {
    type: "config",
    payload: makeConfig({
      providers: {
        ollama: {
          name: "Ollama",
          enabled: true,
          isCustom: true,
          baseUrl: "http://localhost:11434/v1/",
          type: "openai-compat",
          models: [],
        },
      },
    }),
  });
  await openMoreMenu(page);
  await page.getByTestId("header-providers-button").click();
  await page.getByTitle("Remove provider").click();
  await page.clock.install();
  await page.clock.pauseAt(new Date(Date.now() + 60_000));
  await page.evaluate(closeMockSocket);
  await page.getByTestId("provider-remove-global").click();
  await expect(page.getByTestId("provider-remove-global")).toBeVisible();
  await expect(page.getByRole("alert")).toContainText("Provider was not removed");
  await page.clock.runFor(1_050);
  await page.clock.resume();
  await page.waitForFunction(mockSocketIsOpen, null, { timeout: 5000 });
  await page.getByTestId("provider-remove-global").click();
  await waitForWSSend(page, "remove_custom_provider");
  expect(await page.evaluate(countWSSends, "remove_custom_provider")).toBe(1);
  await sendMockWSMessage(page, { type: "config", payload: makeConfig({ providers: {} }) });
  await expect(page.getByTitle("Remove provider")).toHaveCount(0);
});

// ── File attachments ──────────────────────────────────────────────────────

test("Attach files button is visible when session active", async ({ page }) => {
  await page.goto("/");
  await sendMockWSMessage(page, {
    type: "sessions_list",
    payload: [
      {
        ID: "s1",
        Title: "Test",
        MessageCount: 0,
        PromptTokens: 0,
        CompletionTokens: 0,
        Cost: 0,
        Todos: [],
        CreatedAt: 1700000000000,
        UpdatedAt: 1700000000000,
        ParentSessionID: "",
      },
    ],
  });
  await page.getByText("Test").first().click();
  await expect(page.getByTitle("Attach files")).toBeVisible({ timeout: 2000 });
});

/** Browser-side: drops a text file onto the composer drop area. */
function dropTextFileOnInput() {
  const dropArea = document.querySelector("div[class*='rounded-2xl'][class*='bg-base-overlay']");
  if (!dropArea) return;
  const file = new File(["hello"], "test.txt", { type: "text/plain" });
  const dt = new DataTransfer();
  dt.items.add(file);
  const ev = new DragEvent("drop", { dataTransfer: dt, bubbles: true });
  dropArea.dispatchEvent(ev);
}

test("File drop shows attachment badge", async ({ page }) => {
  await page.goto("/");
  await sendMockWSMessage(page, {
    type: "sessions_list",
    payload: [
      {
        ID: "s1",
        Title: "Attach Session",
        MessageCount: 0,
        PromptTokens: 0,
        CompletionTokens: 0,
        Cost: 0,
        Todos: [],
        CreatedAt: 1700000000000,
        UpdatedAt: 1700000000000,
        ParentSessionID: "",
      },
    ],
  });
  await page.getByText("Attach Session").first().click();
  // Simulate a file drop on the input area
  await page.evaluate(dropTextFileOnInput);
  await expect(page.getByText("test.txt")).toBeVisible({ timeout: 3000 });
});

// Mutation: drop the SettingsPasswordDialog from App, or do not send the typed
// password.
test("a locked settings change asks for the password and unlocks", async ({ page }) => {
  await page.goto("/");
  await sendMockWSMessage(page, { type: "config", payload: makeConfig() });
  const dialog = page.getByTestId("settings-password-dialog");
  await expect(dialog).toBeHidden();

  await sendMockWSMessage(page, {
    type: "error",
    id: "write-1",
    payload: { code: "settings_password_required" },
    error: "settings are locked: a password is required",
  });
  await expect(dialog).toBeVisible({ timeout: 3000 });
  await page.getByTestId("settings-password-input").fill("secret");
  await page.getByTestId("settings-password-submit").click();

  const unlock = await waitForWSSend(page, "unlock_settings", 3000);
  expect((unlock.payload as { password: string }).password).toBe("secret");
  await sendMockWSMessage(page, { type: "response", id: unlock.id, payload: { status: "ok" } });
  await expect(dialog).toBeHidden({ timeout: 3000 });
});

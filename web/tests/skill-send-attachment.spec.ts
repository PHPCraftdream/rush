// Regression coverage for task #698 item 2 — the skill send-now path must
// carry pending attachments on the send_message frame and clear the badge;
// sibling of the #679/#691 attachment coverage in attachment-send.spec.ts,
// which fixed every other send path (send/sendFast/interrupt/inject) but
// missed this one.

import { test, expect, Page } from "@playwright/test";
import { setupMockWS } from "./helpers";
import { sendMockWSMessage } from "./helpers";
import { waitForWSSend } from "./helpers";
import { clearWSSent } from "./helpers";
import { makeSession } from "./helpers";
import { makeMessage } from "./helpers";
import { fulfillAuthOk } from "./helpers";
import { makeConfig } from "./helpers";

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

/** Browser-side: drops a file onto the composer drop area. */
function dropFileOnComposer({ name: fileName, contents: fileContents }: { name: string; contents: string }) {
  const dropArea = document.querySelector("div[class*='rounded-2xl'][class*='bg-base-overlay']");
  if (!dropArea) throw new Error("composer drop area not found");
  const file = new File([fileContents], fileName, { type: "image/png" });
  const dt = new DataTransfer();
  dt.items.add(file);
  dropArea.dispatchEvent(new DragEvent("drop", { dataTransfer: dt, bubbles: true }));
}

/** Drop a file onto the composer and wait for its badge to appear. */
async function dropFile(page: Page, name: string, contents: string) {
  await page.evaluate(dropFileOnComposer, { name, contents });
  await expect(page.getByText(name).first()).toBeVisible({ timeout: 5000 });
}

/** Base64 of a UTF-8 string. */
function b64(s: string): string {
  return Buffer.from(s, "utf8").toString("base64");
}

/** The payload of a frame, or an empty object. */
function payloadOf(msg: { payload?: unknown }): Record<string, unknown> {
  return (msg.payload ?? {}) as Record<string, unknown>;
}

/** The attachments carried by a frame payload. */
function attachmentsOf(msg: { payload?: unknown }): { fileName: string; mimeType: string; data: string }[] {
  return ((payloadOf(msg).attachments ?? []) as { fileName: string; mimeType: string; data: string }[]);
}

const onlyA = {
  name: "only-a",
  description: "Project A skill",
  path: "project-a-skills/only-a",
  instructions: "PROJECT A INSTRUCTIONS",
};
const addedSkill = {
  name: "added-skill",
  description: "Newly discovered skill",
  path: "added-skills/added-skill",
  instructions: "NEW GLOBAL SKILL INSTRUCTIONS",
};

/** Answers the latest get_skills request with the given skills. */
async function answerSkills(page: Page, skills: (typeof onlyA)[]) {
  const request = await waitForWSSend(page, "get_skills");
  await sendMockWSMessage(page, { id: request.id, type: "skills", payload: { skills, paths: [] } });
}

// Breaking edit: skip the get_skills refresh when configured skills paths change.
test("a changed skills path refreshes the open settings and the slash menu", async ({ page }) => {
  await openSession(page, "skill-path-1", "Skills Path Refresh");
  await sendMockWSMessage(page, { type: "config", payload: makeConfig() });
  const input = page.getByTestId("chat-input-textarea");
  await expect(input).toBeEnabled();
  await clearWSSent(page);
  await page.getByTestId("header-more-button").click();
  await page.getByTestId("header-settings-button").click();
  const section = page.getByTestId("settings-skills-section");
  await answerSkills(page, [onlyA]);
  await expect(section).toContainText("Project A skill");

  const pathInput = page.getByTestId("settings-skills-paths-input");
  await pathInput.fill("added-skills");
  await pathInput.press("Enter");
  const addPath = await waitForWSSend(page, "add_skills_path");
  expect((addPath.payload as Record<string, unknown>).path).toBe("added-skills");
  await clearWSSent(page);
  await sendMockWSMessage(page, { type: "config", payload: makeConfig({ skillsPaths: ["added-skills"] }) });
  await answerSkills(page, [onlyA, addedSkill]);
  await expect(section).toContainText("Newly discovered skill");

  await page.getByTestId("settings-skills-paths-remove-0").click();
  await waitForWSSend(page, "remove_skills_path");
  await clearWSSent(page);
  await sendMockWSMessage(page, { type: "config", payload: makeConfig({ skillsPaths: [] }) });
  await answerSkills(page, [onlyA]);
  await expect(section).not.toContainText("Newly discovered skill");
  await expect(section).toContainText("Project A skill");

  await clearWSSent(page);
  await sendMockWSMessage(page, { type: "config", payload: makeConfig({ skillsPaths: ["added-skills"] }) });
  await answerSkills(page, [onlyA, addedSkill]);
  await page.keyboard.press("Escape");
  await expect(page.getByTestId("settings-modal")).not.toBeVisible();
  await input.fill("/added-skill");
  await expect(page.getByText("Newly discovered skill")).toBeVisible();
  await input.press("Enter");
  const message = await waitForWSSend(page, "send_message");
  expect((message.payload as Record<string, unknown>).content).toBe("NEW GLOBAL SKILL INSTRUCTIONS");
});

// Breaking edit: retain only the ambiguous skill name, not the chosen path/source.
test("same-name slash choice persists across messages", async ({ page }) => {
  await openSession(page, "skill-repeat-1", "Skill Repeat Selection");
  await sendMockWSMessage(page, {
    type: "skills",
    payload: {
      skills: [
        {
          name: "brief",
          description: "Global brief",
          path: "global/.claude/commands/brief.md",
          source: "claude",
          instructions: "GLOBAL BRIEF",
        },
        {
          name: "brief",
          description: "Project brief",
          path: ".rush/commands/brief.md",
          source: "rush",
          instructions: "PROJECT BRIEF",
        },
      ],
      paths: [],
    },
  });
  const input = page.getByTestId("chat-input-textarea");
  await input.fill("/brief");
  await expect(page.getByText("Project brief")).toBeVisible();
  await input.press("ArrowDown");
  await input.press("Enter");
  const first = await waitForWSSend(page, "send_message");
  expect((first.payload as Record<string, unknown>).content).toBe("PROJECT BRIEF");
  await sendMockWSMessage(page, {
    type: "agent_busy",
    payload: { SessionID: "skill-repeat-1", Busy: true },
  });
  await expect(page.getByRole("button", { name: "Stop", exact: true })).toBeVisible();
  await sendMockWSMessage(page, {
    type: "agent_busy",
    payload: { SessionID: "skill-repeat-1", Busy: false },
  });
  await expect(page.getByRole("button", { name: "Send", exact: true })).toBeVisible();
  await clearWSSent(page);
  await input.fill("/brief");
  await expect(page.getByText("Project brief")).toBeVisible();
  await input.press("Enter");
  const second = await waitForWSSend(page, "send_message");
  expect((second.payload as Record<string, unknown>).content).toBe("PROJECT BRIEF");
});

// Before slash dispatch insert: if (this.state.historyOpen && this.handleHistoryMenuKey(e)) return;
test("history menu cannot intercept Enter while slash menu is visible", async ({ page }) => {
  await openSession(page, "skill-history-1", "Skill History Menu");
  await sendMockWSMessage(page, {
    type: "messages_list",
    payload: {
      SessionID: "skill-history-1",
      Messages: [
        makeMessage({
          ID: "skill-history-prompt",
          SessionID: "skill-history-1",
          Role: "user",
          Origin: "web",
          HumanTyped: true,
          Parts: [{ type: "text", Text: "Earlier typed prompt" }],
        }),
      ],
      Watermark: 0,
    },
  });
  await expect(page.getByText("Earlier typed prompt")).toBeVisible();
  await sendMockWSMessage(page, {
    type: "skills",
    payload: {
      skills: [
        {
          name: "brief",
          description: "Project brief",
          path: ".rush/commands/brief.md",
          source: "rush",
          instructions: "PROJECT BRIEF",
        },
      ],
      paths: [],
    },
  });
  const input = page.getByTestId("chat-input-textarea");
  await page.getByTestId("chat-input-history-button").click();
  await expect(
    page.locator('button[title="Click to put this prompt back in the input"]'),
  ).toContainText("Earlier typed prompt");
  await input.fill("/brief");
  await expect(page.getByText("Project brief")).toBeVisible();
  await input.press("Enter");
  const message = await waitForWSSend(page, "send_message");
  expect((message.payload as Record<string, unknown>).content).toBe("PROJECT BRIEF");
});

test("skill send-now carries pending attachments and clears the badge", async ({ page }) => {
  await openSession(page, "skill-att-1", "Skill Attachment Test");

  // Send a skill with instructions — this will be the send_message content.
  await sendMockWSMessage(page, {
    type: "skills",
    payload: {
      skills: [
        {
          name: "review",
          description: "Run the full review checklist",
          path: "/review",
          instructions: "Run the full review checklist",
        },
      ],
    },
  });

  const contents = "screenshot data";
  await dropFile(page, "notes.png", contents);

  // Type "/review" to open the slash menu.
  await page.getByTestId("chat-input-textarea").pressSequentially("/review");

  // Wait for the menu item to appear.
  await expect(page.getByText("Run the full review checklist")).toBeVisible({ timeout: 5000 });

  // Press Enter to invoke the skill with sendNow=true.
  await page.getByTestId("chat-input-textarea").press("Enter");

  const msg = await waitForWSSend(page, "send_message");
  const payload = payloadOf(msg);
  expect(payload.content).toBe("Run the full review checklist");
  expect(attachmentsOf(msg)).toEqual([
    { fileName: "notes.png", mimeType: "image/png", data: b64(contents) },
  ]);

  // Badge clears because the attachment actually went out on the frame.
  await expect(page.getByText("notes.png")).toBeHidden();
});

test("skill without instructions falls back to the " +
  "/name command and still carries the attachment", async ({ page }) => {
  await openSession(page, "skill-att-2", "Skill Attachment No Instr");

  // Send a skill WITHOUT instructions — the content must be the command string.
  await sendMockWSMessage(page, {
    type: "skills",
    payload: {
      skills: [
        { name: "cleanup", description: "Clean up temp files", path: "/cleanup" },
      ],
    },
  });

  const contents = "cleanup data";
  await dropFile(page, "cleanup.png", contents);

  await page.getByTestId("chat-input-textarea").pressSequentially("/cleanup");
  await expect(page.getByText("Clean up temp files")).toBeVisible({ timeout: 5000 });
  await page.getByTestId("chat-input-textarea").press("Enter");

  const msg = await waitForWSSend(page, "send_message");
  const payload = payloadOf(msg);
  expect(payload.content).toBe("/cleanup");
  expect(attachmentsOf(msg)).toEqual([
    { fileName: "cleanup.png", mimeType: "image/png", data: b64(contents) },
  ]);

  await expect(page.getByText("cleanup.png")).toBeHidden();
});

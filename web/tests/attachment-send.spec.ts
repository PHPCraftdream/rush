import { test, expect, Page } from "@playwright/test";
import { setupMockWS } from "./helpers";
import { sendMockWSMessage } from "./helpers";
import { waitForWSSend } from "./helpers";
import { clearWSSent } from "./helpers";
import { makeSession } from "./helpers";
import { makeConfig } from "./helpers";
import { fulfillAuthOk } from "./helpers";

// Regression coverage for review F-1: attachments must ride on every send
// path, not just the idle Send. The idle test is the control that brackets
// the two defect paths (fast-send, queue-while-busy) the way the review's
// own harness did.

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

/**
 * Drop a file onto the composer (works whether the agent is busy or not)
 * and wait for its badge to appear.
 */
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

// ── Idle path (control — was already correct) ──────────────────────────────

test("file picker retains readable attachments when another file read fails", async ({ page }) => {
  await openSession(page, "att-partial", "Attach Partial");
  await page.evaluate(() => {
    const original = FileReader.prototype.readAsArrayBuffer;
    FileReader.prototype.readAsArrayBuffer = function (blob: Blob) {
      if ((blob as File).name === "bad.png") {
        this.dispatchEvent(new ProgressEvent("error"));
        return;
      }
      return original.call(this, blob);
    };
  });
  await page.locator('input[type="file"]').setInputFiles([
    { name: "good.png", mimeType: "image/png", buffer: Buffer.from("good") },
    { name: "bad.png", mimeType: "image/png", buffer: Buffer.from("bad") },
  ]);
  await expect(page.getByText("good.png")).toBeVisible();
  await expect(page.getByRole("alert")).toContainText("bad.png");
  await expect(page.locator('input[type="file"]')).toHaveValue("");
});

/** Opens two sessions, the first one selected. */
async function openTwoSessions(page: Page) {
  await page.goto("/");
  await sendMockWSMessage(page, {
    type: "sessions_list",
    payload: [makeSession({ ID: "own-a", Title: "Owner A" }), makeSession({ ID: "own-b", Title: "Owner B" })],
  });
  await page.getByText("Owner A").first().click();
  await expect(page.getByTestId("chat-input-textarea")).toBeEnabled({ timeout: 5000 });
}

// Mutation: in ChatInput.resetRecall leave `attachments` out of setState.
test("attachments stay with the session they were picked in", async ({ page }) => {
  await openTwoSessions(page);
  await dropFile(page, "only-a.png", "a");
  await page.getByText("Owner B").first().click();
  await expect(page.getByText("only-a.png")).toBeHidden();
  await page.getByTestId("chat-input-textarea").fill("for B");
  await page.getByTestId("chat-input-send-button").click();
  const msg = await waitForWSSend(page, "send_message");
  expect(payloadOf(msg).sessionID).toBe("own-b");
  expect(attachmentsOf(msg)).toEqual([]);
  await page.getByText("Owner A").first().click();
  await expect(page.getByText("only-a.png")).toBeVisible();
});

/** Browser-side: file reads wait until releaseFileReads runs. */
function holdFileReads() {
  const original = FileReader.prototype.readAsArrayBuffer;
  const held: [FileReader, Blob][] = [];
  FileReader.prototype.readAsArrayBuffer = function (blob: Blob) {
    held.push([this, blob]);
  };
  Object.assign(window, { __heldReads: held, __realRead: original });
}

/** Browser-side: lets the held reads finish. */
function releaseFileReads() {
  const { __heldReads, __realRead } = window as unknown as {
    __heldReads: [FileReader, Blob][];
    __realRead: (this: FileReader, blob: Blob) => void;
  };
  for (const [reader, blob] of __heldReads.splice(0)) __realRead.call(reader, blob);
}

// Mutation: drop the PendingReads check from canSubmit, or add a finished read to the open session.
test("a file still being read holds the send and lands in its own session", async ({ page }) => {
  await openTwoSessions(page);
  await page.evaluate(holdFileReads);
  await page.evaluate(dropFileOnComposer, { name: "slow.png", contents: "slow" });
  await expect(page.getByTestId("attachment-reading")).toBeVisible();
  const textarea = page.getByTestId("chat-input-textarea");
  await textarea.fill("typed meanwhile");
  await textarea.press("Enter");
  await expect(page.getByTestId("chat-input-send-button")).toBeDisabled();
  expect(await page.evaluate(countSentSendMessage)).toBe(0);
  await expect(textarea).toHaveValue("typed meanwhile");

  await page.getByText("Owner B").first().click();
  await expect(page.getByTestId("attachment-reading")).toBeHidden();
  await page.evaluate(releaseFileReads);
  await page.getByText("Owner A").first().click();
  await expect(page.getByText("slow.png")).toBeVisible();
  await expect(textarea).toHaveValue("typed meanwhile");
  await page.getByTestId("chat-input-send-button").click();
  const msg = await waitForWSSend(page, "send_message");
  expect(attachmentsOf(msg).map(fileNameOf)).toEqual(["slow.png"]);
});

/** Browser-side: how many send_message frames were sent. */
function countSentSendMessage() {
  const sent = (window as unknown as Record<string, unknown>)["__wsSent"] as { type: string }[];
  let count = 0;
  for (const frame of sent) {
    if (frame.type === "send_message") count += 1;
  }
  return count;
}

test("Enter while IME composition is active does not send", async ({ page }) => {
  await openSession(page, "att-ime", "Attach IME");
  const textarea = page.getByTestId("chat-input-textarea");
  await textarea.fill("composing text");
  await textarea.dispatchEvent("keydown", { key: "Enter", code: "Enter", keyCode: 13, isComposing: true });
  expect(await page.evaluate(countSentSendMessage)).toBe(0);
  await expect(textarea).toHaveValue("composing text");
});

test("idle send carries attachments in the send_message frame (control)", async ({ page }) => {
  await openSession(page, "att-idle", "Attach Idle");
  await dropFile(page, "screenshot.png", "hello");
  await page.getByTestId("chat-input-textarea").fill("look at this");
  await page.getByTestId("chat-input-send-button").click();

  const msg = await waitForWSSend(page, "send_message");
  const payload = payloadOf(msg);
  expect(payload.content).toBe("look at this");
  expect(attachmentsOf(msg)).toEqual([
    { fileName: "screenshot.png", mimeType: "image/png", data: b64("hello") },
  ]);
  // Badge clears only because the attachment actually went out.
  await expect(page.getByText("screenshot.png")).toBeHidden();
});

// ── Fast-send path ──────────────────────────────────────────────────────────

test("fast-send carries attachments alongside the model override", async ({ page }) => {
  await openSession(page, "att-fast", "Attach Fast");
  // Config provides models.fast, so the frame must ALSO keep smartModel.
  await sendMockWSMessage(page, { type: "config", payload: makeConfig() });
  await dropFile(page, "screenshot.png", "hello");
  await page.getByTestId("chat-input-textarea").fill("what is in this image?");
  await page.locator('button[title="Send with lightweight model"]').click();

  const msg = await waitForWSSend(page, "send_message");
  const payload = payloadOf(msg);
  expect(payload.smartModel).toEqual({ provider: "anthropic", model: "claude-haiku-4" });
  expect(attachmentsOf(msg)).toEqual([
    { fileName: "screenshot.png", mimeType: "image/png", data: b64("hello") },
  ]);
  // Badge clearing is honest now: the attachment is genuinely in the frame.
  await expect(page.getByText("screenshot.png")).toBeHidden();
});

// ── Queue-while-busy path ───────────────────────────────────────────────────

test("queued send carries its attachment on the flushed send", async ({ page }) => {
  await openSession(page, "att-q", "Attach Queue");
  await dropFile(page, "screenshot.png", "hello");
  await setBusy(page, "att-q", true);
  await page.getByTestId("chat-input-textarea").fill("look at this");
  await page.getByTestId("chat-input-send-button").click();
  // The badge clears at queue time: the attachment now belongs to the
  // queued message and will ride on the flush.
  await expect(page.getByText("screenshot.png")).toBeHidden();

  await clearWSSent(page);
  await setBusy(page, "att-q", false);
  const msg = await waitForWSSend(page, "send_message");
  const payload = payloadOf(msg);
  expect(payload.content).toBe("look at this");
  expect(attachmentsOf(msg)).toEqual([
    { fileName: "screenshot.png", mimeType: "image/png", data: b64("hello") },
  ]);
});

/** The file name of an attachment. */
function fileNameOf(a: { fileName: string }) {
  return a.fileName;
}

/** The base64 data of an attachment. */
function dataOf(a: { data: string }) {
  return a.data;
}

test("flush concatenates attachments from multiple queued messages in queue order", async ({ page }) => {
  await openSession(page, "att-q2", "Attach Queue2");
  await setBusy(page, "att-q2", true);

  await dropFile(page, "a.png", "hello");
  await page.getByTestId("chat-input-textarea").fill("first");
  await page.getByTestId("chat-input-send-button").click();
  await expect(page.getByText("a.png")).toBeHidden();

  await dropFile(page, "b.png", "world");
  await page.getByTestId("chat-input-textarea").fill("second");
  await page.getByTestId("chat-input-send-button").click();
  await expect(page.getByText("b.png")).toBeHidden();

  await clearWSSent(page);
  await setBusy(page, "att-q2", false);
  const msg = await waitForWSSend(page, "send_message");
  const payload = payloadOf(msg);
  expect(payload.content).toBe("first\n\nsecond");
  expect(attachmentsOf(msg).map(fileNameOf)).toEqual(["a.png", "b.png"]);
  expect(attachmentsOf(msg).map(dataOf)).toEqual([b64("hello"), b64("world")]);
});

// ── Interrupt / Inject fold queued attachments ──────────────────────────────

test("interrupt folds queued attachments into interrupt_and_send", async ({ page }) => {
  await openSession(page, "att-int", "Attach Interrupt");
  await setBusy(page, "att-int", true);

  await dropFile(page, "shot.png", "hello");
  await page.getByTestId("chat-input-textarea").fill("queued text");
  await page.getByTestId("chat-input-send-button").click();
  await expect(page.getByText("shot.png")).toBeHidden();

  await dropFile(page, "now.png", "world");
  await page.getByTestId("chat-input-textarea").fill("interrupt now");
  await page.getByTestId("chat-input-interrupt-button").click();

  const msg = await waitForWSSend(page, "interrupt_and_send");
  const payload = payloadOf(msg);
  expect(payload.content).toBe("queued text\n\ninterrupt now");
  expect(attachmentsOf(msg).map(fileNameOf)).toEqual(["shot.png", "now.png"]);
});

test("inject folds queued attachments into inject_message", async ({ page }) => {
  await openSession(page, "att-inj", "Attach Inject");
  await setBusy(page, "att-inj", true);

  await dropFile(page, "shot.png", "hello");
  await page.getByTestId("chat-input-textarea").fill("queued text");
  await page.getByTestId("chat-input-send-button").click();
  await expect(page.getByText("shot.png")).toBeHidden();

  await dropFile(page, "now.png", "world");
  await page.getByTestId("chat-input-textarea").fill("inject now");
  await page.getByTestId("chat-input-inject-button").click();

  const msg = await waitForWSSend(page, "inject_message");
  const payload = payloadOf(msg);
  expect(payload.content).toBe("queued text\n\ninject now");
  expect(attachmentsOf(msg).map(fileNameOf)).toEqual(["shot.png", "now.png"]);
});

// Enter on a focused dialog button must do what that button does.

import { test, expect, type Page } from "@playwright/test";
import { setupMockWS } from "./helpers";
import { sendMockWSMessage } from "./helpers";
import { waitForWSSend } from "./helpers";
import { makeSession } from "./helpers";
import { fulfillAuthOk } from "./helpers";

test.beforeEach(async ({ page }) => {
  await setupMockWS(page);
  await page.route("/auth/check", fulfillAuthOk);
});

/** Browser-side: how many delete_session frames the page has sent. */
function countDeletes() {
  const sent = (window as unknown as Record<string, unknown>).__wsSent as Array<{ type: string }>;
  let count = 0;
  for (const m of sent) if (m.type === "delete_session") count += 1;
  return count;
}

/** Opens the delete confirmation of one session. */
async function openDeleteDialog(page: Page) {
  await page.goto("/");
  await sendMockWSMessage(page, {
    type: "sessions_list",
    payload: [makeSession({ ID: "enter-die", Title: "Doomed" })],
  });
  await page.getByTestId("session-enter-die").hover();
  await page.getByTestId("session-delete-enter-die").click();
  await expect(page.getByTestId("confirm-dialog")).toBeVisible();
}

test("Enter on the focused Cancel button cancels without deleting", async ({ page }) => {
  await openDeleteDialog(page);
  await page.getByTestId("confirm-dialog").getByRole("button", { name: "Cancel" }).press("Enter");

  await expect(page.getByTestId("confirm-dialog")).toBeHidden();
  expect(await page.evaluate(countDeletes)).toBe(0);
});

test("Enter right after opening confirms once", async ({ page }) => {
  await openDeleteDialog(page);
  const confirm = page.getByTestId("confirm-dialog").getByRole("button", { name: "Delete", exact: true });
  await expect(confirm).toBeFocused();
  await page.keyboard.press("Enter");

  await waitForWSSend(page, "delete_session");
  expect(await page.evaluate(countDeletes)).toBe(1);
});

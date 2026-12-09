import { test, expect } from "@playwright/test";
import { setupMockWS } from "./helpers";
import { sendMockWSMessage } from "./helpers";
import { waitForWSSend } from "./helpers";
import { makeSession } from "./helpers";
import { makeConfig } from "./helpers";
import { fulfillAuthOk } from "./helpers";

test.beforeEach(async ({ page }) => {
  await setupMockWS(page);
  await page.route("/auth/check", fulfillAuthOk);
});
/** Opens the control session with its config injected. */
async function select(page: import("@playwright/test").Page) {
  await page.goto("/");
  await sendMockWSMessage(page, {
    type: "sessions_list",
    payload: [makeSession({ ID: "control-ui", Title: "Control UI" })],
  });
  await sendMockWSMessage(page, { type: "config", payload: makeConfig() });
  await page.getByText("Control UI").first().click();
}
/** Builds a running batch root owned by the given session. */
function mkRoot(rootID: string, ownerSessionID: string, nodes: object[]) {
  return {
    rootID,
    ownerSessionID,
    toolCallID: "",
    kind: "batch",
    taskKind: "",
    state: "running",
    cause: "",
    startedAt: 1,
    host: "alive",
    complete: true,
    counts: {
      pending: 0,
      starting: 0,
      running: 1,
      cancelling: 0,
      completed: 0,
      failed: 0,
      cancelled: 0,
      timed_out: 0,
      interrupted: 0,
      skipped: 0,
      active: 1,
    },
    delivery: { selected: 0, pending: 0, delivered: 0 },
    nodes,
  };
}
/** The batch-work tree payload with a parent task and a child batch root. */
function treePayload() {
  const node = { nodeID: "parent-task", parentID: "", kind: "task", taskKind: "parent task", toolCallID: "t", state: "running", cause: "", ordinal: 0, depth: 0, childSessionID: "child", host: "alive", outcomeCode: "", outcomeSummary: "", outcomeRef: "", noticeSelected: false };
  const child = { ...node, nodeID: "leaf", taskKind: "leaf task", childSessionID: "", heldQuestion: "Approve?", itemID: "diagnose", needs: ["check"], if: "failure()", decisionReason: "condition_false" };
  const addNode = { ...node, nodeID: "add-node", taskKind: "", kind: "batch", childSessionID: "" };
  return {
    v: 1,
    sessionID: "control-ui",
    complete: true,
    completions: [],
    roots: [mkRoot("root", "control-ui", [node]), mkRoot("child-root", "child", [child, addNode])],
  };
}
/** Opens the session, answers its batch-work request and shows the Batches tab. */
async function enterTree(page: import("@playwright/test").Page) {
  await select(page);
  const request = await waitForWSSend(page, "get_session_batch_work");
  await sendMockWSMessage(page, { type: "session_batch_work", id: request.id, payload: treePayload() });
  await page.getByTestId("live-work-tab-batches").click();
}

test("nested node controls carry its owning session and root; stop acceptance remains pending", async ({ page }) => {
  await enterTree(page);
  const node = page.locator('[data-batch-node="leaf"]');
  await node.getByRole("button", { name: "Stop leaf" }).click();
  const sent = await waitForWSSend(page, "batch_stop");
  expect(sent.payload).toMatchObject({ sessionID: "child", rootID: "child-root", nodeID: "leaf" });
  await sendMockWSMessage(page, { type: "batch_control_result", id: sent.id, payload: { sessionID: "child", rootID: "child-root", nodeID: "leaf", action: "batch_stop", result: "applied", ok: true, answerCode: "accepted" } });
  const statusReq = await waitForWSSend(page, "batch_status");
  await sendMockWSMessage(page, { type: "session_batch_work", id: statusReq.id, payload: treePayload() });
  await expect(node.getByRole("status")).toContainText(/accepted/i);
  await expect(node.getByTestId("batch-state")).toHaveText("running");
  await expect(node).toContainText("ID: diagnose");
  await expect(node).toContainText("Needs: check");
  await expect(node).toContainText("If: failure()");
  await expect(node).toContainText("Decision: condition_false");
});

/**
 * W258 partial-webmeta revert check.
 *
 * Reverting the partial-merge preservation in mergeNode/mergeRoots
 * (web/src/state/runtime/BatchWorkCarburetor.ts) — i.e. replacing the
 * omitted-field retention with wholesale replacement of the prior node by
 * the incoming one — must make the FIRST failing assertion be the first
 * `toContainText` below (the "ID: diagnose" check immediately after the
 * partial snapshot).
 */
test("partial same-node snapshots keep omitted itemID/needs/if/decisionReason; complete ones clear them", async ({ page }) => {
  await enterTree(page);
  const node = page.locator('[data-batch-node="leaf"]');
  // Complete snapshot already rendered the fields (treePayload's leaf).

  // Partial, same-node snapshot omitting itemID/needs/if/decisionReason.
  const partial = treePayload();
  partial.complete = false;
  const leaf = partial.roots[1].nodes[0];
  delete (leaf as Record<string, unknown>).itemID;
  delete (leaf as Record<string, unknown>).needs;
  delete (leaf as Record<string, unknown>).if;
  delete (leaf as Record<string, unknown>).decisionReason;
  (leaf as Record<string, unknown>).outcomeSummary = "partial applied";
  await sendMockWSMessage(page, { type: "session_batch_work", payload: partial });

  // The partial frame really replaced the node (a visible field it carries), and the omitted fields retain their previous values.
  await expect(node).toContainText("partial applied");
  await expect(node).toContainText("ID: diagnose");
  await expect(node).toContainText("Needs: check");
  await expect(node).toContainText("If: failure()");

  // A COMPLETE snapshot without the fields clears them (exact replacement).
  const cleared = treePayload();
  const clearLeaf = cleared.roots[1].nodes[0];
  delete (clearLeaf as Record<string, unknown>).itemID;
  delete (clearLeaf as Record<string, unknown>).needs;
  delete (clearLeaf as Record<string, unknown>).if;
  delete (clearLeaf as Record<string, unknown>).decisionReason;
  await sendMockWSMessage(page, { type: "session_batch_work", payload: cleared });
  await expect(node).not.toContainText("ID: diagnose");
  await expect(node).not.toContainText("Needs: check");
  await expect(node).not.toContainText("If: failure()");
  await expect(node).not.toContainText("Decision: condition_false");

  // A new decisionReason on the incoming snapshot wins, and survives a
  // subsequent partial omission.
  const readd = treePayload();
  const readdLeaf = readd.roots[1].nodes[0];
  (readdLeaf as Record<string, unknown>).decisionReason = "gate_opened";
  delete (readdLeaf as Record<string, unknown>).itemID;
  delete (readdLeaf as Record<string, unknown>).needs;
  delete (readdLeaf as Record<string, unknown>).if;
  await sendMockWSMessage(page, { type: "session_batch_work", payload: readd });
  await expect(node).toContainText("Decision: gate_opened");
  const again = treePayload();
  again.complete = false;
  const againLeaf = again.roots[1].nodes[0];
  delete (againLeaf as Record<string, unknown>).decisionReason;
  (againLeaf as Record<string, unknown>).outcomeSummary = "second partial applied";
  await sendMockWSMessage(page, { type: "session_batch_work", payload: again });
  await expect(node).toContainText("second partial applied");
  await expect(node).toContainText("Decision: gate_opened");
});

/** Browser-side: the types of all frames the page has sent. */
function readSentTypes() {
  const types: string[] = [];
  for (const frame of (window as unknown as { __wsSent: { type: string }[] }).__wsSent) {
    types.push(frame.type);
  }
  return types;
}

test("queued stop (no owner acknowledgement yet) stays pending, not accepted", async ({ page }) => {
  await enterTree(page);
  const node = page.locator('[data-batch-node="leaf"]');
  await node.getByRole("button", { name: "Stop leaf" }).click();
  const sent = await waitForWSSend(page, "batch_stop");
  await sendMockWSMessage(page, { type: "batch_control_result", id: sent.id, payload: { sessionID: "child", rootID: "child-root", nodeID: "leaf", action: "batch_stop", result: "queued", ok: true } });
  const statusReq = await waitForWSSend(page, "batch_status");
  await sendMockWSMessage(page, { type: "session_batch_work", id: statusReq.id, payload: treePayload() });
  await expect(node.getByRole("status")).toContainText("Stop pending owner acknowledgement");
  await expect(node.getByTestId("batch-state")).toHaveText("running");
});

test("output/add refusals are visible and Add sends only submitted valid JSON", async ({ page }) => {
  await enterTree(page);
  const node = page.locator('[data-batch-node="leaf"]');
  await node.getByRole("button", { name: "Output" }).click();
  let sent = await waitForWSSend(page, "batch_output");
  await sendMockWSMessage(page, { type: "batch_control_result", id: sent.id, payload: { sessionID: "child", rootID: "child-root", nodeID: "leaf", action: "batch_output", result: "output unavailable", ok: false } });
  await expect(node.getByRole("status")).toContainText("Refused: output unavailable");
  const addNode = page.locator('[data-batch-node="add-node"]');
  const input = addNode.getByRole("textbox", { name: "Items to add under add-node" });
  await input.fill("not json");
  await addNode.getByRole("button", { name: "Add", exact: true }).click();
  await expect(addNode.getByRole("status")).toContainText("JSON");
  const sentTypes = await page.evaluate(readSentTypes);
  expect(sentTypes).not.toContain("batch_add");
  await input.fill('[{"task":{"kind":"controlled","payload":{"tool":"view","input":{"file_path":"README.md"}},"id":"report","needs":["check"],"if":"success()"}}]');
  await addNode.getByRole("button", { name: "Add", exact: true }).click();
  sent = await waitForWSSend(page, "batch_add");
  expect(sent.payload).toMatchObject({
    sessionID: "child",
    rootID: "child-root",
    nodeID: "add-node",
    items: [{ task: { kind: "controlled", id: "report", needs: ["check"], if: "success()" } }],
  });
  await sendMockWSMessage(page, { type: "batch_control_result", id: sent.id, payload: { sessionID: "child", rootID: "child-root", nodeID: "add-node", action: "batch_add", result: "unsupported", ok: false } });
  await expect(addNode.getByRole("status")).toContainText("Refused: unsupported");
});

test("drain has independent busy state and refusal notice", async ({ page }) => {
  await enterTree(page);
  await page.getByRole("button", { name: "Drain" }).click();
  const sent = await waitForWSSend(page, "batch_drain");
  await expect(page.getByRole("button", { name: "Draining…" })).toBeDisabled();
  await sendMockWSMessage(page, {
    type: "batch_control_result",
    id: sent.id,
    payload: { sessionID: "control-ui", action: "batch_drain", result: "not supported", ok: false },
  });
  await expect(page.getByTestId("batch-tree-message")).toContainText("Refused: not supported");
  await expect(page.getByRole("button", { name: "Drain" })).toBeEnabled();
});

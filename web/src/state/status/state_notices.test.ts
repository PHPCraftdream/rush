// Native-Node tests for the notices store (update banner + agent errors).
import assert from "node:assert/strict";
import { test } from "node:test";
import { flush } from "@react-carburetor/core/testing";
import { NoticesCarburetor } from "./NoticesCarburetor.ts";
import type { INoticesState } from "./NoticesCarburetor.ts";

const fresh = (): NoticesCarburetor => new NoticesCarburetor({ updateAvailable: null, agentErrors: {} });
const selectAgentError = (state: INoticesState): string | null => state.agentErrors[""] ?? null;

test("setAgentError shows and clearAgentError dismisses without touching the update notice", () => {
  const store = fresh();
  store.setUpdateAvailable({ current: "1.0.0", latest: "1.1.0" });
  store.setAgentError("boom");
  assert.equal(store.getData().agentErrors[""], "boom");
  store.clearAgentError();
  assert.equal(store.getData().agentErrors[""], undefined);
  assert.deepEqual({ ...store.getData().updateAvailable }, { current: "1.0.0", latest: "1.1.0" });
});

test("agent errors are preserved by session", () => {
  const store = fresh();
  store.setAgentError("session one failed", "one");
  store.setAgentError("session two failed", "two");
  store.clearAgentError("one");
  assert.equal(store.getData().agentErrors["one"], undefined);
  assert.equal(store.getData().agentErrors["two"], "session two failed");
});

test("setUpdateAvailable stores the version pair and null removes it", () => {
  const store = fresh();
  assert.equal(store.getData().updateAvailable, null);
  store.setUpdateAvailable({ current: "1.0.0", latest: "2.0.0" });
  assert.equal(store.getData().updateAvailable?.latest, "2.0.0");
  store.setUpdateAvailable(null);
  assert.equal(store.getData().updateAvailable, null);
});

test("agent-error watchers see changes only; a later error replaces an earlier one", () => {
  const store = fresh();
  const seen: (string | null)[] = [];
  const stop = store.watch(selectAgentError, (next) => { seen.push(next); });
  try {
    store.setUpdateAvailable({ current: "1", latest: "2" });
    flush(store);
    store.setAgentError("first");
    flush(store);
    store.setAgentError("second");
    flush(store);
    store.clearAgentError();
    flush(store);
    store.clearAgentError();
    flush(store);
    assert.deepEqual(seen, ["first", "second", null]);
  } finally {
    stop();
  }
});

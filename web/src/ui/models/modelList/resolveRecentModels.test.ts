import assert from "node:assert/strict";
import test from "node:test";
import type { ModelItem } from "./modelListTypes.ts";
import { resolveRecentModels } from "./resolveRecentModels.ts";

const first: ModelItem = {
  key: "provider:::first",
  providerID: "provider",
  providerName: "Provider",
  providerType: "provider",
  modelID: "first",
  name: "First",
  contextWindow: 1000,
  enabled: true,
};
const second: ModelItem = {
  key: "provider:::second",
  providerID: "provider",
  providerName: "Provider",
  providerType: "provider",
  modelID: "second",
  name: "Second",
  contextWindow: 1000,
  enabled: true,
};

// Breaking edit: replace [...new Set(recentKeys)] with recentKeys.
test("recent model resolution drops duplicate keys without changing order", () => {
  assert.deepEqual(
    resolveRecentModels(
      ["provider:::second", "unknown:::model", "provider:::first", "provider:::second", "provider:::first"],
      [first, second],
    ),
    [second, first],
  );
});

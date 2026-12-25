// Native-Node tests for the small data stores: busy, selection, config, skills, signals, sitter.
import assert from "node:assert/strict";
import { test } from "node:test";
import { BusyCarburetor } from "./status/BusyCarburetor.ts";
import { ConfigCarburetor } from "./config/ConfigCarburetor.ts";
import { SelectionCarburetor } from "./transcript/SelectionCarburetor.ts";
import { SignalsCarburetor } from "./status/SignalsCarburetor.ts";
import { SitterCarburetor } from "./runtime/SitterCarburetor.ts";
import { SkillsCarburetor } from "./config/SkillsCarburetor.ts";
import type { SkillInfo } from "../domain/types.ts";

/** In-memory localStorage stand-in. */
class MemoryStorage {
  public readonly items = new Map<string, string>();

  /**
   * Reads an item.
   *
   * @param key - storage key
   */
  public getItem(key: string): string | null {
    return this.items.get(key) ?? null;
  }

  /**
   * Writes an item.
   *
   * @param key - storage key
   * @param value - the value
   */
  public setItem(key: string, value: string): void {
    this.items.set(key, value);
  }

  /**
   * Removes an item.
   *
   * @param key - storage key
   */
  public removeItem(key: string): void {
    this.items.delete(key);
  }

  /** Number of items. */
  public get length(): number {
    return this.items.size;
  }

  /**
   * The key at a position.
   *
   * @param index - position
   */
  public key(index: number): string | null {
    return [...this.items.keys()][index] ?? null;
  }
}

/**
 * Installs a fresh in-memory localStorage and returns it.
 */
const installStorage = (): MemoryStorage => {
  const storage = new MemoryStorage();
  (globalThis as unknown as { localStorage: MemoryStorage }).localStorage = storage;
  return storage;
};

test("busy: setBusy toggles one session, setBusySessions replaces, summarize flags are independent", () => {
  const store = new BusyCarburetor({ busySessions: [], summarizeQueued: [] });
  store.setBusy("a", true);
  store.setBusy("b", true);
  store.setBusy("a", true);
  assert.deepEqual(store.getData().busySessions, ["a", "b"]);
  store.setBusy("a", false);
  assert.equal(store.isBusy("a"), false);
  assert.equal(store.isBusy("b"), true);
  store.setSummarizeQueued("b", true);
  assert.deepEqual(store.getData().summarizeQueued, ["b"]);
  store.setBusySessions(new Set(["z"]));
  assert.deepEqual(store.getData().busySessions, ["z"]);
  assert.deepEqual(store.getData().summarizeQueued, ["b"]);
  store.setSummarizeQueued("b", false);
  assert.deepEqual(store.getData().summarizeQueued, []);
});

test("selection: toggle flips, selectAll only adds, clear empties", () => {
  const store = new SelectionCarburetor({ selectedMessageIDs: [] });
  store.toggle("a");
  store.toggle("b");
  store.toggle("a");
  assert.deepEqual(store.getData().selectedMessageIDs, ["b"]);
  store.selectAll(["b", "c", "d"]);
  assert.deepEqual(store.getData().selectedMessageIDs, ["b", "c", "d"]);
  store.clear();
  assert.deepEqual(store.getData().selectedMessageIDs, []);
});

test("config: trackRecent moves to front, dedupes and caps at five; removeRecent drops one", () => {
  const store = new ConfigCarburetor({ config: null, recent: { smart: [], fast: [], worker: [], reviewer: [] } });
  for (const key of ["a", "b", "c", "d", "e", "f"]) store.trackRecent("smart", key);
  assert.deepEqual(store.getData().recent.smart, ["f", "e", "d", "c", "b"]);
  store.trackRecent("smart", "c");
  assert.deepEqual(store.getData().recent.smart, ["c", "f", "e", "d", "b"]);
  store.removeRecent("smart", "e");
  assert.deepEqual(store.getData().recent.smart, ["c", "f", "d", "b"]);
  assert.deepEqual(store.getData().recent.fast, []);
  store.setRecent("fast", ["x"]);
  assert.deepEqual(store.getData().recent.fast, ["x"]);
});

test("skills: the last used skill is persisted to localStorage exactly as before", () => {
  const storage = installStorage();
  assert.equal(SkillsCarburetor.readStoredSkill(), "");
  const store = new SkillsCarburetor({ skills: [], lastUsedSkill: SkillsCarburetor.readStoredSkill() });
  store.setLastUsedSkill("review");
  assert.equal(store.getData().lastUsedSkill, "review");
  assert.equal(storage.getItem("rush_last_skill"), "review");
  assert.equal(SkillsCarburetor.readStoredSkill(), "review");
  store.setSkills([{ name: "review" } as unknown as SkillInfo]);
  assert.equal(store.getData().skills.length, 1);
});

test("signals: collapseAll ticks the counter and every expand request gets a fresh nonce", () => {
  const store = new SignalsCarburetor({ collapseAllNonce: 0, expandToolCallRequest: null });
  store.collapseAll();
  store.collapseAll();
  assert.equal(store.getData().collapseAllNonce, 2);
  store.requestExpandToolCall("tc1");
  const first = store.getData().expandToolCallRequest;
  store.requestExpandToolCall("tc1");
  const second = store.getData().expandToolCallRequest;
  assert.equal(first?.toolCallID, "tc1");
  assert.equal(second?.nonce, (first?.nonce ?? 0) + 1);
});

test("sitter: each session is saved under its own key and a stop forgets only that one", () => {
  const storage = installStorage();
  const tabA = new SitterCarburetor({ sitter: { running: false } });
  const tabB = new SitterCarburetor({ sitter: { running: false } });
  tabA.setStatus({ running: true, sessionID: "s1", intervalMin: 5 });
  tabB.setStatus({ running: true, sessionID: "s2", intervalMin: 7 });
  assert.equal(SitterCarburetor.takeSaved("s1")?.intervalMin, 5);
  assert.equal(SitterCarburetor.takeSaved("s2")?.intervalMin, 7);
  tabB.setStatus({ running: false });
  assert.equal(storage.getItem("rushSitter:s2"), null);
  assert.equal(SitterCarburetor.readSaved("s1")?.intervalMin, 5);
  // A shown session without a sitter falls back to a saved one.
  assert.equal(SitterCarburetor.takeSaved("s3")?.sessionID, "s1");
});

test("sitter: the former single key moves to its session once and never overwrites it", () => {
  const storage = installStorage();
  storage.setItem("rushSitter", JSON.stringify({ sessionID: "s1", intervalMin: 3 }));
  assert.equal(SitterCarburetor.takeSaved(null)?.sessionID, "s1");
  assert.equal(storage.getItem("rushSitter"), null);
  assert.equal(SitterCarburetor.readSaved("s1")?.intervalMin, 3);
  storage.setItem("rushSitter", JSON.stringify({ sessionID: "s1", intervalMin: 9 }));
  assert.equal(SitterCarburetor.takeSaved("s1")?.intervalMin, 3);
  assert.equal(storage.getItem("rushSitter"), null);
});

test("sitter: damaged entries are removed and leave the others alone", () => {
  const storage = installStorage();
  storage.setItem("rushSitter", "{not json");
  storage.setItem("rushSitter:bad", "{not json");
  storage.setItem("rushSitter:null", "null");
  storage.setItem("rushSitter:ok", JSON.stringify({ intervalMin: 2, savedAt: Date.now() }));
  assert.equal(SitterCarburetor.takeSaved("bad")?.sessionID, "ok");
  assert.deepEqual([...storage.items.keys()], ["rushSitter:ok"]);
});

test("sitter: keys untouched for over a week are dropped, and a deleted session's at once", () => {
  const storage = installStorage();
  const old = Date.now() - 8 * 24 * 60 * 60 * 1000;
  storage.setItem("rushSitter:gone", JSON.stringify({ intervalMin: 2, savedAt: old }));
  storage.setItem("rushSitterNudge:gone", String(old));
  storage.setItem("rushSitterOff:gone", String(old));
  storage.setItem("rush_last_skill", "review");
  assert.equal(SitterCarburetor.takeSaved("gone"), null);
  assert.deepEqual([...storage.items.keys()], ["rush_last_skill"]);
  storage.setItem("rushSitter:del", JSON.stringify({ intervalMin: 2, savedAt: Date.now() }));
  SitterCarburetor.claimNudge("del", 1000);
  SitterCarburetor.announceOff("del");
  SitterCarburetor.forget("del");
  assert.deepEqual([...storage.items.keys()], ["rush_last_skill"]);
});

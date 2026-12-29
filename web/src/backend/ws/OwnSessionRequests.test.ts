import assert from "node:assert/strict";
import { test } from "node:test";
import type { Session } from "../../domain/types.ts";
import { OwnSessionRequests } from "./OwnSessionRequests.ts";

const session = (ID: string, Title: string): Session => ({ ID, Title } as Session);
const harness = (now?: () => number) => {
  const calls: Array<[string, unknown, string | undefined]> = [];
  const requests = new OwnSessionRequests((type, payload, id) => {
    calls.push([type, payload, id]);
    return true;
  }, now);
  return { requests, calls };
};

test("activates correlated creates in either event order and only once", () => {
  // Break: a missing correlation order branch or claimed guard fails.
  const { requests: broadcastFirst, calls } = harness();
  broadcastFirst.create();
  const firstID = calls.at(-1)?.[2];
  assert.equal(broadcastFirst.observe(session("first", "New Session"), true), undefined);
  assert.equal(broadcastFirst.created(firstID, "first", true)?.ID, "first");

  const { requests: responseFirst, calls: responseCalls } = harness();
  responseFirst.create();
  const secondID = responseCalls.at(-1)?.[2];
  assert.equal(responseFirst.created(secondID, "second", true), undefined);
  assert.equal(responseFirst.observe(session("second", "New Session"), true)?.ID, "second");
  assert.equal(responseFirst.observe(session("second", "New Session"), true), undefined);
});

test("does not claim a same-title foreign session", () => {
  // Break: title-only matching despite correlation capability fails.
  const { requests, calls } = harness();
  requests.create();
  const id = calls[0][2];
  requests.observe(session("foreign", "New Session"), true);
  assert.equal(requests.created(id, "own", true), undefined);
  assert.equal(requests.observe(session("own", "New Session"), true)?.ID, "own");
});

test("uses title matching only for unmarked legacy broadcasts", () => {
  // Break: removing the legacy fallback fails.
  const { requests } = harness();
  requests.create();
  assert.equal(requests.observe(session("legacy", "New Session"), false)?.ID, "legacy");
});

test("preserves refusal, disconnect clearing and expiry", () => {
  // Break: removing any lifecycle cleanup path fails.
  let now = 1000;
  const { requests, calls } = harness(() => now);
  requests.create();
  const refused = calls[0][2];
  requests.refuse(refused);
  assert.equal(requests.observe(session("refused", "New Session"), false), undefined);
  requests.create();
  now = 31001;
  assert.equal(requests.observe(session("expired", "New Session"), false), undefined);
});

test("clears correlation capability on disconnect and restores legacy title fallback", () => {
  // Break: retaining correlation capability across clear fails.
  const { requests, calls } = harness();
  requests.create();
  const id = calls.at(-1)?.[2];
  requests.observe(session("foreign", "New Session"), true);
  requests.clear();
  requests.create();
  assert.equal(requests.created(id, "stale", true), undefined);
  assert.equal(requests.observe(session("legacy", "New Session"), false)?.ID, "legacy");
});

test("retains the matching broadcast despite more than 32 foreign broadcasts", () => {
  // Break: evicting a still-pending broadcast fails.
  const { requests, calls } = harness();
  requests.create();
  const id = calls[0][2];
  requests.observe(session("own", "New Session"), true);
  for (let index = 0; index < 40; index += 1) requests.observe(session(`foreign-${index}`, "Other"), true);
  assert.equal(requests.created(id, "own", true)?.ID, "own");
});

test("keeps received broadcasts only while a request is pending", () => {
  // Break: retaining a broadcast after refusal can satisfy a later request.
  const { requests, calls } = harness();
  requests.create();
  const id = calls[0][2];
  requests.observe(session("late", "New Session"), true);
  requests.refuse(id);
  requests.create();
  assert.equal(requests.created(calls.at(-1)?.[2], "late", true), undefined);
});

test("marks a request capable even when its broadcast arrived first", () => {
  // Break: matching before the response assigns the request session fails.
  const { requests, calls } = harness();
  requests.fork("source", "shared");
  const id = calls[0][2];
  requests.observe(session("foreign", "shared"), true);
  requests.observe(session("fork", "shared"), true);
  assert.equal(requests.created(id, "fork", true)?.ID, "fork");
});

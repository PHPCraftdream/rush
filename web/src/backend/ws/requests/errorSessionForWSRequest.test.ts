import assert from "node:assert/strict";
import { test } from "node:test";
import { requestSessions } from "./requestSessions.ts";
import { errorSessionForWSRequest } from "./errorSessionForWSRequest.ts";
import { correlateSession } from "./correlateSession.ts";

test("correlated request scope wins over an unrelated error payload session", () => {
  const id = "session-request-current";
  requestSessions.set(id, "request-session");
  try {
    assert.equal(errorSessionForWSRequest(id, "other-session"), "request-session");
  } finally {
    requestSessions.delete(id);
  }
});

test("late edit and delete errors route to their original sessions", () => {
  for (const requestType of ["edit", "delete"]) {
    const id = `session-request-${requestType}`;
    const requestSessionID = `${requestType}-session`;
    requestSessions.set(id, requestSessionID);
    try {
      assert.equal(errorSessionForWSRequest(id, undefined), requestSessionID);
    } finally {
      requestSessions.delete(id);
    }
  }
});

test("server-provided session is used without correlated request scope", () => {
  assert.equal(errorSessionForWSRequest("request-without-session", "server-session"), "server-session");
});

test("orphaned session request errors without payload are ignored", () => {
  assert.equal(errorSessionForWSRequest("session-request-expired", undefined), undefined);
});

test("uncorrelated global errors retain an empty session id", () => {
  assert.equal(errorSessionForWSRequest(undefined, undefined), "");
});

test("every session frame is correlated, with or without an id of its own", () => {
  const fresh = correlateSession(undefined, { sessionID: "session-a" });
  const kept = correlateSession("plain-id", { sessionID: "session-b" });
  try {
    assert.equal(errorSessionForWSRequest(fresh, undefined), "session-a");
    assert.equal(kept, "plain-id");
    assert.equal(errorSessionForWSRequest(kept, undefined), "session-b");
    assert.equal(correlateSession(undefined, { title: "no session" }), undefined);
  } finally {
    requestSessions.delete(fresh!);
    requestSessions.delete(kept!);
  }
});

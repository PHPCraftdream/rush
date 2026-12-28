// Native-Node tests for the tab's settings-lock flow. Each test names the one
// production change that breaks it.
import assert from "node:assert/strict";
import { test } from "node:test";
import { UnlockFlow } from "./UnlockFlow.ts";

interface Harness {
  flow: UnlockFlow;
  sent: Array<{ password: string; id: string }>;
  prompts: Array<{ open: boolean; error: string }>;
}

const harness = (): Harness => {
  const sent: Harness["sent"] = [];
  const prompts: Harness["prompts"] = [];
  const flow = new UnlockFlow(
    (password, id) => sent.push({ password, id }) > 0,
    (open, error) => prompts.push({ open, error }),
  );
  return { flow, sent, prompts };
};

const passwordOf = (frame: { password: string }): string => frame.password;

const refusal = (code: string, id?: string) => ({ type: "error", id, payload: { code } });

// Mutation: ignore the required code.
test("a refused change asks for the password", () => {
  const h = harness();
  h.flow.receive(refusal("settings_password_required", "any"));
  assert.deepEqual(h.prompts, [{ open: true, error: "" }]);
});

// Mutation: open the prompt on any error.
test("another error leaves the prompt closed", () => {
  const h = harness();
  h.flow.receive({ type: "error", id: "x", payload: { code: "other" } });
  assert.deepEqual(h.prompts, []);
});

// Mutation: do not keep the password after the server accepted it.
test("an accepted password closes the prompt and is proved again after a reconnect", () => {
  const h = harness();
  h.flow.submit("secret");
  h.flow.receive({ type: "response", id: h.sent[0].id });
  assert.deepEqual(h.prompts, [{ open: false, error: "" }]);
  h.flow.reconnected();
  assert.deepEqual(h.sent.map(passwordOf), ["secret", "secret"]);
});

// Mutation: keep the password before the server answered.
test("an unanswered password is not replayed", () => {
  const h = harness();
  h.flow.submit("secret");
  h.flow.reconnected();
  assert.equal(h.sent.length, 1);
});

// Mutation: keep the password after the server called it wrong.
test("a wrong password is shown as wrong and forgotten", () => {
  const h = harness();
  h.flow.submit("secret");
  h.flow.receive({ type: "response", id: h.sent[0].id });
  h.flow.receive(refusal("settings_password_wrong", "a-later-write"));
  assert.deepEqual(h.prompts.at(-1), { open: true, error: "Wrong password." });
  h.flow.reconnected();
  assert.equal(h.sent.length, 1, "a password the server refused is not sent again");
});

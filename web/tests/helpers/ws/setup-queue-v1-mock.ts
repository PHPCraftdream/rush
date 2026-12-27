import type { Page } from "@playwright/test";
import type { QueueBackend } from "./queue-backend";

/**
 * Opt-in wiring: binds one page to the shared v1 queue backend on top of an
 * already-installed setupMockWS base (no second base init script).
 *
 * The backend survives reload and is shared across tabs; its replies, hints
 * and errors come back through the mock socket's onmessage. A fresh document
 * drops the sticky per-connection negotiation, like the real handshake.
 */
export async function attachQueueV1Mock(page: Page, backend: QueueBackend) {
  await page.exposeFunction("__queueServerFrame", makeFrameSink(backend, page));
  backend.attach(page, makeDeliverer(page));
  await page.addInitScript(`
    window.__queueV1Hook = function(data) {
      try {
        var frame = JSON.parse(data);
        if (String(frame.type).indexOf('queue_') === 0) window.__queueServerFrame(data);
      } catch (e) {}
    };
  `);
  await backend.receive(page, JSON.stringify({ type: "__reopen" }));
}

/** Returns the client→server sink bound to one page and backend. */
function makeFrameSink(backend: QueueBackend, page: Page) {
  return (json: string) => backend.receive(page, json);
}

/** Returns the server→client dispatcher for one page. */
function makeDeliverer(page: Page) {
  return (json: string) => deliverToMockSocket(page, json);
}

/** Delivers one serialized server frame to the page mock socket. */
async function deliverToMockSocket(page: Page, json: string) {
  await page.evaluate(deliverInPage, json);
}

/** Browser-side: hands the frame to the live mock socket onmessage. */
function deliverInPage(q: string) {
  const w = (window as unknown) as Record<string, unknown>;
  const mock = w["__mockWS"] as { onmessage: ((ev: MessageEvent) => void) | null } | null;
  if (!mock || !mock.onmessage) throw new Error("queue mock socket not ready");
  mock.onmessage(new MessageEvent("message", { data: q }));
}

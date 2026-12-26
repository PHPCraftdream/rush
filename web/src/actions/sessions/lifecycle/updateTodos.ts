import { wsRequest } from "../../../backend/ws/requests/wsRequest";
import { sessionsCarburetor } from "../../../state/sessions/sessions";
import { logClientEvent } from "../../../backend/telemetry/logClientEvent";
import type { Todo } from "../../../domain/types";

const todoSummary = (t: Todo): { content: string; status: string } => ({ content: t.content, status: t.status });

const replacementsInFlight = new Set<string>();

/** Sends a correlated todo update; callers decide when optimistic UI may close. */
export async function updateTodos(sessionID: string, todos: Todo[]): Promise<void> {
  if (replacementsInFlight.has(sessionID)) throw new Error("A task update is already in progress.");
  replacementsInFlight.add(sessionID);
  try {
    logClientEvent("update_todos", { sessionID, count: todos.length, todos: todos.map(todoSummary) });
    await wsRequest("update_todos", { sessionID, todos });
    sessionsCarburetor.patchSession(sessionID, { Todos: todos });
  } finally {
    replacementsInFlight.delete(sessionID);
  }
}

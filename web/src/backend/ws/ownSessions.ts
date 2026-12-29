import { ws } from "./client";
import { OwnSessionRequests } from "./OwnSessionRequests";

/** The tab's pending session requests. */
export const ownSessions = new OwnSessionRequests((type, payload, id) => ws.send(type, payload, id));

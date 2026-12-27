/** The five kinds of tracked legacy work a session can hold (plan §5.4). */
export interface LegacyGateInputs {
  /** Tab-local queued rows, incl. retained failureState rows. */
  queued: boolean;
  /** Unconfirmed deliveries (a pong does not settle). */
  unconfirmed: boolean;
  /** Frames parked in the offline outbox. */
  parked: boolean;
  /** Sent frames still awaiting settlement. */
  inflight: boolean;
  /** An explicit-id user-send request still taken. */
  taken: boolean;
}

/** The tab-local queue store seam the collector reads. */
export interface IGateQueueStore {
  hasQueued(sessionID: string): boolean;
}

/** The delivery store seam the collector reads. */
export interface IGateDeliveryStore {
  getData(): { unconfirmed: ReadonlyArray<{ sessionID: string }> };
}

/** The transport seam the collector reads. */
export interface IGateWS {
  outboxSessionIDs(): readonly string[];
  inflightSessionIDs(): readonly string[];
}

/** The user-send request tracker seam the collector reads. */
export interface IGateRequestTracker {
  sessions(): readonly string[];
}

/** Everything the real collector needs; production wiring lives in trackedLegacy.ts. */
export interface LegacyGateDeps {
  queue: IGateQueueStore;
  delivery: IGateDeliveryStore;
  ws: IGateWS;
  requests: IGateRequestTracker;
}

/** The flush seam behind the two idle-flush decisions. */
export interface IdleFlushDeps {
  /** Whether the server queue owns the session (§5.4): owned sessions never legacy-drain. */
  owns(sessionID: string): boolean;
  /** Drains the legacy queue as one combined message. */
  flush(sessionID: string): void;
}

/** The sessions_list row subset the row decision reads. */
export interface IdleFlushRow {
  ID: string;
  AgentBusy?: boolean;
}

/**
 * The tracked-legacy cutover gate (plan §5.4), one exported object: the real
 * collector over injected store/ws seams, the pure work check, and both
 * production idle-flush decisions useWS invokes — a server-queue-owned session
 * is suppressed on both paths; only an idle legacy session drains its queue.
 */
export const legacyGate = {
  /**
   * Collects the session's tracked legacy work from the real stores.
   *
   * @param deps - the stores and transport to read
   * @param sessionID - the session to check
   */
  collect(deps: LegacyGateDeps, sessionID: string): LegacyGateInputs {
    return {
      queued: deps.queue.hasQueued(sessionID),
      unconfirmed: deps.delivery.getData().unconfirmed.some((m) => m.sessionID === sessionID),
      parked: deps.ws.outboxSessionIDs().includes(sessionID),
      inflight: deps.ws.inflightSessionIDs().includes(sessionID),
      taken: deps.requests.sessions().includes(sessionID),
    };
  },
  /**
   * Whether any tracked legacy work blocks the session's cutover.
   *
   * @param inputs - which kinds of legacy work the session holds
   */
  hasWork(inputs: LegacyGateInputs): boolean {
    return inputs.queued || inputs.unconfirmed || inputs.parked || inputs.inflight || inputs.taken;
  },
  /**
   * A sessions_list row arrived: flush on busy=false unless server-owned.
   *
   * @param row - the list row
   * @param deps - ownership and flush seams
   * @returns whether the queue was flushed
   */
  onSessionsListRow(row: IdleFlushRow, deps: IdleFlushDeps): boolean {
    if (row.AgentBusy === undefined) return false;
    if (row.AgentBusy || deps.owns(row.ID)) return false;
    deps.flush(row.ID);
    return true;
  },
  /**
   * An agent_busy frame arrived: flush on busy=false unless server-owned.
   *
   * @param sessionID - the session the frame is about
   * @param busy - the new busy flag
   * @param deps - ownership and flush seams
   * @returns whether the queue was flushed
   */
  onAgentBusyFrame(sessionID: string, busy: boolean, deps: IdleFlushDeps): boolean {
    if (busy || deps.owns(sessionID)) return false;
    deps.flush(sessionID);
    return true;
  },
};

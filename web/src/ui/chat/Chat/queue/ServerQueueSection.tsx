import { AntiHookComponent, bind } from "@react-carburetor/core";
import type { TReadonly } from "@react-carburetor/core";
import { RotateCcw, X } from "lucide-react";
import { queueSignal, serverQueue } from "../../../../state/queue/live";
import type { QueueView, WireAttachment } from "../../../../state/queue/client/queueClient";
import { isPermanentRefusal } from "../../../../state/queue/client/wire";
import { ServerQueueItem } from "./ServerQueueItem";

/** Props of the server-owned queue section. */
interface IServerQueueSectionProps {
  sessionID: string;
}

/**
 * A rejected draft is recoverable: re-enqueue it (attachments ride along)
 * and dismiss the rejection once it is back in the queue. One the server can
 * never accept goes back into the composer to be changed.
 *
 * @param sid - the session id
 * @param entry - the rejected draft
 */
const recover = (
  sid: string,
  entry: TReadonly<QueueView["rejected"][number]>,
): void => {
  if (
    entry.uncertain === true &&
    !window.confirm("Its last outcome was uncertain — recovering may duplicate it. Recover?")
  ) {
    return;
  }
  if (isPermanentRefusal(entry.refusal)) {
    serverQueue.restoreDraft(sid, entry.id);
    return;
  }
  if (serverQueue.enqueue(sid, entry.content, entry.attachments)) serverQueue.dismiss(sid, entry.id);
};

/**
 * The drawer for a server-owned session: re-renders from the server queue
 * view instead of the tab-local queueCarburetor — same position in the pane,
 * same per-row actions, plus rejected rows the server owns. Blocked-gate and
 * error banners render in the composer (ChatInput), not here.
 */
export class ServerQueueSection extends AntiHookComponent<IServerQueueSectionProps> {
  /**
   * Renders one queued row.
   *
   * @param item - the server queue item
   * @param idx - its zero-based position
   */
  @bind
  protected renderItem(item: TReadonly<QueueView["items"][number]>, idx: number) {
    const { sessionID } = this.props;
    return (
      <ServerQueueItem
        key={item.id}
        sessionID={sessionID}
        item={item}
        view={serverQueue.view(sessionID)}
        position={idx + 1}
        total={serverQueue.view(sessionID).items.length}
      />
    );
  }

  /** Re-enqueues this rejected draft (attachments ride along), then dismisses it. */
  @bind
  protected recoverEntry(entry: TReadonly<QueueView["rejected"][number]>): void {
    recover(this.props.sessionID, entry);
  }

  /** Renders one attachment badge of a rejected draft. */
  @bind
  protected renderRejectedAttachment(a: TReadonly<WireAttachment>) {
    return (
      <span key={a.fileName} className="attachment-badge">
        <span className="truncate max-w-[140px]">{a.fileName}</span>
      </span>
    );
  }

  /**
   * Renders one rejected draft with its recover and dismiss controls.
   *
   * @param entry - the rejected draft
   */
  @bind
  protected renderRejected(entry: TReadonly<QueueView["rejected"][number]>) {
    return (
      <div key={entry.id} className="group/qi flex justify-end px-8 py-2">
        <div className="max-w-[80%]">
          <div className="bg-surface/60 border border-red/50 text-text-subtle rounded-2xl rounded-tr-sm px-5 py-3.5 text-[16px] leading-relaxed whitespace-pre-wrap">
            {entry.content}
          </div>
          {entry.uncertain === true && (
            <div data-test-id="queue-uncertain" className="text-[11px] text-yellow mt-1">
              Uncertain outcome — the server may or may not have this. Recovering may duplicate it.
            </div>
          )}
          {entry.attachments.length > 0 && (
            <div className="flex flex-wrap gap-1 mt-1.5">
              {entry.attachments.map(this.renderRejectedAttachment)}
            </div>
          )}
          <div className="flex items-center justify-end gap-1 mt-1.5 opacity-0 group-hover/qi:opacity-100 transition-opacity">
            <button
              onClick={() => this.recoverEntry(entry)}
              title="Recover: put this draft back in the queue with its attachments"
              data-test-id="queued-message-recover"
              className="btn-icon"
            >
              <RotateCcw size={13} />
            </button>
            <button
              onClick={() => serverQueue.dismiss(this.props.sessionID, entry.id)}
              title="Discard this rejected draft"
              className="btn-icon-danger"
            >
              <X size={13} />
            </button>
          </div>
        </div>
      </div>
    );
  }

  /** Renders the header, the pending note, the queued rows and the rejected drafts. */
  public render() {
    // Subscribes to the queue signal: snapshots/hints re-render the drawer.
    void this.useCarburetor(queueSignal).version;
    const { sessionID } = this.props;
    const view = serverQueue.view(sessionID);
    if (!view.owned) return null;
    return (
      <div className="shrink-0 border-t border-surface bg-canvas">
        <div className="flex items-center gap-2 px-5 py-1.5">
          <div className="divider-line" />
          <span
            className="section-label"
            data-test-id={view.pending > 0 ? "queue-pending" : undefined}
          >
            Queue · {view.items.length}
          </span>
          {view.pending > 0 && (
            <span data-test-id="queue-pending-text" className="text-[11px] text-text-subtle">
              {view.pending} operation{view.pending === 1 ? "" : "s"} in flight
            </span>
          )}
          <div className="divider-line" />
        </div>
        {view.sessionStoppedCount > 0 && (
          <output data-test-id="queue-session-stopped" className="px-8 pb-2 text-[11px] text-text-subtle">
            {view.sessionStoppedCount} queued item{view.sessionStoppedCount === 1 ? " was" : "s were"} canceled
            because the session stopped.
          </output>
        )}
        {view.items.map(this.renderItem)}
        {view.rejected.length > 0 && (
          <>
            <div className="flex items-center gap-2 px-5 py-1.5">
              <div className="divider-line" />
              <span className="section-label">Rejected · {view.rejected.length}</span>
              <div className="divider-line" />
            </div>
            {view.rejected.map(this.renderRejected)}
          </>
        )}
      </div>
    );
  }
}

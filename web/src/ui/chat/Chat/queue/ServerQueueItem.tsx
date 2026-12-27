import { createRef } from "react";
import type { ChangeEvent, KeyboardEvent } from "react";
import { AntiHookComponent, bind } from "@react-carburetor/core";
import type { TReadonly } from "@react-carburetor/core";
import { Lock, Pencil, Send, Trash2, Zap, PlusCircle } from "lucide-react";
import { serverQueue } from "../../../../state/queue/live";
import { busyCarburetor } from "../../../../state/status/busy";
import type { QueueItem, QueueView } from "../../../../state/queue/client/queueClient";

/** Props of one server-owned queued row. */
interface IServerQueueItemProps {
  sessionID: string;
  item: TReadonly<QueueItem>;
  view: TReadonly<QueueView>;
  position: number;
  total: number;
}

/** Local edit state of a server row: the draft plus the revision captured when editing opened. */
interface IServerQueueItemState {
  editing: boolean;
  draft: string;
  revision: number;
}

/**
 * Grows a textarea to fit its content.
 *
 * @param el - the textarea
 */
const fitHeight = (el: HTMLTextAreaElement): void => {
  el.style.height = "auto";
  el.style.height = el.scrollHeight + "px";
};

/**
 * A leased/executing row is past the freeze line: the server refuses
 * edit/remove/inject with a typed `frozen` reject, so the row renders locked.
 *
 * @param item - the queue item
 */
const isFrozen = (item: TReadonly<QueueItem>): boolean => item.state === "leased" || item.state === "executing";

/**
 * A failed or uncertain row can be retried via the server pump.
 *
 * @param item - the queue item
 */
const isRetryable = (item: TReadonly<QueueItem>): boolean => item.state === "failed" || item.state === "uncertain";

/**
 * A rejected pump outcome still allows removing the row; only frozen rows
 * (past the freeze line) refuse everything.
 *
 * @param item - the queue item
 */
const isRemovable = (item: TReadonly<QueueItem>): boolean => !isFrozen(item);

/** One server-owned queued message: read-only bubble, inline CAS edit, remove and active controls. */
export class ServerQueueItem extends AntiHookComponent<IServerQueueItemProps, IServerQueueItemState> {
  public state: IServerQueueItemState = { editing: false, draft: "", revision: 0 };

  private readonly taRef = createRef<HTMLTextAreaElement>();

  /** Focuses and sizes the editor each time editing starts. */
  protected useEffects(): void {
    super.useEffects();
    this.useEffect(this.focusEditor, [this.state.editing]);
  }

  /** Puts the caret at the end of the freshly opened editor and fits its height. */
  @bind
  protected focusEditor(): void {
    const ta = this.taRef.current;
    if (this.state.editing && ta) {
      ta.focus();
      ta.selectionStart = ta.value.length;
      fitHeight(ta);
    }
  }

  /** Opens the editor seeded with the queued text and its opening revision (stale edits CAS against it). */
  @bind
  protected startEdit(): void {
    this.setState({ draft: this.props.item.content, editing: true, revision: this.props.item.revision });
  }

  /** Closes the editor without saving. */
  @bind
  protected cancelEdit(): void {
    this.setState({ editing: false });
  }

  /** Saves a non-empty draft via a CAS edit; the editor stays open with the draft when refused. */
  @bind
  protected save(): void {
    const trimmed = this.state.draft.trim();
    if (!trimmed) return;
    const ok = serverQueue.act(
      this.props.sessionID,
      { id: this.props.item.id, revision: this.state.revision },
      "edit",
      trimmed,
    );
    if (!ok) return;
    this.setState({ editing: false });
  }

  /**
   * Escape cancels, Ctrl/Cmd+Enter saves.
   *
   * @param e - the keydown event
   */
  @bind
  protected onKey(e: KeyboardEvent<HTMLTextAreaElement>): void {
    if (e.key === "Escape") this.setState({ editing: false });
    if (e.key === "Enter" && (e.ctrlKey || e.metaKey)) this.save();
  }

  /**
   * Tracks the draft and grows the textarea.
   *
   * @param e - the change event
   */
  @bind
  protected onInput(e: ChangeEvent<HTMLTextAreaElement>): void {
    this.setState({ draft: e.target.value });
    fitHeight(e.target);
  }

  /** Removes the item from the server queue (CAS on its current revision). */
  @bind
  protected handleRemove(): void {
    serverQueue.act(this.props.sessionID, { id: this.props.item.id, revision: this.props.item.revision }, "remove");
  }

  /** Asks the pump to retry this failed/uncertain item (CAS on its revision). */
  @bind
  protected handleRetry(): void {
    if (
      this.props.item.state === "uncertain" &&
      !window.confirm("Its last outcome was uncertain — retrying may duplicate it. Retry?")
    ) {
      return;
    }
    serverQueue.act(this.props.sessionID, { id: this.props.item.id, revision: this.props.item.revision }, "retry");
  }

  /** Idle-only path: sends this pending item as the session's next turn. */
  @bind
  protected handleSendIdle(): void {
    serverQueue.act(this.props.sessionID, { id: this.props.item.id, revision: this.props.item.revision }, "idle");
  }

  /** Injects this pending item into the running turn (active token only). */
  @bind
  protected handleInject(): void {
    serverQueue.act(this.props.sessionID, { id: this.props.item.id, revision: this.props.item.revision }, "inject");
  }

  /** Interrupts the active turn and promotes this item (active token only). */
  @bind
  protected handleInterrupt(): void {
    serverQueue.act(this.props.sessionID, { id: this.props.item.id, revision: this.props.item.revision }, "interrupt");
  }

  /** Renders the attachment badges (descriptors only — bytes never leave the server). */
  @bind
  protected renderAttachment(a: TReadonly<{ fileName: string; mimeType: string }>) {
    return (
      <span key={a.fileName} className="attachment-badge" title={a.mimeType}>
        <span className="truncate max-w-[140px]">{a.fileName}</span>
      </span>
    );
  }

  /** Renders the attachment badge row. */
  protected renderAttachments() {
    const attachments = this.props.item.attachments ?? [];
    if (attachments.length === 0) return null;
    return <div className="flex flex-wrap gap-1 mt-1.5">{attachments.map(this.renderAttachment)}</div>;
  }

  /** Renders the inline CAS editor. */
  protected renderEditor() {
    return (
      <div className="flex flex-col gap-2">
        <textarea
          ref={this.taRef}
          value={this.state.draft}
          onChange={this.onInput}
          onKeyDown={this.onKey}
          rows={1}
          className={
            "bg-surface/60 border border-accent/40 text-text rounded-2xl rounded-tr-sm px-5 py-3.5 text-[16px] " +
            "leading-relaxed resize-none outline-none focus:border-accent w-full min-w-[280px]"
          }
          style={{ overflow: "hidden" }}
        />
        <div className="flex gap-2 justify-end">
          <button onClick={this.cancelEdit} className="btn-ghost-sm">Cancel</button>
          <button onClick={this.save} className="px-3 py-1 text-xs btn-primary">Save</button>
        </div>
      </div>
    );
  }

  /** Renders the active controls: inject/interrupt need the served activeTarget token; idle send never does. */
  protected renderSendActions(busy: boolean) {
    const active = this.props.view.activeTarget !== undefined && this.props.view.activeTarget !== "";
    if (active) {
      return (
        <>
          <button
            onClick={this.handleInject}
            title="Send now — merge into the running turn without interrupting it"
            data-test-id="queued-message-send-now"
            className="p-1.5 text-text-subtle hover:text-green transition-colors rounded"
          >
            <PlusCircle size={13} />
          </button>
          <button
            onClick={this.handleInterrupt}
            title="Interrupt current turn and send this immediately"
            data-test-id="queued-message-interrupt-send"
            className="p-1.5 text-text-subtle hover:text-yellow transition-colors rounded"
          >
            <Zap size={13} />
          </button>
        </>
      );
    }
    // A busy turn with no served token is mid-flight: no idle send, it would race.
    if (busy) return null;
    return (
      <button
        onClick={this.handleSendIdle}
        title="Send now"
        data-test-id="queued-message-send"
        className="p-1.5 text-text-subtle hover:text-accent transition-colors rounded"
      >
        <Send size={13} />
      </button>
    );
  }

  /** Renders the read-only bubble, its error and the action strip. */
  protected renderBubble(busy: boolean) {
    const { item, position, total } = this.props;
    const frozen = isFrozen(item);
    const error = item.lastError || "";
    const bubbleTone = error ? "border-red/50" : "border-surface";
    return (
      <>
        <div className="relative">
          <span
            className={
              "absolute -top-2.5 right-3 text-[10px] font-semibold text-text-subtle bg-canvas border " +
              "border-surface rounded-full px-1.5 py-0.5 leading-none"
            }
          >
            #{position}/{total}
          </span>
          <div
            className={
              "bg-surface/60 border text-text-subtle rounded-2xl rounded-tr-sm px-5 py-3.5 text-[16px] " +
              `leading-relaxed whitespace-pre-wrap ${bubbleTone}`
            }
          >
            {item.content}
          </div>
          {this.renderAttachments()}
        </div>
        {frozen && (
          <div data-test-id="queued-message-frozen" className="flex items-center gap-1 text-[11px] text-text-subtle justify-end mt-1">
            <Lock size={11} /> Dispatching…
          </div>
        )}
        {item.state === "uncertain" && (
          <div data-test-id="queue-uncertain" className="text-[11px] text-yellow text-right mt-1">
            Uncertain outcome — the server may or may not have this. Retrying may duplicate it.
          </div>
        )}
        {error && (
          <div data-test-id="queued-message-error" className="text-[11px] text-red text-right mt-1">
            {error}
          </div>
        )}
        {!frozen && (
          <div className="flex items-center justify-end gap-1 mt-1.5 opacity-0 group-hover/qi:opacity-100 transition-opacity">
            {item.state === "pending" && this.renderSendActions(busy)}
            {isRetryable(item) && (
              <button onClick={this.handleRetry} title="Retry this item" data-test-id="queued-message-retry" className="btn-icon">
                <Send size={13} />
              </button>
            )}
            {item.state === "pending" && (
              <button onClick={this.startEdit} title="Edit queued message" className="btn-icon">
                <Pencil size={13} />
              </button>
            )}
            {isRemovable(item) && (
              <button onClick={this.handleRemove} title="Remove from queue" className="btn-icon-danger">
                <Trash2 size={13} />
              </button>
            )}
          </div>
        )}
      </>
    );
  }

  /** Renders the row. */
  public render() {
    // Read in render so the busy subscription is collected per render.
    const busy = this.useCarburetor(busyCarburetor).busySessions.includes(this.props.sessionID);
    return (
      <div data-revision={this.props.item.revision} className="group/qi flex justify-end px-8 py-2">
        <div className="max-w-[80%]">{this.state.editing ? this.renderEditor() : this.renderBubble(busy)}</div>
      </div>
    );
  }
}

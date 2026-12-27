// Collapsible context-condensation ("summary") message card.

import { AntiHookComponent, bind } from "@react-carburetor/core";
import type { TReadonly } from "@react-carburetor/core";
import { BookMarked, Pencil } from "lucide-react";
import ReactMarkdown from "react-markdown";
import type { Message as Msg } from "../../../../domain/types";
import { updateMessageContent } from "../../../../actions";
import { DurationBadge } from "../badges/DurationBadge";
import { EditForm } from "../../../shared/edit/EditForm";
import { EffortBadge } from "../badges/EffortBadge";
import { MD_REMARK } from "../../../shared/markdown/mdRemarkPlugins";
import { MD_REHYPE } from "../../../shared/markdown/mdRehypePlugins";
import { MD_COMPONENTS } from "../../../shared/markdown/mdComponents";
import { watchCollapseAllSignal } from "../../../shared/watchCollapseAllSignal";
import { extractText } from "../content/extractText";
import { isTerminallyFinished } from "../states/isTerminallyFinished";
import { editDrafts } from "../../../shared/edit/editDrafts";

/** Props of the summary card. */
interface ISummaryMessageProps {
  message: TReadonly<Msg>;
}

/** Local state of the summary card. */
interface ISummaryMessageState {
  editing: boolean;
  open: boolean;
}

/** Context-condensation card: collapsed spoiler with an optional edit form. */
export class SummaryMessage extends AntiHookComponent<ISummaryMessageProps, ISummaryMessageState> {
  public state: ISummaryMessageState = (() => {
    const draft = editDrafts.get(this.draftKey());
    const editing = Boolean(draft);
    return { editing, open: editing };
  })();

  /** Builds the stable draft key for this summary. */
  private draftKey(): string {
    const { message } = this.props;
    return editDrafts.key(message.SessionID, message.ID, "summary");
  }

  /** Subscribes to the global "Collapse all" signal. */
  protected useEffects(): void {
    super.useEffects();
    this.useEffect(this.watchCollapseAll, []);
  }

  /** Starts watching the collapse-all signal; returns its disposer. */
  @bind
  protected watchCollapseAll(): () => void {
    return watchCollapseAllSignal(this.collapse);
  }

  /** Folds the summary body. */
  @bind
  protected collapse(): void {
    this.setState({ open: false });
  }

  /** Flips the summary body. */
  @bind
  protected toggleOpen(): void {
    this.setState({ open: !this.state.open });
  }

  /** Flips edit mode. */
  @bind
  protected toggleEditing(): void {
    this.setState({ editing: !this.state.editing });
  }

  /** Leaves edit mode without saving. */
  @bind
  protected cancelEditing(): void {
    this.setState({ editing: false });
  }

  /**
   * Persists a changed summary text and leaves edit mode.
   *
   * @param newText - the edited text
   */
  @bind
  protected async handleSave(newText: string): Promise<void> {
    const { message } = this.props;
    if (newText && newText !== extractText(message.Parts)) await updateMessageContent(message.ID, newText);
  }

  /** Renders the card header and the summary body. */
  public render() {
    const { message } = this.props;
    const { editing, open } = this.state;
    const text = extractText(message.Parts);
    const isFinished = isTerminallyFinished(message.Parts);

    return (
      <div className="px-8 py-3">
        <div className="summary-card">
          <div className="summary-header">
            <BookMarked size={15} className="text-yellow shrink-0" />
            <span className="text-sm font-semibold text-yellow">Context condensed</span>
            <span className="ml-auto text-xs text-text-muted font-mono flex items-center gap-1">
              {message.Model}
              <EffortBadge effort={message.ReasoningEffort} />
            </span>
            {isFinished && <DurationBadge message={message} />}
            {isFinished && (
              <button onClick={this.toggleEditing} title="Edit summary" className="btn-icon-sm ml-1">
                <Pencil size={13} />
              </button>
            )}
          </div>
          <div className="group">
            <button
              type="button"
              onClick={this.toggleOpen}
              aria-expanded={open}
              className="summary-toggle w-full text-left bg-transparent border-0"
            >
              {open ? "Hide summary ▾" : "Show summary ▸"}
            </button>
            {open && (editing ? (
              <div className="summary-body chat-font">
                <EditForm
                  initialValue={text}
                  rows={4}
                  className="field-textarea"
                  onSave={this.handleSave}
                  onCancel={this.cancelEditing}
                  draftKey={this.draftKey()}
                />
              </div>
            ) : text ? (
              <div className="summary-body md">
                <ReactMarkdown remarkPlugins={MD_REMARK} rehypePlugins={MD_REHYPE} components={MD_COMPONENTS}>
                  {text}
                </ReactMarkdown>
              </div>
            ) : null)}
          </div>
        </div>
      </div>
    );
  }
}

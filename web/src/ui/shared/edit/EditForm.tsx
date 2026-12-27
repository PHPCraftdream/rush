// Auto-sizing textarea used for editing user messages, thinking parts and
// summaries. Owns all editing state and handlers.

import { createRef } from "react";
import type { ChangeEvent, KeyboardEvent } from "react";
import { AntiHookComponent, bind } from "@react-carburetor/core";
import { editDrafts } from "./editDrafts";

/** Props of the edit form. */
interface IEditFormProps {
  initialValue: string;
  rows: number;
  className: string;
  onSave: (text: string) => Promise<void>;
  onCancel: () => void;
  /** Session/message/part key; when set, the draft persists across unmounts. */
  draftKey?: string;
}

/** Local state of the edit form. */
interface IEditFormState {
  value: string;
  saving: boolean;
  error: string;
}

/** The textarea grows with its content instead of scrolling. */
const TEXTAREA_STYLE = { overflow: "hidden" } as const;

/** Textarea with Save/Cancel; Ctrl/Cmd+Enter saves and Escape cancels. */
export class EditForm extends AntiHookComponent<IEditFormProps, IEditFormState> {
  // A stored draft (typed text, pending save, late refusal) wins over the
  // message's current text, so a remount restores exactly what was on screen.
  public state: IEditFormState = (() => {
    const stored = this.props.draftKey ? editDrafts.get(this.props.draftKey) : undefined;
    return {
      value: stored?.text ?? this.props.initialValue,
      saving: stored?.saving ?? false,
      error: stored?.error ?? "",
    };
  })();

  private readonly taRef = createRef<HTMLTextAreaElement>();

  // Fixed at mount: the part's text, and with it the key, changes when the save lands.
  private readonly draftAt = this.props.draftKey;

  /** Focuses and sizes the textarea once, after mount. */
  protected useEffects(): void {
    super.useEffects();
    if (this.draftAt) {
      const key = this.draftAt;
      this.useEffect(() => editDrafts.subscribe(key, this.onDraftChange), [key]);
    }
    this.useEffect(this.focusAndSize, []);
  }

  /** Applies the latest stored settlement to this mounted form. */
  @bind
  protected onDraftChange(): void {
    const draft = this.draftAt ? editDrafts.get(this.draftAt) : undefined;
    if (!draft) {
      if (this.state.saving) this.props.onCancel();
      return;
    }
    this.setState({ value: draft.text, saving: draft.saving, error: draft.error });
  }

  /** Puts the caret at the end and fits the height to the content. */
  @bind
  protected focusAndSize(): void {
    const ta = this.taRef.current;
    if (!ta) return;
    ta.focus();
    ta.selectionStart = ta.value.length;
    ta.style.height = "auto";
    ta.style.height = ta.scrollHeight + "px";
  }

  /**
   * Tracks the typed value and re-fits the height.
   *
   * @param e - the textarea change event
   */
  @bind
  protected onInput(e: ChangeEvent<HTMLTextAreaElement>): void {
    const { value } = e.target;
    this.setState({ value, error: "" });
    if (this.draftAt) {
      editDrafts.remember(this.draftAt, value);
      editDrafts.error(this.draftAt, "");
    }
    e.target.style.height = "auto";
    e.target.style.height = e.target.scrollHeight + "px";
  }

  /** Drops the stored draft and leaves edit mode. */
  @bind
  protected discard(): void {
    if (this.draftAt) editDrafts.clear(this.draftAt);
    this.props.onCancel();
  }

  /** Saves the current value and closes only after success. */
  @bind
  protected async commit(): Promise<void> {
    if (this.state.saving) return;
    this.setState({ saving: true, error: "" });
    if (this.draftAt) editDrafts.saving(this.draftAt);
    try {
      await this.props.onSave(this.state.value);
      if (this.draftAt) editDrafts.clear(this.draftAt);
      this.props.onCancel();
    } catch (error) {
      const message = error instanceof Error ? error.message : "Unable to save edit";
      this.setState({ saving: false, error: message });
      if (this.draftAt) editDrafts.error(this.draftAt, message);
    }
  }

  /**
   * Escape cancels; Ctrl/Cmd+Enter saves, except during IME composition.
   *
   * @param e - the keydown event
   */
  @bind
  protected onKey(e: KeyboardEvent<HTMLTextAreaElement>): void {
    if (e.key === "Escape" && !this.state.saving && !e.nativeEvent.isComposing) this.discard();
    if (e.key === "Enter" && (e.ctrlKey || e.metaKey) && !e.nativeEvent.isComposing && e.nativeEvent.keyCode !== 229) {
      e.preventDefault();
      void this.commit();
    }
  }

  /** Renders the textarea and its buttons. */
  public render() {
    const { rows, className } = this.props;
    return (
      <div className="flex flex-col gap-2">
        <textarea
          ref={this.taRef}
          value={this.state.value}
          onChange={this.onInput}
          onKeyDown={this.onKey}
          rows={rows}
          className={className}
          style={TEXTAREA_STYLE}
          disabled={this.state.saving}
        />
        {this.state.error && <div role="alert" className="text-xs text-error">{this.state.error}</div>}
        <div className="flex gap-2">
          <button onClick={this.discard} className="btn-ghost-sm" disabled={this.state.saving}>Cancel</button>
          <button
            onClick={this.commit}
            className="px-3 py-1 text-xs btn-primary"
            disabled={this.state.saving}
          >
            Save
          </button>
        </div>
      </div>
    );
  }
}

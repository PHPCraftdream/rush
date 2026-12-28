import { createRef } from "react";
import type { ChangeEvent, FormEvent } from "react";
import { AntiHookComponent, bind } from "@react-carburetor/core";
import { ws } from "../../backend";
import type { WSMessage } from "../../domain/types";
import { settingsLock } from "../../state/settingsLock/settingsLock";
import { settingsUnlock } from "../../state/settingsLock/settingsUnlock";
import { dialogProps } from "./dialogFocus";

/** The typed, not yet submitted password. */
interface IState {
  password: string;
}

/**
 * Feeds every server frame to the unlock flow.
 *
 * @param msg - the frame
 */
const receive = (msg: WSMessage): void => settingsUnlock.receive(msg);

/** Proves the kept password on a new connection. */
const reconnected = (): void => settingsUnlock.reconnected();

/**
 * Calls one unsubscribe function.
 *
 * @param off - the unsubscribe function
 */
const detach = (off: () => void): void => off();

/**
 * Subscribes the flow to the socket.
 *
 * @returns the unsubscribe function
 */
const listen = (): (() => void) => {
  const offs = [ws.on("*", receive), ws.on("_connected", reconnected)];
  return () => offs.forEach(detach);
};

/** Asks for the settings-lock password when the server refused a change. */
export class SettingsPasswordDialog extends AntiHookComponent<Record<string, never>, IState> {
  public state: IState = { password: "" };

  private readonly inputRef = createRef<HTMLInputElement>();

  /** Listens to the socket and focuses the input when the prompt opens. */
  protected useEffects(): void {
    super.useEffects();
    this.useEffect(listen, []);
    this.useEffect("focusInput", this.focusInput, [settingsLock.getData().open]);
  }

  /** Puts the caret into the password field. */
  @bind
  protected focusInput(): void {
    this.inputRef.current?.focus();
  }

  /**
   * Tracks the typed password.
   *
   * @param e - the change event
   */
  @bind
  protected onInput(e: ChangeEvent<HTMLInputElement>): void {
    this.setState({ password: e.target.value });
  }

  /**
   * Sends the password and clears the field.
   *
   * @param e - the submit event
   */
  @bind
  protected onSubmit(e: FormEvent): void {
    e.preventDefault();
    if (!this.state.password) return;
    settingsUnlock.submit(this.state.password);
    this.setState({ password: "" });
  }

  /** Closes the prompt and drops the typed password. */
  @bind
  protected onCancel(): void {
    this.setState({ password: "" });
    settingsUnlock.cancel();
  }

  /** Renders the prompt while it is open. */
  public render() {
    const { open, error } = this.useCarburetor(settingsLock);
    if (!open) return null;
    return (
      <div className="modal-overlay p-4 z-[110]">
        <form
          {...dialogProps("Settings are locked")}
          data-test-id="settings-password-dialog"
          className="modal-panel w-full max-w-sm overflow-hidden chat-font px-6 py-5"
          onSubmit={this.onSubmit}
        >
          <h3 className="text-[15px] font-semibold text-text">Settings are locked</h3>
          <p className="text-sm text-text-muted mt-1">Enter the password, then repeat your change.</p>
          <input
            ref={this.inputRef}
            type="password"
            autoComplete="off"
            value={this.state.password}
            onChange={this.onInput}
            data-test-id="settings-password-input"
            aria-label="Settings password"
            className="mt-3 w-full rounded-xl border border-surface bg-base-subtle px-3 py-2 text-sm text-text"
          />
          {error && (
            <p className="mt-2 text-sm text-red" data-test-id="settings-password-error">
              {error}
            </p>
          )}
          <div className="mt-4 flex justify-end gap-2">
            <button type="button" onClick={this.onCancel} className="btn-ghost-sm">
              Cancel
            </button>
            <button type="submit" data-test-id="settings-password-submit" className="px-3 py-1 text-xs btn-primary">
              Unlock
            </button>
          </div>
        </form>
      </div>
    );
  }
}

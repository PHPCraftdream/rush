import { Carburetor } from "@react-carburetor/core";

/** The password prompt as React reads it. */
export interface ISettingsLockState {
  open: boolean;
  error: string;
}

/**
 * Replaces the prompt state in the draft.
 *
 * @param draft - state to change
 * @param next - the new prompt state
 */
const writePrompt = (draft: ISettingsLockState, next: Readonly<ISettingsLockState>): void => {
  draft.open = next.open;
  draft.error = next.error;
};

/** Holds the prompt state; the password never enters the store. */
export class SettingsLockCarburetor extends Carburetor<ISettingsLockState> {
  /**
   * Shows or hides the prompt.
   *
   * @param next - the new prompt state
   */
  public show(next: Readonly<ISettingsLockState>): void {
    this.update(writePrompt, next);
  }
}

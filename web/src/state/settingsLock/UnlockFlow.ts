/**
 * The tab's half of the settings lock: a refused settings change asks for the
 * password, and a proven one is kept in memory only, to prove it again on a
 * new connection.
 */

/** Writes one unlock frame, false when offline. */
export type SendUnlockFn = (password: string, id: string) => boolean;

/** Shows or hides the password prompt. */
export type PromptFn = (open: boolean, error: string) => void;

/** The frame fields the flow reads. */
export interface IUnlockFrame {
  type: string;
  id?: string;
  payload?: unknown;
}

const REQUIRED = "settings_password_required";
const WRONG = "settings_password_wrong";

/** One tab's unlock state. */
export class UnlockFlow {
  private readonly send: SendUnlockFn;
  private readonly prompt: PromptFn;
  private password = "";
  private candidate = "";
  private pendingID = "";
  private counter = 0;

  /**
   * Binds the flow to its socket and prompt.
   *
   * @param send - writes the unlock frame
   * @param prompt - shows or hides the password prompt
   */
  public constructor(send: SendUnlockFn, prompt: PromptFn) {
    this.send = send;
    this.prompt = prompt;
  }

  /**
   * Reads one server frame: the answer to an unlock, or a refused change.
   *
   * @param msg - the frame
   */
  public receive(msg: IUnlockFrame): void {
    const mine = this.pendingID !== "" && msg.id === this.pendingID;
    if (mine && msg.type === "response") {
      this.password = this.candidate;
      this.forgetAttempt();
      this.prompt(false, "");
      return;
    }
    if (msg.type !== "error") return;
    const code = (msg.payload as { code?: string } | undefined)?.code;
    if (code !== REQUIRED && code !== WRONG) {
      if (!mine) return;
      this.forgetAttempt();
      this.prompt(true, "The password could not be checked.");
      return;
    }
    if (mine) this.forgetAttempt();
    if (code === WRONG) this.password = "";
    this.prompt(true, code === WRONG ? "Wrong password." : "");
  }

  /**
   * Sends the password the user typed.
   *
   * @param password - the typed password
   */
  public submit(password: string): void {
    this.counter += 1;
    this.pendingID = `settings-unlock-${this.counter}`;
    this.candidate = password;
    if (this.send(password, this.pendingID)) return;
    this.forgetAttempt();
    this.prompt(true, "Not connected.");
  }

  /** A new connection is locked again: prove the kept password once more. */
  public reconnected(): void {
    if (this.password) this.submit(this.password);
  }

  /** Closes the prompt without unlocking. */
  public cancel(): void {
    this.forgetAttempt();
    this.prompt(false, "");
  }

  /** Drops the attempt in flight. */
  private forgetAttempt(): void {
    this.pendingID = "";
    this.candidate = "";
  }
}

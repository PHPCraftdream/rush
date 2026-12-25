import type { MouseEvent } from "react";
import { AntiHookComponent, bind } from "@react-carburetor/core";
import { AlertTriangle } from "lucide-react";
import { ws } from "../../../../backend";
import { deliveryCarburetor } from "../../../../state/link/delivery";
import type { IUnconfirmedMessage } from "../../../../state/link/DeliveryCarburetor";

/** Props of the unconfirmed-messages notice. */
interface IUnconfirmedBannerProps {
  sessionID: string;
}

/** Sent messages the server never confirmed: the operator resends or dismisses them. */
export class UnconfirmedBanner extends AntiHookComponent<IUnconfirmedBannerProps> {
  /**
   * Sends a message again as a plain send_message.
   *
   * @param e - the click event
   */
  @bind
  protected resend(e: MouseEvent<HTMLButtonElement>): void {
    const id = e.currentTarget.value;
    const message = deliveryCarburetor.getData().unconfirmed.find((m) => m.id === id);
    if (message && ws.sendQueued("send_message", message.payload)) deliveryCarburetor.remove(id);
  }

  /**
   * Drops a message.
   *
   * @param e - the click event
   */
  @bind
  protected dismiss(e: MouseEvent<HTMLButtonElement>): void {
    deliveryCarburetor.remove(e.currentTarget.value);
  }

  /**
   * One unconfirmed message.
   *
   * @param message - the message
   */
  @bind
  protected renderMessage(message: IUnconfirmedMessage) {
    return (
      <div key={message.id} data-test-id="unconfirmed-message" className="flex items-start gap-2">
        <span className="flex-1 min-w-0 whitespace-pre-wrap break-words max-h-24 overflow-y-auto text-text">
          {String(message.payload.content ?? "") || "(attachment only)"}
        </span>
        <button type="button" value={message.id} onClick={this.resend} className="btn-cancel text-xs">
          Send again
        </button>
        <button type="button" value={message.id} onClick={this.dismiss} className="btn-cancel text-xs">
          Dismiss
        </button>
      </div>
    );
  }

  /**
   * Whether a message belongs to the shown session.
   *
   * @param message - the message
   */
  @bind
  protected isMine(message: { sessionID: string }): boolean {
    return message.sessionID === this.props.sessionID;
  }

  /** Renders the notice, or nothing. */
  public render() {
    const { unconfirmed } = this.useCarburetor(deliveryCarburetor);
    const mine = unconfirmed.filter(this.isMine);
    if (mine.length === 0) return null;
    return (
      <div role="alert" className="mb-2 rounded-xl border border-yellow/40 bg-yellow/10 px-4 py-2.5 text-xs">
        <div className="flex items-center gap-2 text-yellow mb-1.5">
          <AlertTriangle size={13} className="shrink-0" />
          <span>Delivery not confirmed. Check the transcript before sending again.</span>
        </div>
        <div className="flex flex-col gap-1.5">{mine.map(this.renderMessage)}</div>
      </div>
    );
  }
}

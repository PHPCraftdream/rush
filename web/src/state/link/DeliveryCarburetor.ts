import { Carburetor } from "@react-carburetor/core";

/** A sent message the server never confirmed. */
export interface IUnconfirmedMessage {
  id: string;
  sessionID: string;
  /** The frame payload, kept whole so a resend loses nothing. */
  payload: Record<string, unknown>;
}

/** Messages whose delivery is in doubt. */
export interface IDeliveryState {
  unconfirmed: IUnconfirmedMessage[];
}

/**
 * Appends a message to the draft.
 *
 * @param draft - state to change
 * @param message - the unconfirmed message
 */
const writeAdded = (draft: IDeliveryState, message: IUnconfirmedMessage): void => {
  draft.unconfirmed = [...draft.unconfirmed, message];
};

/**
 * Removes a message from the draft.
 *
 * @param draft - state to change
 * @param id - its frame id
 */
const writeRemoved = (draft: IDeliveryState, id: string): void => {
  draft.unconfirmed = draft.unconfirmed.filter((m) => m.id !== id);
};

/** Holds the messages the operator has to check or send again. */
export class DeliveryCarburetor extends Carburetor<IDeliveryState> {
  /**
   * Records a message as unconfirmed.
   *
   * @param message - the message
   */
  public add(message: IUnconfirmedMessage): void {
    this.update(writeAdded, message);
  }

  /**
   * Forgets a message.
   *
   * @param id - its frame id
   */
  public remove(id: string): void {
    this.update(writeRemoved, id);
  }
}

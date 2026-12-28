import { Carburetor } from "@react-carburetor/core";

/** Bumps on every server-queue change so React readers re-render. */
export interface IQueueSignalState {
  version: number;
}

/**
 * Replaces the version in the draft.
 *
 * @param draft - state to change
 * @param version - the new version
 */
const writeVersion = (draft: IQueueSignalState, version: number): void => {
  draft.version = version;
};

/** A render signal for serverQueue readers; the data itself lives in the client. */
export class QueueSignalCarburetor extends Carburetor<IQueueSignalState> {
  /** Marks the view as changed. */
  public bump(): void {
    this.update(writeVersion, this.getData().version + 1);
  }
}

/** Counts the files still being read, per session: a message sent before its file is read would go without it. */
export class PendingReads {
  private readonly counts = new Map<string, number>();

  /**
   * Notes that files of a session are being read.
   *
   * @param sessionID - the session the files were picked in
   * @param files - how many
   */
  public begin(sessionID: string, files: number): void {
    this.counts.set(sessionID, this.of(sessionID) + files);
  }

  /**
   * Notes that reads of a session ended, well or not.
   *
   * @param sessionID - the session the files were picked in
   * @param files - how many
   */
  public finish(sessionID: string, files: number): void {
    this.counts.set(sessionID, this.of(sessionID) - files);
  }

  /**
   * Returns how many files of a session are still being read.
   *
   * @param sessionID - the session to ask about
   */
  public of(sessionID: string): number {
    return this.counts.get(sessionID) ?? 0;
  }
}

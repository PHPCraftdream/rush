/** Says that a file is still being read and the message has to wait for it. */
export function AttachmentReading() {
  return (
    <output data-test-id="attachment-reading" className="mb-2 text-xs text-text-subtle">
      Reading attachments… Sending waits.
    </output>
  );
}

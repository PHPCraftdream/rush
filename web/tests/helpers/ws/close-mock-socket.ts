/** Closes the mock app socket through its normal disconnect path. */
export function closeMockSocket(): void {
  const socket = (window as unknown as { __mockWS: { close: () => void } | null }).__mockWS;
  if (!socket) throw new Error("mock WS not created yet");
  socket.close();
}

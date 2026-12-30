/** Whether the mock app socket is open. */
export function mockSocketIsOpen(): boolean {
  const socket = (window as unknown as { __mockWS: { readyState: number } | null }).__mockWS;
  return socket?.readyState === 1;
}

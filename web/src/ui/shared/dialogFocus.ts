// oxlint-disable carburetor/one-export-per-file -- the ref and the attributes that go with it
const FOCUSABLE = "button:not([disabled]), [href], input:not([disabled]), select, textarea, [tabindex='0']";

/**
 * Keeps Tab inside the dialog.
 *
 * @param e - a keydown on the dialog
 */
function trapTab(e: KeyboardEvent): void {
  if (e.key !== "Tab") return;
  e.stopPropagation(); // the inner of two nested dialogs wins
  const panel = e.currentTarget as HTMLElement;
  const items = panel.querySelectorAll<HTMLElement>(FOCUSABLE);
  const first = items[0];
  const last = items[items.length - 1];
  const at = document.activeElement;
  const leaving = e.shiftKey ? at === first || at === panel : at === last;
  if (!leaving) return;
  e.preventDefault();
  (e.shiftKey ? last : first)?.focus();
}

/**
 * Ref of a modal dialog panel: takes focus, traps Tab and gives focus back on close.
 *
 * @param panel - the dialog element
 * @returns the detach function
 */
export function dialogFocus(panel: HTMLElement | null): (() => void) | undefined {
  if (!panel) return undefined;
  const opener = document.activeElement as HTMLElement | null;
  if (!panel.contains(opener)) panel.focus();
  panel.addEventListener("keydown", trapTab);
  return () => {
    panel.removeEventListener("keydown", trapTab);
    if (opener?.isConnected) opener.focus();
  };
}

/**
 * Attributes of a modal dialog panel.
 *
 * @param label - its accessible name
 */
export const dialogProps = (label: string) => ({
  ref: dialogFocus,
  role: "dialog",
  "aria-modal": true,
  "aria-label": label,
  tabIndex: -1,
});

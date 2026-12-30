import type { Message } from "../types";
import { ASYNC_NOTICE_PATTERNS } from "./ASYNC_NOTICE_PATTERNS.ts";
import { messageText } from "./messageText.ts";

/**
 * Whether a user message is a server-written async job completion notice.
 *
 * HumanTyped keeps composer-authored text out of notice matching unless
 * BackgroundJobNotice explicitly identifies a legacy notice. Older rows
 * without HumanTyped retain the content-pattern fallback.
 *
 * @param message - the message
 */
export function isAsyncCompletionNotice(message: Message): boolean {
  if (message.Role !== "user" || (message.HumanTyped && !message.BackgroundJobNotice)) return false;
  const text = messageText(message);
  return ASYNC_NOTICE_PATTERNS.finished.test(text) || ASYNC_NOTICE_PATTERNS.stopped.test(text);
}

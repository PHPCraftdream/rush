/** Returns whether a markdown URL uses an allowed web or mail scheme. */
export function isSafeMarkdownUrl(url: string): boolean {
  return /^(https?:|mailto:)/i.test(url);
}

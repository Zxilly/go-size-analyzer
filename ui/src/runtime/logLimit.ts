export const MAX_LOG_LENGTH = 64 * 1024;
export const TRUNCATION_MARKER = "[Earlier log output truncated]\n";

// A UTF-16 cut must not leave the low half of a surrogate pair at the front.
export function logTail(text: string, limit: number): string {
  if (text.length <= limit) {
    return text;
  }
  const start = text.length - limit;
  const first = text.charCodeAt(start);
  return text.slice(first >= 0xDC00 && first <= 0xDFFF ? start + 1 : start);
}

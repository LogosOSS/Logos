/**
 * Character trimming without a regular expression: `/x+$/` backtracks on every
 * run of `x` that does not end the string, so long inputs cost quadratic time.
 */

/** Removes every leading occurrence of `char`. */
export function trimStartChar(text: string, char: string): string {
  let start = 0;
  while (start < text.length && text[start] === char) start++;
  return text.slice(start);
}

/** Removes every trailing occurrence of `char`. */
export function trimEndChar(text: string, char: string): string {
  let end = text.length;
  while (end > 0 && text[end - 1] === char) end--;
  return text.slice(0, end);
}

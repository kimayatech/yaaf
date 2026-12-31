/** Drops the slashes an address ends with. A loop, because /\/+$/ takes quadratic time on many slashes. */
export function trimSlashes(address: string): string {
  let end = address.length;
  while (end > 0 && address[end - 1] === "/") end--;
  return address.slice(0, end);
}

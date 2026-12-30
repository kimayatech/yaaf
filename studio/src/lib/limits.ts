/** Empty means none (0). Returns null for anything that isn't a finite number >= 0 (a whole number for run limits). */
export function parseLimit(v: string, whole: boolean): number | null {
  if (v.trim() === "") return 0;
  const x = Number(v);
  if (!Number.isFinite(x) || x < 0) return null;
  if (whole && !Number.isInteger(x)) return null;
  return x;
}

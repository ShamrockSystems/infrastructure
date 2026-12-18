// Keep item identities stable across background refreshes.
//
// Solid's <For> is keyed by reference, so replacing an array of freshly
// decoded API objects tears down and recreates every row or <option> node.
// That loses the browser's selection in <select> controls (and focus/drag
// state elsewhere) until something else happens to re-apply the value.
// replaceStable keeps the previous object for every item whose content did
// not change, and returns the previous array when nothing changed at all.

export function sameValue(a: unknown, b: unknown): boolean {
  if (Object.is(a, b)) return true;
  if (typeof a !== 'object' || typeof b !== 'object' || a === null || b === null) return false;
  if (Array.isArray(a) !== Array.isArray(b)) return false;
  if (Array.isArray(a) && Array.isArray(b)) {
    if (a.length !== b.length) return false;
    for (let i = 0; i < a.length; i++) if (!sameValue(a[i], b[i])) return false;
    return true;
  }
  const ao = a as Record<string, unknown>;
  const bo = b as Record<string, unknown>;
  const keys = Object.keys(ao).filter((k) => ao[k] !== undefined);
  const bkeys = Object.keys(bo).filter((k) => bo[k] !== undefined);
  if (keys.length !== bkeys.length) return false;
  for (const k of keys) {
    if (!Object.prototype.hasOwnProperty.call(bo, k) || !sameValue(ao[k], bo[k])) return false;
  }
  return true;
}

export function replaceStable<T>(prev: readonly T[], next: readonly T[], keyOf: (item: T) => string): T[] {
  const old = new Map<string, T>();
  for (const item of prev) old.set(keyOf(item), item);
  const merged = next.map((item) => {
    const previous = old.get(keyOf(item));
    return previous !== undefined && sameValue(previous, item) ? previous : item;
  });
  if (merged.length === prev.length && merged.every((item, i) => item === prev[i])) return prev as T[];
  return merged;
}

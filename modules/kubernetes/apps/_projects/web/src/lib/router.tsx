// A small history router: the app has a handful of routes and no nested
// layouts, which isn't worth a dependency. The Go server answers every
// unknown path with index.html, so these URLs survive a reload.
import { JSX, createSignal, splitProps } from 'solid-js';

const read = () => ({ path: location.pathname, search: location.search });
const [loc, setLoc] = createSignal(read());
window.addEventListener('popstate', () => setLoc(read()));

export const path = () => loc().path;
export const query = () => new URLSearchParams(loc().search);

export function navigate(to: string, opts: { replace?: boolean } = {}) {
  const u = new URL(to, location.origin);
  const next = u.pathname + u.search;
  if (next === location.pathname + location.search) return;
  if (opts.replace) history.replaceState(null, '', next);
  else history.pushState(null, '', next);
  setLoc(read());
}

// setQuery changes some query parameters (empty values remove them) without
// adding a history entry: filters, not places.
export function setQuery(params: Record<string, string | undefined | null>) {
  const q = new URLSearchParams(location.search);
  for (const [k, v] of Object.entries(params)) {
    if (v) q.set(k, v);
    else q.delete(k);
  }
  const s = q.toString();
  navigate(location.pathname + (s ? `?${s}` : ''), { replace: true });
}

// withQuery keeps the current query string on a path (the board's filters
// while a ticket opens over it).
export const withQuery = (p: string) => p + loc().search;

// match('/p/:slug/t/:key') returns the parameters, or null.
export function match(pattern: string, p = path()): Record<string, string> | null {
  const a = pattern.split('/').filter(Boolean);
  const b = p.split('/').filter(Boolean);
  if (a.length !== b.length) return null;
  const out: Record<string, string> = {};
  for (let i = 0; i < a.length; i++) {
    if (a[i].startsWith(':')) out[a[i].slice(1)] = decodeURIComponent(b[i]);
    else if (a[i] !== b[i]) return null;
  }
  return out;
}

const plainClick = (e: MouseEvent) => e.button === 0 && !e.metaKey && !e.ctrlKey && !e.shiftKey && !e.altKey;

export function A(props: JSX.AnchorHTMLAttributes<HTMLAnchorElement> & { href: string }) {
  const [local, rest] = splitProps(props, ['href', 'onClick']);
  return (
    <a
      {...rest}
      href={local.href}
      onClick={(e) => {
        if (typeof local.onClick === 'function') (local.onClick as (e: MouseEvent) => void)(e);
        if (e.defaultPrevented || !plainClick(e)) return;
        e.preventDefault();
        navigate(local.href);
      }}
    />
  );
}

// interceptLinks makes in-app links inside rendered HTML (markdown) route
// without a reload.
export function interceptLinks(e: MouseEvent) {
  const a = (e.target as HTMLElement).closest('a[data-internal]') as HTMLAnchorElement | null;
  if (a && plainClick(e)) {
    e.preventDefault();
    navigate(a.getAttribute('href') || '/');
  }
}

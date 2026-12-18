// Times and durations, short and relative; full timestamps go in titles.

const units: [number, string][] = [
  [60, 's'],
  [60, 'm'],
  [24, 'h'],
  [7, 'd'],
  [Infinity, 'w'],
];

function span(seconds: number): string {
  let v = Math.abs(seconds);
  for (const [n, u] of units) {
    if (v < n) return `${Math.max(0, Math.floor(v))}${u}`;
    v /= n;
  }
  return '';
}

export function ago(iso?: string | null, now = Date.now()): string {
  if (!iso) return '';
  const s = (now - new Date(iso).getTime()) / 1000;
  if (s < 45 && s > -45) return 'just now';
  return s >= 0 ? `${span(s)} ago` : `in ${span(-s)}`;
}

export const until = ago;

export function duration(from?: string | null, to?: string | null): string {
  if (!from) return '';
  const end = to ? new Date(to).getTime() : Date.now();
  const s = (end - new Date(from).getTime()) / 1000;
  if (s < 60) return `${Math.max(0, Math.round(s))}s`;
  const m = Math.floor(s / 60);
  if (m < 60) return `${m}m`;
  const h = Math.floor(m / 60);
  return h < 24 ? `${h}h ${m % 60}m` : `${Math.floor(h / 24)}d ${h % 24}h`;
}

// seconds formats a count of seconds like duration does.
export function seconds(n?: number): string {
  if (!n) return '';
  return duration(new Date(0).toISOString(), new Date(n * 1000).toISOString());
}

export function fullDate(iso?: string | null): string {
  return iso ? new Date(iso).toLocaleString(undefined, { dateStyle: 'medium', timeStyle: 'short' }) : '';
}

// millis formats a short duration in milliseconds (tool calls in recent activity).
export function millis(ms?: number): string {
  if (!ms) return '';
  return ms < 1000 ? `${Math.round(ms)}ms` : `${(ms / 1000).toFixed(ms < 10_000 ? 1 : 0)}s`;
}

// compactCount shortens large counts such as token totals: 950, 1.2k, 12k, 1.2M.
const trimZero = (s: string) => s.replace(/\.0$/, '');
export function compactCount(n?: number): string {
  const v = n || 0;
  if (v < 1000) return String(v);
  if (v < 1_000_000) return `${trimZero((v / 1000).toFixed(v < 10_000 ? 1 : 0))}k`;
  return `${trimZero((v / 1_000_000).toFixed(1))}M`;
}

export function slugify(s: string): string {
  return s
    .toLowerCase()
    .normalize('NFKD')
    .replace(/[^a-z0-9]+/g, '-')
    .replace(/^-+|-+$/g, '')
    .slice(0, 40);
}

export function prNumber(url?: string): string {
  const m = /\/pull\/(\d+)/.exec(url || '');
  return m ? m[1] : '';
}

export const shortId = (id?: string) => (id ? id.slice(0, 8) : '');

export function firstLine(s?: string, n = 140): string {
  const line = (s || '').split('\n').find((l) => l.trim()) || '';
  return line.length > n ? `${line.slice(0, n - 1)}…` : line;
}

const weekdays = ['Sunday', 'Monday', 'Tuesday', 'Wednesday', 'Thursday', 'Friday', 'Saturday'];
export const WEEKDAYS = weekdays;
export const ORDINALS = ['1st', '2nd', '3rd', '4th', '5th'];

// describeCron puts common five-field cron expressions into words, and
// returns the expression itself for anything else.
export function describeCron(expr: string, nth?: { nth: number; weekday: number } | null): string {
  const f = expr.trim().split(/\s+/);
  let out = expr;
  if (f.length === 5) {
    const [mi, h, dom, mon, dow] = f;
    const at = /^\d+$/.test(mi) && /^\d+$/.test(h) ? `${h.padStart(2, '0')}:${mi.padStart(2, '0')}` : '';
    const anyDay = dom === '*' && mon === '*';
    if (at && anyDay && dow === '*') out = `Daily at ${at}`;
    else if (at && anyDay && dow === '1-5') out = `Weekdays at ${at}`;
    else if (at && anyDay && /^[0-6]$/.test(dow)) out = `${weekdays[Number(dow)]}s at ${at}`;
    else if (at && mon === '*' && dow === '*' && /^\d+$/.test(dom)) out = `Monthly on day ${dom} at ${at}`;
    else if (/^\d+$/.test(mi) && h === '*' && anyDay && dow === '*') out = `Hourly at :${mi.padStart(2, '0')}`;
    else if (/^\d+$/.test(mi) && /^\*\/\d+$/.test(h) && anyDay && dow === '*') out = `Every ${h.slice(2)} hours at :${mi.padStart(2, '0')}`;
    else if (/^\*\/\d+$/.test(mi) && h === '*' && anyDay && dow === '*') out = `Every ${mi.slice(2)} minutes`;
  }
  if (nth) out += `, only on the ${ORDINALS[nth.nth - 1] || `${nth.nth}th`} ${weekdays[nth.weekday]} of the month`;
  return out;
}

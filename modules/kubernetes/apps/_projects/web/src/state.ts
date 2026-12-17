// App-wide state: the session, the project list, and the open project's
// board (epics, tickets, active runs), refreshed in the background so
// agents' changes show up without a reload.
import { createSignal } from 'solid-js';
import { AgentRun, Epic, MeResponse, Project, Ticket, api, setCSRF, setUnauthorizedHandler } from './api';
import { setTicketPrefixes } from './lib/markdown';
import { toastError } from './lib/toast';

export const [me, setMe] = createSignal<MeResponse | null>(null);
export const [projects, setProjects] = createSignal<Project[]>([]);

const [boardSlug, setBoardSlug] = createSignal('');
export const [epics, setEpics] = createSignal<Epic[]>([]);
export const [tickets, setTickets] = createSignal<Ticket[]>([]);
export const [activeRuns, setActiveRuns] = createSignal<AgentRun[]>([]);
export const [boardLoading, setBoardLoading] = createSignal(false);
export { boardSlug };

setUnauthorizedHandler(() => {
  const m = me();
  if (m?.authenticated) setMe({ ...m, authenticated: false });
});

export const caps = () => me()?.role?.capabilities || [];
export const can = (cap: string) => caps().includes(cap);

export async function loadMe() {
  try {
    const m = await api.me();
    if (m.csrf) setCSRF(m.csrf);
    setMe(m);
  } catch (err) {
    setMe({ authenticated: false, discord_enabled: false });
    toastError(err, 'Could not reach the server');
  }
}

export async function loadProjects() {
  try {
    const ps = await api.listProjects();
    setProjects(ps.filter((p) => !p.archived_at));
    setTicketPrefixes(ps.map((p) => p.key_prefix));
  } catch (err) {
    toastError(err);
  }
}

export const projectBySlug = (slug: string) => projects().find((p) => p.slug === slug);
export const projectForKey = (key: string) => {
  const prefix = key.split('-')[0]?.toUpperCase();
  return projects().find((p) => p.key_prefix.toUpperCase() === prefix);
};

// loadBoard loads a project's epics, tickets and active runs. silent: a
// background refresh, without the loading state or error toasts.
export async function loadBoard(slug: string, silent = false) {
  if (!slug) return;
  const switching = slug !== boardSlug();
  if (switching) {
    setBoardSlug(slug);
    setEpics([]);
    setTickets([]);
    setActiveRuns([]);
  }
  if (!silent) setBoardLoading(true);
  try {
    const [eps, tix, runs] = await Promise.all([api.listEpics(slug), api.listTickets(slug), api.listRuns({ project: slug, active: true })]);
    if (boardSlug() !== slug) return;
    setEpics(eps || []);
    setTickets((tix || []).map(normTicket));
    setActiveRuns(runs || []);
  } catch (err) {
    if (!silent) toastError(err);
  } finally {
    if (!silent) setBoardLoading(false);
  }
}

export const refreshBoard = () => loadBoard(boardSlug(), true);

// The API omits empty lists and zero counts.
export const normTicket = (t: Ticket): Ticket => ({ ...t, labels: t.labels || [], active_run_count: t.active_run_count || 0 });

export function upsertTicket(raw: Ticket) {
  const t = { ...raw, labels: raw.labels || [] };
  setTickets((ts) => {
    const i = ts.findIndex((x) => x.id === t.id);
    if (i < 0) return [...ts, t];
    const next = ts.slice();
    // Keep what only the list endpoint fills in.
    next[i] = { ...ts[i], ...t, lease: t.lease ?? ts[i].lease, active_run_count: t.active_run_count ?? ts[i].active_run_count };
    return next;
  });
}

// Background refresh: every 15 s while the tab is visible, and on return
// to it.
let timer: number | undefined;
export function startPolling() {
  if (timer) return;
  timer = window.setInterval(() => {
    if (document.visibilityState === 'visible' && me()?.authenticated) void refreshBoard();
  }, 15_000);
  document.addEventListener('visibilitychange', () => {
    if (document.visibilityState === 'visible' && me()?.authenticated) void refreshBoard();
  });
}

const LAST = 'projects.last';
export const rememberProject = (slug: string) => localStorage.setItem(LAST, slug);
export const lastProject = () => localStorage.getItem(LAST) || '';

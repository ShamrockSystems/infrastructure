// App-wide state: the session, the project list, and the open project's
// board (epics, tickets, active runs), refreshed in the background so
// agents' changes show up without a reload.
import { batch, createSignal } from 'solid-js';
import { AgentRun, Epic, MeResponse, Project, Ticket, api, setCSRF, setUnauthorizedHandler } from './api';
import { setTicketPrefixes } from './lib/markdown';
import { replaceStable, sameValue } from './lib/stable';
import { toastError } from './lib/toast';

export const [me, setMe] = createSignal<MeResponse | null>(null);
export const [projects, setProjects] = createSignal<Project[]>([]);

const [boardSlug, setBoardSlug] = createSignal('');
export const [epics, setEpics] = createSignal<Epic[]>([]);
export const [tickets, setTickets] = createSignal<Ticket[]>([]);
export const [activeRuns, setActiveRuns] = createSignal<AgentRun[]>([]);
export const [boardLoaded, setBoardLoaded] = createSignal(false);
export const [boardError, setBoardError] = createSignal('');
export { boardSlug };

setUnauthorizedHandler(() => {
  const m = me();
  if (m?.authenticated) setMe({ ...m, authenticated: false });
});

export const caps = () => me()?.capabilities || [];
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
    const active = ps.filter((p) => !p.archived_at);
    setProjects((prev) => replaceStable(prev, active, (p) => p.id));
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

// Bumped by local mutations (optimistic moves, ticket updates from the
// panel) so a background refresh that started before the mutation cannot
// overwrite it with stale server state when it lands.
let boardMutationVersion = 0;
export function markBoardMutation() {
  boardMutationVersion++;
}

let boardSeq = 0;

// loadBoard loads a project's epics, tickets and active runs. silent: a
// background refresh, without clearing current data or error toasts.
export async function loadBoard(slug: string, silent = false) {
  if (!slug) return;
  const switching = slug !== boardSlug();
  if (switching) {
    batch(() => {
      setBoardSlug(slug);
      setEpics([]);
      setTickets([]);
      setActiveRuns([]);
      setBoardLoaded(false);
      setBoardError('');
    });
  }
  const seq = ++boardSeq;
  const mutation = boardMutationVersion;
  try {
    const [eps, tix, runs] = await Promise.all([api.listEpics(slug), api.listTickets(slug), api.listRuns({ project: slug, active: true })]);
    if (boardSlug() !== slug || seq !== boardSeq || (silent && mutation !== boardMutationVersion)) return;
    batch(() => {
      // Preserve object identity for unchanged items so <For> doesn't tear
      // down option/row nodes (and lose the user's selection) on every poll.
      setEpics((prev) => replaceStable(prev, eps || [], (e) => e.id));
      setTickets((prev) => replaceStable(prev, (tix || []).map(normTicket), (t) => t.id));
      setActiveRuns((prev) => replaceStable(prev, runs || [], (r) => r.id));
      setBoardError('');
      setBoardLoaded(true);
    });
  } catch (err) {
    if (!silent && boardSlug() === slug && seq === boardSeq) {
      setBoardError(err instanceof Error ? err.message : String(err));
      toastError(err);
    }
  } finally {
    if (boardSlug() === slug && seq === boardSeq) {
      setBoardLoaded(true);
    }
  }
}

export const refreshBoard = () => loadBoard(boardSlug(), true);

// The API omits empty lists and zero counts.
export const normTicket = (t: Ticket): Ticket => ({ ...t, labels: t.labels || [], active_run_count: t.active_run_count || 0 });

// fullWait: raw came from GET /tickets/{key}, whose waiting_on/wait_until
// are authoritative (omitted means nothing waits); other responses (a
// transition) may not project waits, so theirs are kept.
export function upsertTicket(raw: Ticket, fullWait = false) {
  const t = { ...raw, labels: raw.labels || [] };
  setTickets((ts) => {
    const i = ts.findIndex((x) => x.id === t.id);
    if (i < 0) {
      boardMutationVersion++;
      return [...ts, t];
    }
    // Keep what only the list endpoint fills in.
    const merged = { ...ts[i], ...t, lease: t.lease ?? ts[i].lease, active_run_count: t.active_run_count ?? ts[i].active_run_count };
    if (fullWait) {
      merged.waiting_on = t.waiting_on;
      merged.wait_until = t.wait_until;
    }
    if (sameValue(ts[i], merged)) return ts;
    boardMutationVersion++;
    const next = ts.slice();
    next[i] = merged;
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

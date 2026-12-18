// App-wide state: the session, the project list, and the open project's
// board (epics, tickets, active runs), refreshed in the background so
// agents' changes show up without a reload.
import { batch, createSignal } from 'solid-js';
import { AgentRun, Epic, MeResponse, Project, Ticket, TicketDependency, api, setCSRF, setUnauthorizedHandler } from './api';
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

const normDependency = (d: TicketDependency): TicketDependency => ({
  ...d,
  in_flight: Boolean(d.in_flight),
  resolved: Boolean(d.resolved),
  stacked: Boolean(d.stacked),
  stack_satisfied: Boolean(d.stack_satisfied),
  stack_base_ref: d.stack_base_ref || '',
  stack_base_pr_url: d.stack_base_pr_url || '',
  stack_link_status: d.stack_link_status || '',
});

// The API omits empty lists and zero counts, so normalize every ticket
// before it reaches components.
export const normTicket = (t: Ticket): Ticket => ({
  ...t,
  labels: t.labels || [],
  active_run_count: t.active_run_count ?? 0,
  parent_key: t.parent_key || '',
  subtasks: t.subtasks || [],
  subtask_total: t.subtask_total ?? 0,
  subtask_done: t.subtask_done ?? 0,
  blocked_by: (t.blocked_by || []).map(normDependency),
  blocks: (t.blocks || []).map(normDependency),
  dependency_blocked: Boolean(t.dependency_blocked),
  blocked_by_keys: t.blocked_by_keys || [],
  blocked_by_count: t.blocked_by_count ?? 0,
});

// fullWait: raw came from GET /tickets/{key}, whose waiting_on/wait_until
// are authoritative (omitted means nothing waits); other responses (a
// transition) may not project waits, so theirs are kept.
// detail: raw came from a detail read or relation PATCH, so its relation
// lists are authoritative (including empty ones after unlinking). List,
// transition and move responses omit those fields (or send zero-valued
// dependency_blocked), so the last known relations are preserved.
export function upsertTicket(raw: Ticket, fullWait = false, detail = false) {
  setTickets((ts) => {
    const i = ts.findIndex((x) => x.id === raw.id);
    if (i < 0) {
      boardMutationVersion++;
      return [...ts, normTicket(raw)];
    }
    const prev = ts[i];
    const mergedRaw: Ticket = {
      ...prev,
      ...raw,
      labels: raw.labels || prev.labels || [],
      lease: raw.lease ?? prev.lease,
      active_run_count: raw.active_run_count ?? prev.active_run_count,
    };
    if (fullWait) {
      mergedRaw.waiting_on = raw.waiting_on;
      mergedRaw.wait_until = raw.wait_until;
    }
    if (detail) {
      mergedRaw.parent = raw.parent;
      mergedRaw.parent_key = raw.parent_key || '';
      mergedRaw.subtasks = raw.subtasks || [];
      mergedRaw.subtask_total = raw.subtask_total ?? 0;
      mergedRaw.subtask_done = raw.subtask_done ?? 0;
      mergedRaw.blocked_by = raw.blocked_by || [];
      mergedRaw.blocks = raw.blocks || [];
      mergedRaw.dependency_blocked = Boolean(raw.dependency_blocked);
      mergedRaw.blocked_by_keys = raw.blocked_by_keys || [];
      mergedRaw.blocked_by_count = raw.blocked_by_count ?? 0;
    } else {
      mergedRaw.parent = prev.parent;
      mergedRaw.parent_key = prev.parent_key;
      mergedRaw.subtasks = prev.subtasks;
      mergedRaw.subtask_total = prev.subtask_total;
      mergedRaw.subtask_done = prev.subtask_done;
      mergedRaw.blocked_by = prev.blocked_by;
      mergedRaw.blocks = prev.blocks;
      mergedRaw.dependency_blocked = prev.dependency_blocked;
      mergedRaw.blocked_by_keys = prev.blocked_by_keys;
      mergedRaw.blocked_by_count = prev.blocked_by_count;
    }
    const merged = normTicket(mergedRaw);
    if (sameValue(prev, merged)) return ts;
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

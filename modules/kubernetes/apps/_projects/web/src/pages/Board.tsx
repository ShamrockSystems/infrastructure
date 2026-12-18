// The board: five working columns that fit a laptop screen, Backlog folded
// to the side, Blocked shown on the cards (in In Progress) rather than as a
// column, Done limited to the last two weeks unless asked. Filters live in
// the URL, so a filtered board can be linked and survives a reload. Cards
// drag between columns; each is a link, so it opens with the keyboard too.
import { For, Show, createMemo, createSignal } from 'solid-js';
import { Epic, PRIORITIES, Ticket, TicketStatus } from '../api';
import { DependencyBlockedBadge, FLAG_LABELS, PriorityIcon, TicketFlags, WaitingBadge } from '../components/bits';
import { openCreate } from '../components/CreateDialogs';
import { moveTicket } from '../components/move';
import { OrchestrateButton } from '../components/Orchestrate';
import { prNumber } from '../lib/format';
import { A, query, setQuery, withQuery } from '../lib/router';
import { Badge, Button, Empty, Select, Skeleton } from '../lib/ui';
import { modelLabel } from '../models';
import { activeRuns, boardError, boardLoaded, boardSlug, can, epics, projectBySlug, tickets } from '../state';

interface Column {
  id: string;
  label: string;
  hint: string;
  statuses: TicketStatus[];
  drop: TicketStatus;
}

const COLUMNS: Column[] = [
  { id: 'triage', label: 'Triage', hint: 'New tickets: the orchestrator sharpens them, or asks you', statuses: ['triage'], drop: 'triage' },
  { id: 'ready', label: 'Ready', hint: 'Clear enough for an agent to pick up', statuses: ['ready'], drop: 'ready' },
  { id: 'in_progress', label: 'In Progress', hint: 'Being worked on, or blocked', statuses: ['in_progress', 'blocked'], drop: 'in_progress' },
  { id: 'in_review', label: 'In Review', hint: 'A PR is waiting for review', statuses: ['in_review'], drop: 'in_review' },
  { id: 'done', label: 'Done', hint: 'Closed in the last 14 days', statuses: ['done', 'wontfix'], drop: 'done' },
];

const RANK: Record<string, number> = { urgent: 0, high: 1, medium: 2, low: 3 };
const DONE_DAYS = 14;
const BACKLOG_KEY = 'projects.backlogOpen';

let dragging: Ticket | null = null;

export function BoardPage(props: { slug: string }) {
  const q = () => query();
  const [backlogOpen, setBacklogOpen] = createSignal(localStorage.getItem(BACKLOG_KEY) === '1');
  const [dropTarget, setDropTarget] = createSignal('');
  const toggleBacklog = () => {
    const v = !backlogOpen();
    setBacklogOpen(v);
    localStorage.setItem(BACKLOG_KEY, v ? '1' : '0');
  };

  const epicById = createMemo(() => new Map(epics().map((e) => [e.id, e])));
  const ticketByKey = createMemo(() => new Map(tickets().map((t) => [t.key, t])));
  const statusOf = (key: string) => ticketByKey().get(key)?.status;
  const allLabels = createMemo(() => [...new Set(tickets().flatMap((t) => t.labels))].sort());
  const epicFilterOptions = createMemo<Epic[]>(() => {
    const selected = q().get('epic') || '';
    const list = epics();
    if (!selected || selected === 'none' || list.some((e) => e.id === selected)) return list;
    return [...list, { id: selected, project_id: '', slug: '', title: 'Unknown epic', description: '', status: 'closed' }];
  });
  const labelFilterOptions = createMemo(() => {
    const selected = q().get('label') || '';
    const list = allLabels();
    return selected && !list.includes(selected) ? [...list, selected] : list;
  });
  const runsByTicket = createMemo(() => {
    const m = new Map<string, string[]>();
    // Parked runs show as a waiting badge instead.
    for (const r of activeRuns()) if (r.ticket_key && r.status !== 'waiting' && r.status !== 'waking') m.set(r.ticket_key, [...(m.get(r.ticket_key) || []), modelLabel(r.backend)]);
    return m;
  });

  const filtered = createMemo(() => {
    const text = (q().get('q') || '').trim().toLowerCase();
    const epic = q().get('epic') || '';
    const label = q().get('label') || '';
    const prio = q().get('priority') || '';
    const running = q().get('running') === '1';
    const deps = q().get('deps') === '1';
    const closed = q().get('closed') === '1';
    const cutoff = Date.now() - DONE_DAYS * 86400_000;
    return tickets().filter((t) => {
      if (text && !(t.key.toLowerCase().includes(text) || t.title.toLowerCase().includes(text) || t.labels.some((l) => l.includes(text)))) return false;
      if (epic && (epic === 'none' ? t.epic_id : t.epic_id !== epic)) return false;
      if (label && !t.labels.includes(label)) return false;
      if (prio && t.priority !== prio) return false;
      if (running && !(t.active_run_count > 0 || t.lease)) return false;
      if (deps && !t.dependency_blocked) return false;
      if (!closed && (t.status === 'wontfix' || (t.status === 'done' && new Date(t.closed_at || t.updated_at).getTime() < cutoff))) return false;
      return true;
    });
  });

  const inColumn = (statuses: TicketStatus[]) =>
    filtered()
      .filter((t) => statuses.includes(t.status))
      .sort((a, b) => {
        if (statuses.includes('done')) return new Date(b.closed_at || b.updated_at).getTime() - new Date(a.closed_at || a.updated_at).getTime();
        // Blocked first in In Progress: it needs attention.
        const blocked = Number(b.status === 'blocked') - Number(a.status === 'blocked');
        if (blocked) return blocked;
        return RANK[a.priority] - RANK[b.priority] || new Date(b.updated_at).getTime() - new Date(a.updated_at).getTime();
      });

  const backlog = () => inColumn(['backlog']);
  const filtersOn = () => ['q', 'epic', 'label', 'priority', 'running', 'deps', 'closed'].some((k) => q().get(k));

  const onDrop = (col: { drop: TicketStatus; statuses: TicketStatus[] }) => (e: DragEvent) => {
    e.preventDefault();
    setDropTarget('');
    const t = dragging;
    dragging = null;
    if (t && !col.statuses.includes(t.status)) void moveTicket(t, col.drop);
  };
  const dropProps = (id: string, col: { drop: TicketStatus; statuses: TicketStatus[] }) => ({
    onDragOver: (e: DragEvent) => {
      if (!dragging) return;
      e.preventDefault();
      setDropTarget(id);
    },
    onDragLeave: (e: DragEvent) => {
      if (!(e.currentTarget as HTMLElement).contains(e.relatedTarget as Node)) setDropTarget('');
    },
    onDrop: onDrop(col),
  });

  const Card = (cp: { t: Ticket }) => {
    const t = () => cp.t;
    const epic = () => (t().epic_id ? epicById().get(t().epic_id!) : undefined);
    const parent = () => (t().parent_key ? ticketByKey().get(t().parent_key) : undefined);
    const tags = () => t().labels.filter((l) => !FLAG_LABELS[l]);
    const running = () => runsByTicket().get(t().key);
    return (
      <A
        href={withQuery(`/p/${props.slug}/t/${t().key}`)}
        class={`card prio-edge-${t().priority} ${t().status === 'blocked' ? 'is-blocked' : ''} ${t().status === 'wontfix' ? 'is-wontfix' : ''}`}
        draggable={can('ticket:transition')}
        onDragStart={(e) => {
          dragging = t();
          e.dataTransfer?.setData('text/plain', t().key);
          if (e.dataTransfer) e.dataTransfer.effectAllowed = 'move';
        }}
        onDragEnd={() => {
          dragging = null;
          setDropTarget('');
        }}
      >
        <div class="card-top">
          <PriorityIcon priority={t().priority} />
          <span class="card-key">{t().key}</span>
          <Show when={t().source_trust === 'foreign'}>
            <Badge tone="bad" title="Created by a foreign agent">
              foreign
            </Badge>
          </Show>
          <Show when={t().pr_url}>
            <span class="card-pr" title={t().pr_url}>
              #{prNumber(t().pr_url)}
            </span>
          </Show>
        </div>
        <div class="card-title">{t().title}</div>
        <Show when={t().status === 'blocked' || t().dependency_blocked || t().labels.some((l) => FLAG_LABELS[l])}>
          <div class="card-flags">
            <Show when={t().status === 'blocked'}>
              <Badge tone="bad">Blocked</Badge>
            </Show>
            <DependencyBlockedBadge ticket={t()} statusOf={statusOf} />
            <TicketFlags ticket={t()} />
          </div>
        </Show>
        <Show when={epic() || tags().length || t().parent_key || t().subtask_total > 0}>
          <div class="card-tags">
            <Show when={t().parent_key}>
              <span class="tag parent" title={parent() ? `Subtask of ${parent()!.key} — ${parent()!.title}` : `Subtask of ${t().parent_key}`}>
                subtask of {t().parent_key}
              </span>
            </Show>
            <Show when={t().subtask_total > 0}>
              <span class="tag subtasks" title={`${t().subtask_done} of ${t().subtask_total} subtasks done`}>
                {t().subtask_done}/{t().subtask_total} subtasks
              </span>
            </Show>
            <Show when={epic()}>
              <span class="tag epic">{epic()!.title}</span>
            </Show>
            <For each={tags().slice(0, 3)}>{(l) => <span class="tag">{l}</span>}</For>
            <Show when={tags().length > 3}>
              <span class="tag muted">+{tags().length - 3}</span>
            </Show>
          </div>
        </Show>
        <Show when={t().waiting_on || t().wait_until}>
          <div class="card-wait">
            <WaitingBadge on={t().waiting_on} until={t().wait_until} />
          </div>
        </Show>
        <Show when={running() || t().lease}>
          <div class="card-foot">
            <Show when={running()} fallback={<span class="muted small">leased by {t().lease?.holder_label}</span>}>
              <span class="small running">
                <span class="dot accent pulse" /> {running()!.join(', ')}
              </span>
            </Show>
          </div>
        </Show>
      </A>
    );
  };

  return (
    <div class="board-page">
      <div class="toolbar">
        <div class="filters">
          <input
            id="board-search"
            class="search"
            type="search"
            placeholder="Filter tickets…  /"
            value={q().get('q') || ''}
            onInput={(e) => setQuery({ q: e.currentTarget.value })}
            aria-label="Filter tickets"
          />
          <Show
            when={boardSlug() === props.slug && (boardLoaded() || epics().length || tickets().length)}
            fallback={
              <>
                <Skeleton class="skeleton-control skeleton-filter" label="Loading board filters" />
                <Skeleton class="skeleton-control skeleton-filter" />
              </>
            }
          >
            <Select
              value={q().get('epic') || ''}
              items={epicFilterOptions()}
              valueOf={(ep) => ep.id}
              labelOf={(ep) => ep.title + (ep.status === 'closed' ? ' (closed)' : '')}
              onChange={(v) => setQuery({ epic: v })}
              aria-label="Epic"
            >
              <option value="">All epics</option>
              <option value="none">No epic</option>
            </Select>
            <Select
              value={q().get('label') || ''}
              items={labelFilterOptions()}
              valueOf={(l) => l}
              labelOf={(l) => l}
              onChange={(v) => setQuery({ label: v })}
              aria-label="Label"
            >
              <option value="">Any label</option>
            </Select>
          </Show>
          <select value={q().get('priority') || ''} onChange={(e) => setQuery({ priority: e.currentTarget.value })} aria-label="Priority">
            <option value="">Any priority</option>
            <For each={PRIORITIES}>{(p) => <option value={p}>{p}</option>}</For>
          </select>
          <label class="check">
            <input type="checkbox" checked={q().get('running') === '1'} onChange={(e) => setQuery({ running: e.currentTarget.checked ? '1' : '' })} />
            Agent on it
          </label>
          <label class="check" title="Tickets with unfinished blocking dependencies">
            <input type="checkbox" checked={q().get('deps') === '1'} onChange={(e) => setQuery({ deps: e.currentTarget.checked ? '1' : '' })} />
            Blocked by deps
          </label>
          <label class="check" title={`Done older than ${DONE_DAYS} days, and Won't fix`}>
            <input type="checkbox" checked={q().get('closed') === '1'} onChange={(e) => setQuery({ closed: e.currentTarget.checked ? '1' : '' })} />
            All closed
          </label>
          <Show when={filtersOn()}>
            <button class="link" onClick={() => setQuery({ q: '', epic: '', label: '', priority: '', running: '', deps: '', closed: '' })}>
              Clear filters
            </button>
          </Show>
        </div>
        <div class="row">
          <OrchestrateButton slug={props.slug} />
          <Show when={can('ticket:create')}>
            <Button
              variant="primary"
              onClick={() => {
                const epic = q().get('epic') || '';
                openCreate('ticket', { slug: props.slug, epicId: epic && epic !== 'none' ? epic : undefined });
              }}
              title="New ticket (c)"
            >
              New ticket
            </Button>
          </Show>
        </div>
      </div>

      <Show when={boardSlug() === props.slug && (boardLoaded() || tickets().length)} fallback={<div class="board-skeleton" role="status" aria-busy="true" aria-label="Loading board" />}>
        <Show
          when={!boardError() || tickets().length}
          fallback={<Empty title="Couldn't load this board">{boardError()}</Empty>}
        >
          <Show
            when={tickets().length}
            fallback={
              <Empty title={`${projectBySlug(props.slug)?.name || props.slug} has no tickets yet`}>
                <Show when={can('ticket:create')}>
                  <Button variant="primary" onClick={() => openCreate('ticket', { slug: props.slug })}>
                    Create the first ticket
                  </Button>
                </Show>
              </Empty>
            }
          >
            <div class={`board ${backlogOpen() ? 'with-backlog' : ''}`}>
              <section
                class={`column backlog ${backlogOpen() ? 'open' : 'folded'} ${dropTarget() === 'backlog' ? 'drop' : ''}`}
                {...dropProps('backlog', { drop: 'backlog', statuses: ['backlog'] })}
                aria-label="Backlog"
              >
                <button
                  class="col-head fold"
                  onClick={toggleBacklog}
                  aria-expanded={backlogOpen()}
                  title={backlogOpen() ? 'Fold the backlog' : 'Show the backlog'}
                >
                  <span class="col-name">Backlog</span>
                  <span class="count">{backlog().length}</span>
                </button>
                <Show when={backlogOpen()}>
                  <div class="col-body">
                    <For each={backlog()}>{(t) => <Card t={t} />}</For>
                  </div>
                </Show>
              </section>
              <For each={COLUMNS}>
                {(col) => (
                  <section class={`column ${dropTarget() === col.id ? 'drop' : ''}`} {...dropProps(col.id, col)} aria-label={col.label}>
                    <header class="col-head" title={col.hint}>
                      <span class="col-name">{col.label}</span>
                      <span class="count">{inColumn(col.statuses).length}</span>
                    </header>
                    <div class="col-body">
                      <For each={inColumn(col.statuses)} fallback={<p class="col-empty">{col.hint}</p>}>
                        {(t) => <Card t={t} />}
                      </For>
                    </div>
                  </section>
                )}
              </For>
            </div>
          </Show>
        </Show>
      </Show>
    </div>
  );
}

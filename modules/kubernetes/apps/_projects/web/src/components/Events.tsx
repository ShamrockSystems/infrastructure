// The event log and event subscriptions (INFRA-37-I), shared by the Events
// page, the ticket panel's Events tab and the run drawer.
//
// EventLog loads the newest page of the log for a filter, then tails it over
// SSE (EventSource, so the browser reconnects by itself and resumes from the
// last seq it saw). New events go on top; "Older" pages back by seq. The list
// is capped so a tab left open for days doesn't grow without bound.
import { For, Show, createEffect, createSignal, on, onCleanup } from 'solid-js';
import { EventFilter, EventSubscription, ProjectEvent, api } from '../api';
import { firstLine, shortId } from '../lib/format';
import { A } from '../lib/router';
import { toast } from '../lib/toast';
import { Ago, Badge, Button, Empty, SkeletonList, action, confirmAction } from '../lib/ui';
import { can, projects } from '../state';

const PAGE = 100;
const MAX_KEPT = 1000;

// Known types and families, offered as type-filter suggestions.
export const EVENT_TYPE_SUGGESTIONS = [
  'ticket.*',
  'ticket.created',
  'ticket.transitioned',
  'ticket.updated',
  'run.*',
  'run.queued',
  'run.started',
  'run.waiting',
  'run.woken',
  'run.finished',
  'run.abandoned',
  'message.posted',
  'github.*',
  'github.pull_request.*',
  'github.pull_request_review.submitted',
  'github.check_suite.requested',
  'github.check_suite.completed',
  'github.check_run.created',
  'github.check_run.completed',
  'github.issue_comment.created',
  'github.push',
  'wait.*',
  'wait.timeout',
  'wait.cancelled',
  'timer.fired',
  'capacity.changed',
  'ci.main.changed',
];

type Tone = 'ok' | 'warn' | 'bad' | 'info' | 'muted' | 'accent';

const typeTone = (type: string): Tone => {
  if (type.startsWith('ticket.')) return 'accent';
  if (type.startsWith('run.')) return 'info';
  if (type.startsWith('wait.') || type.startsWith('timer.')) return 'warn';
  if (type.startsWith('message.')) return 'ok';
  return 'muted';
};

const slugFor = (projectId?: string) => projects().find((p) => p.id === projectId)?.slug || '';

// eventSummary puts an event's data into one short line of key=value pairs.
export function eventSummary(ev: ProjectEvent): string {
  const d = ev.data || {};
  const parts: string[] = [];
  for (const [k, v] of Object.entries(d)) {
    if (v === null || v === undefined || v === '') continue;
    let s: string;
    if (Array.isArray(v)) {
      if (!v.length || v.some((x) => typeof x === 'object')) continue;
      s = v.join(',');
    } else if (typeof v === 'object') continue;
    else s = String(v);
    parts.push(`${k}=${s}`);
  }
  return firstLine(parts.join(' · '), 180);
}

type LiveState = 'off' | 'connecting' | 'live' | 'retrying';

export function EventLog(props: { filter: EventFilter; live: boolean; slug: string; showProject?: boolean; compact?: boolean }) {
  const [items, setItems] = createSignal<ProjectEvent[] | null>(null);
  const [error, setError] = createSignal('');
  const [more, setMore] = createSignal(false);
  const [liveState, setLiveState] = createSignal<LiveState>('off');
  const [openSeq, setOpenSeq] = createSignal<number | null>(null);
  let cursor = 0;
  let gen = 0;
  let source: EventSource | undefined;

  const stop = () => {
    source?.close();
    source = undefined;
  };

  const connect = (g: number) => {
    stop();
    if (!props.live || g !== gen) {
      setLiveState('off');
      return;
    }
    setLiveState('connecting');
    const src = new EventSource(api.eventStreamURL(props.filter, cursor));
    source = src;
    src.onopen = () => g === gen && setLiveState('live');
    src.onerror = () => {
      if (g === gen) setLiveState(src.readyState === EventSource.CLOSED ? 'off' : 'retrying');
    };
    src.addEventListener('event', (m) => {
      if (g !== gen) return;
      let ev: ProjectEvent;
      try {
        ev = JSON.parse((m as MessageEvent).data);
      } catch {
        return;
      }
      if (ev.seq > cursor) cursor = ev.seq;
      setItems((prev) => {
        const list = prev || [];
        if (list.some((e) => e.seq === ev.seq)) return list;
        return [ev, ...list].slice(0, MAX_KEPT);
      });
    });
  };

  // A new filter reloads the newest page, then (re)starts the tail after it.
  const filterKey = () => JSON.stringify([props.filter.project || '', props.filter.ticket || '', props.filter.types || '']);
  createEffect(
    on(filterKey, async () => {
      const g = ++gen;
      stop();
      setItems(null);
      setError('');
      setOpenSeq(null);
      try {
        const res = await api.listEvents(props.filter, { limit: PAGE });
        if (g !== gen) return;
        cursor = res.cursor;
        setItems((res.events || []).slice().reverse());
        setMore((res.events || []).length >= PAGE);
        connect(g);
      } catch (err) {
        if (g !== gen) return;
        setError(err instanceof Error ? err.message : String(err));
        setItems([]);
      }
    }),
  );
  // Turning live on or off keeps the list and only (dis)connects.
  createEffect(
    on(
      () => props.live,
      () => {
        if (items() !== null) connect(gen);
      },
      { defer: true },
    ),
  );
  onCleanup(() => {
    gen++;
    stop();
  });

  const [loadingOlder, loadOlder] = action(async () => {
    const list = items() || [];
    const oldest = list[list.length - 1];
    if (!oldest) return;
    const g = gen;
    const res = await api.listEvents(props.filter, { before_seq: oldest.seq, limit: PAGE });
    if (g !== gen) return;
    const older = (res.events || []).slice().reverse();
    setItems((prev) => [...(prev || []), ...older.filter((e) => !(prev || []).some((p) => p.seq === e.seq))]);
    setMore(older.length >= PAGE);
  });

  return (
    <div class="event-log">
      <div class="row spread event-log-head">
        <span class="small muted">
          <Show when={items()}>{(l) => `${l().length}${more() ? '+' : ''} event${l().length === 1 ? '' : 's'}`}</Show>
        </span>
        <LiveIndicator state={liveState()} />
      </div>
      <Show when={items()} fallback={<SkeletonList rows={props.compact ? 3 : 8} label="Loading events" />}>
        {(list) => (
          <Show
            when={list().length}
            fallback={
              <Show when={error()} fallback={<p class="muted">No events{props.live ? ' yet; new ones appear here as they happen' : ''}.</p>}>
                <Empty title="Couldn't load events">{error()}</Empty>
              </Show>
            }
          >
            <div class="table-wrap">
              <table class={`table events ${props.compact ? 'compact' : ''}`}>
                <thead>
                  <tr>
                    <th>When</th>
                    <th>Type</th>
                    <Show when={!props.compact}>
                      <th>Subject</th>
                    </Show>
                    <th>Details</th>
                    <Show when={!props.compact}>
                      <th>Trust</th>
                    </Show>
                  </tr>
                </thead>
                <tbody>
                  <For each={list()}>
                    {(ev) => {
                      const slug = () => slugFor(ev.project_id) || props.slug;
                      const expanded = () => openSeq() === ev.seq;
                      return (
                        <>
                          <tr
                            class={`clickable ${expanded() ? 'expanded' : ''}`}
                            onClick={(e) => {
                              if (!(e.target as HTMLElement).closest('a')) setOpenSeq(expanded() ? null : ev.seq);
                            }}
                            aria-expanded={expanded()}
                          >
                            <td class="nowrap">
                              <Ago iso={ev.time} />
                              <div class="mono muted small">#{ev.seq}</div>
                            </td>
                            <td>
                              <Badge tone={typeTone(ev.type)}>{ev.type}</Badge>
                              <Show when={ev.source !== 'projects'}>
                                <div class="muted small">via {ev.source}</div>
                              </Show>
                            </td>
                            <Show when={!props.compact}>
                              <td class="nowrap">
                                <Show when={props.showProject && slugFor(ev.project_id)}>
                                  <span class="muted small">{slugFor(ev.project_id)} · </span>
                                </Show>
                                <Show when={ev.ticket_id && ev.subject} fallback={<span class="mono">{ev.subject || '—'}</span>}>
                                  <A href={`/p/${slug()}/t/${ev.subject}`} class="mono">
                                    {ev.subject}
                                  </A>
                                </Show>
                              </td>
                            </Show>
                            <td class="event-details">
                              <span class="small">{eventSummary(ev)}</span>
                              <Show when={ev.run_id}>
                                <div class="small">
                                  <A href={`/p/${slug()}/runs/${ev.run_id}`} class="mono">
                                    run {shortId(ev.run_id)}
                                  </A>
                                  <Show when={ev.caused_by_run_id && ev.caused_by_run_id !== ev.run_id}>
                                    <span class="muted"> · by run {shortId(ev.caused_by_run_id)}</span>
                                  </Show>
                                </div>
                              </Show>
                            </td>
                            <Show when={!props.compact}>
                              <td>
                                <Show when={ev.trust_tier}>
                                  <Badge tone={ev.trust_tier === 'foreign' ? 'bad' : ev.trust_tier === 'operator' ? 'ok' : 'muted'}>{ev.trust_tier!}</Badge>
                                </Show>
                              </td>
                            </Show>
                          </tr>
                          <Show when={expanded()}>
                            <tr class="expanded event-json">
                              <td colSpan={props.compact ? 3 : 5}>
                                <pre class="brief">{JSON.stringify(ev, null, 2)}</pre>
                              </td>
                            </tr>
                          </Show>
                        </>
                      );
                    }}
                  </For>
                </tbody>
              </table>
            </div>
            <Show when={more()}>
              <div class="row end">
                <Button size="sm" onClick={() => void loadOlder()} busy={loadingOlder()}>
                  Older
                </Button>
              </div>
            </Show>
          </Show>
        )}
      </Show>
    </div>
  );
}

function LiveIndicator(props: { state: LiveState }) {
  const label = () => ({ off: 'Paused', connecting: 'Connecting…', live: 'Live', retrying: 'Reconnecting…' })[props.state];
  return (
    <span class={`live-indicator small ${props.state}`} role="status" title="New events stream in over SSE">
      <span class={`dot ${props.state === 'live' ? 'accent pulse' : props.state === 'retrying' ? 'bad' : ''}`} /> {label()}
    </span>
  );
}

// describeFilter says what a subscription's prefilter matches.
export function describeFilter(s: EventSubscription): string {
  const f = s.filter || {};
  const parts: string[] = [];
  if (f.types?.length) parts.push(f.types.join(', '));
  if (f.ticket) parts.push(`ticket ${f.ticket}`);
  if (f.subject) parts.push(`subject ${f.subject}`);
  if (f.source) parts.push(`from ${f.source}`);
  if (f.min_trust) parts.push(`trust ≥ ${f.min_trust}`);
  return parts.join(' · ') || 'any event';
}

const SUB_TONE: Record<string, Tone> = { open: 'info', fired: 'ok', cancelled: 'muted', expired: 'warn' };

// SubscriptionsTable lists subscriptions with a cancel button for open
// ones; the server checks project:manage and the CSRF token as well.
export function SubscriptionsTable(props: { subs: EventSubscription[]; slug: string; onChanged: () => void; compact?: boolean }) {
  const [busy, cancel] = action(async (s: EventSubscription) => {
    const ok = await confirmAction({
      title: s.owner_kind === 'rule' ? 'Disable this rule subscription?' : 'Cancel this wait?',
      body:
        s.owner_kind === 'run'
          ? 'If it is the run’s last open wait, the run is woken with a wait.cancelled event and carries on with its task.'
          : s.owner_kind === 'rule'
            ? 'This server-side rule stops matching events; re-enable it in project settings to recreate it.'
            : 'The trigger stops matching events.',
      confirm: s.owner_kind === 'rule' ? 'Disable' : 'Cancel wait',
      danger: true,
    });
    if (!ok) return;
    await api.cancelSubscription(s.id);
    toast(s.owner_kind === 'rule' ? 'Rule subscription disabled' : 'Wait cancelled');
    props.onChanged();
  });
  const canCancel = () => can('project:manage');
  return (
    <div class="table-wrap">
      <table class="table subscriptions">
        <thead>
          <tr>
            <th>Status</th>
            <Show when={!props.compact}>
              <th>Owner</th>
            </Show>
            <th>Waiting for</th>
            <th>Created</th>
            <th>Deadline</th>
            <th title="Events that matched">Matches</th>
            <Show when={canCancel()}>
              <th />
            </Show>
          </tr>
        </thead>
        <tbody>
          <For each={props.subs}>
            {(s) => {
              const slug = () => s.project_slug || props.slug;
              return (
                <tr>
                  <td>
                    <Badge tone={SUB_TONE[s.status] || 'muted'}>{s.status}</Badge>
                    <Show when={s.fired_seq}>
                      <div class="mono muted small">at #{s.fired_seq}</div>
                    </Show>
                  </td>
                  <Show when={!props.compact}>
                    <td class="nowrap">
                      <Show when={s.owner_kind === 'run' && s.run_id} fallback={<span class="muted">{s.owner_kind}</span>}>
                        <A href={`/p/${slug()}/runs/${s.run_id}`} class="mono">
                          run {shortId(s.run_id)}
                        </A>
                      </Show>
                      <Show when={s.ticket_key}>
                        <div>
                          <A href={`/p/${slug()}/t/${s.ticket_key}`} class="mono small">
                            {s.ticket_key}
                          </A>
                        </div>
                      </Show>
                    </td>
                  </Show>
                  <td class="sub-filter">
                    <Show when={s.note}>
                      <div>{s.note!.startsWith('rule:') ? `rule ${s.note!.slice('rule:'.length)}` : s.note}</div>
                    </Show>
                    <div class={`mono small ${s.note ? 'muted' : ''}`}>{describeFilter(s)}</div>
                    <Show when={s.where}>
                      <div class="mono small muted" title="CEL where expression">
                        where {s.where}
                      </div>
                    </Show>
                    <div class="mono muted small">after #{s.after_seq}</div>
                  </td>
                  <td class="nowrap">
                    <Ago iso={s.created_at} />
                  </td>
                  <td class="nowrap">
                    <Ago iso={s.expires_at} />
                  </td>
                  <td>{s.match_count}</td>
                  <Show when={canCancel()}>
                    <td>
                      <Show when={s.status === 'open'}>
                        <Button size="sm" variant="danger" busy={busy()} onClick={() => void cancel(s)}>
                          Cancel
                        </Button>
                      </Show>
                    </td>
                  </Show>
                </tr>
              );
            }}
          </For>
        </tbody>
      </table>
    </div>
  );
}

// useSubscriptions loads subscriptions for a filter and refreshes them every
// 15 s while the tab is visible.
export function useSubscriptions(filter: () => { project?: string; run?: string; ticket?: string; status?: string }) {
  const [subs, setSubs] = createSignal<EventSubscription[] | null>(null);
  const [error, setError] = createSignal('');
  let seq = 0;
  const load = async () => {
    const s = ++seq;
    try {
      const res = await api.listSubscriptions({ ...filter(), limit: 200 });
      if (s !== seq) return;
      setSubs(res.subscriptions || []);
      setError('');
    } catch (err) {
      if (s !== seq) return;
      setError(err instanceof Error ? err.message : String(err));
      if (!subs()) setSubs([]);
    }
  };
  createEffect(
    on(
      () => JSON.stringify(filter()),
      () => {
        setSubs(null);
        void load();
      },
    ),
  );
  const timer = setInterval(() => document.visibilityState === 'visible' && void load(), 15_000);
  onCleanup(() => clearInterval(timer));
  return { subs, error, reload: load };
}

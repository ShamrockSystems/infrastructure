// A ticket, in a drawer over the board. Title, status, priority, epic,
// labels and PR save as you change them; the description has an explicit
// edit mode with a preview. One timeline holds the Discord thread and the
// audit trail, saying what changed. Runs on the ticket are listed with a
// way to start one.
import { For, Show, createMemo, createSignal, onCleanup, onMount } from 'solid-js';
import { AgentRun, ChannelMessage, PRIORITIES, Priority, STATUSES, Ticket, TicketEvent, TicketStatus, api, isActiveRun, statusLabel } from '../api';
import { LabelsInput, OutcomeBadge, PriorityIcon, RoleBadge, RunStatusBadge, TicketFlags, runModel } from '../components/bits';
import { MarkdownEditor } from '../components/CreateDialogs';
import { DispatchDialog } from '../components/DispatchDialog';
import { moveTicket } from '../components/move';
import { duration, firstLine, fullDate, prNumber } from '../lib/format';
import { A } from '../lib/router';
import { toast, toastError } from '../lib/toast';
import { Ago, Badge, Button, CopyButton, Dialog, Empty, Markdown, action } from '../lib/ui';
import { can, epics, me, normTicket, tickets, upsertTicket } from '../state';

type Entry = { at: string; kind: 'message'; m: ChannelMessage } | { at: string; kind: 'event'; e: TicketEvent };

export function TicketPanel(props: { ticketKey: string; slug: string; onClose: () => void }) {
  const [ticket, setTicket] = createSignal<Ticket | null>(null);
  const [events, setEvents] = createSignal<TicketEvent[]>([]);
  const [messages, setMessages] = createSignal<ChannelMessage[]>([]);
  const [runs, setRuns] = createSignal<AgentRun[]>([]);
  const [missing, setMissing] = createSignal('');
  const [editingTitle, setEditingTitle] = createSignal(false);
  const [descDraft, setDescDraft] = createSignal<string | null>(null);
  const [reply, setReply] = createSignal('');
  const [dispatching, setDispatching] = createSignal(false);
  let timelineEnd: HTMLDivElement | undefined;

  const load = async (silent = false) => {
    try {
      const [data, rs] = await Promise.all([api.getTicket(props.ticketKey), api.listRuns({ ticket: props.ticketKey, limit: 20 })]);
      const t = normTicket(data.ticket);
      const grew = (data.messages || []).length + (data.events || []).length > messages().length + events().length;
      // Don't overwrite a title being typed.
      if (!editingTitle() || !ticket()) setTicket(t);
      setEvents(data.events || []);
      setMessages(data.messages || []);
      setRuns(rs || []);
      upsertTicket(t);
      if (!silent || grew) queueMicrotask(() => timelineEnd?.scrollIntoView({ block: 'end' }));
    } catch (err) {
      if (!silent) setMissing(err instanceof Error ? err.message : String(err));
    }
  };

  onMount(() => {
    void load();
    const timer = setInterval(() => document.visibilityState === 'visible' && void load(true), 10_000);
    onCleanup(() => clearInterval(timer));
  });

  const save = async (patch: Record<string, unknown>, what: string) => {
    const t = ticket();
    if (!t) return;
    try {
      const updated = normTicket(await api.updateTicket(t.key, patch));
      setTicket({ ...t, ...updated, lease: t.lease, active_run_count: t.active_run_count });
      upsertTicket(updated);
      toast(`Saved ${what}`);
      void load(true);
    } catch (err) {
      toastError(err, `Couldn't save ${what}`);
    }
  };

  const setStatus = async (to: TicketStatus) => {
    const t = ticket();
    if (!t) return;
    const updated = await moveTicket(t, to);
    if (updated) {
      setTicket({ ...t, ...normTicket(updated), lease: t.lease });
      void load(true);
    } else setTicket({ ...t }); // put the select back
  };

  const [sending, send] = action(async () => {
    const t = ticket();
    if (!t || !reply().trim()) return;
    await api.postMessage('ticket', t.id, reply().trim());
    setReply('');
    await load(true);
  });

  const [savingDesc, saveDesc] = action(async () => {
    const d = descDraft();
    if (d === null) return;
    await save({ body_md: d }, 'the description');
    setDescDraft(null);
  });

  const [, createChannel] = action(async () => {
    await api.createTicketChannel(props.ticketKey);
    toast('Discord channel created');
    await load(true);
  });

  const epicName = (id?: string) => epics().find((e) => e.id === id)?.title;
  const allLabels = createMemo(() => [...new Set(tickets().flatMap((t) => t.labels))].sort());
  const timeline = createMemo<Entry[]>(() =>
    [...messages().map((m) => ({ at: m.created_at, kind: 'message' as const, m })), ...events().map((e) => ({ at: e.created_at, kind: 'event' as const, e }))].sort(
      (a, b) => new Date(a.at).getTime() - new Date(b.at).getTime(),
    ),
  );
  const dirty = () => Boolean(reply().trim()) || (descDraft() !== null && descDraft() !== ticket()?.body_md);
  const canEdit = () => can('ticket:edit');

  return (
    <Dialog
      variant="drawer"
      size="lg"
      onClose={props.onClose}
      dirty={dirty}
      title={
        <span class="row">
          <span class="mono muted">{props.ticketKey}</span>
          <Show when={ticket()}>{(t) => <PriorityIcon priority={t().priority} />}</Show>
        </span>
      }
      headerExtra={<CopyButton text={`${location.origin}/t/${props.ticketKey}`} label="Copy link" />}
    >
      <Show when={ticket()} fallback={<Show when={missing()} fallback={<div class="loading">Loading…</div>}>{<Empty title="Couldn't open this ticket">{missing()}</Empty>}</Show>}>
        {(t) => (
          <div class="ticket">
            <div class="ticket-main">
              <textarea
                class="title-input"
                rows={1}
                value={t().title}
                readOnly={!canEdit()}
                aria-label="Title"
                onFocus={() => setEditingTitle(true)}
                onInput={(e) => {
                  e.currentTarget.style.height = 'auto';
                  e.currentTarget.style.height = `${e.currentTarget.scrollHeight}px`;
                }}
                onKeyDown={(e) => {
                  if (e.key === 'Enter') {
                    e.preventDefault();
                    e.currentTarget.blur();
                  } else if (e.key === 'Escape') {
                    e.preventDefault();
                    e.currentTarget.value = t().title;
                    e.currentTarget.blur();
                  }
                }}
                onBlur={(e) => {
                  setEditingTitle(false);
                  const v = e.currentTarget.value.trim();
                  if (v && v !== t().title) void save({ title: v }, 'the title');
                  else e.currentTarget.value = t().title;
                }}
                ref={(el) => queueMicrotask(() => (el.style.height = `${el.scrollHeight}px`))}
              />
              <div class="row">
                <TicketFlags ticket={t()} />
                <Show when={t().source_trust === 'foreign'}>
                  <Badge tone="bad" title="Created by a foreign agent: needs swarm-eligible before any run touches it">
                    foreign
                  </Badge>
                </Show>
              </div>

              <section class="section">
                <div class="section-head">
                  <h3>Description</h3>
                  <Show when={canEdit() && descDraft() === null}>
                    <Button size="sm" variant="ghost" onClick={() => setDescDraft(t().body_md || '')}>
                      Edit
                    </Button>
                  </Show>
                </div>
                <Show
                  when={descDraft() !== null}
                  fallback={
                    <Show when={t().body_md?.trim()} fallback={<p class="muted">No description. Agents work from this: say what done looks like.</p>}>
                      <Markdown source={t().body_md} />
                    </Show>
                  }
                >
                  <MarkdownEditor value={descDraft() || ''} onInput={setDescDraft} rows={14} onSubmit={() => void saveDesc()} autofocus />
                  <div class="row end">
                    <span class="muted small">Ctrl+Enter to save</span>
                    <Button onClick={() => setDescDraft(null)}>Cancel</Button>
                    <Button variant="primary" busy={savingDesc()} onClick={() => void saveDesc()}>
                      Save
                    </Button>
                  </div>
                </Show>
              </section>

              <section class="section">
                <div class="section-head">
                  <h3>Agent runs</h3>
                  <Show when={can('run:dispatch')}>
                    <Button size="sm" variant="primary" onClick={() => setDispatching(true)}>
                      Start an agent…
                    </Button>
                  </Show>
                </div>
                <Show when={runs().length} fallback={<p class="muted">No runs yet.</p>}>
                  <ul class="run-list">
                    <For each={runs()}>
                      {(r) => (
                        <li>
                          <A href={`/p/${props.slug}/runs/${r.id}`} class="run-row">
                            <RunStatusBadge status={r.status} />
                            <RoleBadge role={r.assumed_role} />
                            <span class="run-model">{runModel(r)}</span>
                            <OutcomeBadge outcome={r.outcome} />
                            <span class="run-summary muted">{firstLine(r.outcome_summary || r.last_error, 90)}</span>
                            <span class="muted small">
                              <Show when={isActiveRun(r)} fallback={<Ago iso={r.finished_at || r.created_at} />}>
                                {duration(r.started_at || r.created_at)}
                              </Show>
                            </span>
                          </A>
                        </li>
                      )}
                    </For>
                  </ul>
                </Show>
              </section>

              <section class="section">
                <div class="section-head">
                  <h3>Activity</h3>
                  <span class="muted small">{t().discord_channel_id ? 'Mirrored to its Discord channel' : me()?.discord_enabled ? "Mirrored to the project's Discord channel" : ''}</span>
                </div>
                <ol class="timeline">
                  <For each={timeline()} fallback={<li class="muted">Nothing yet.</li>}>
                    {(en) => (en.kind === 'message' ? <MessageItem m={en.m} /> : <EventItem e={en.e} epicName={epicName} />)}
                  </For>
                </ol>
                <div ref={timelineEnd} />
                <Show when={can('discord:post_message')}>
                  <form
                    class="composer"
                    onSubmit={(e) => {
                      e.preventDefault();
                      void send();
                    }}
                  >
                    <textarea
                      rows={2}
                      placeholder={t().labels.includes('needs-info') ? 'Answer the questions above…' : 'Write to the thread… (Ctrl+Enter to send)'}
                      value={reply()}
                      onInput={(e) => setReply(e.currentTarget.value)}
                      onKeyDown={(e) => {
                        if (e.key === 'Enter' && (e.ctrlKey || e.metaKey)) {
                          e.preventDefault();
                          void send();
                        }
                      }}
                    />
                    <Button type="submit" variant="primary" busy={sending()} disabled={!reply().trim()}>
                      Send
                    </Button>
                  </form>
                </Show>
              </section>
            </div>

            <aside class="ticket-side">
              <Prop label="Status">
                <select
                  value={t().status}
                  disabled={!can('ticket:transition')}
                  onChange={(e) => void setStatus(e.currentTarget.value as TicketStatus)}
                  title={STATUSES.find((s) => s.id === t().status)?.hint}
                >
                  <For each={STATUSES}>{(s) => <option value={s.id}>{s.label}</option>}</For>
                </select>
              </Prop>
              <Prop label="Priority">
                <select value={t().priority} disabled={!canEdit()} onChange={(e) => void save({ priority: e.currentTarget.value as Priority }, 'the priority')}>
                  <For each={PRIORITIES}>{(p) => <option value={p}>{p}</option>}</For>
                </select>
              </Prop>
              <Prop label="Epic">
                <select value={t().epic_id || ''} disabled={!canEdit()} onChange={(e) => void save({ epic_id: e.currentTarget.value || null }, 'the epic')}>
                  <option value="">None</option>
                  <For each={epics().filter((e) => e.status === 'open' || e.id === t().epic_id)}>{(ep) => <option value={ep.id}>{ep.title}</option>}</For>
                </select>
              </Prop>
              <Prop label="Labels" group>
                <Show when={canEdit()} fallback={<span>{t().labels.join(', ') || '—'}</span>}>
                  <LabelsInput value={t().labels} suggestions={allLabels()} onChange={(v) => void save({ labels: v, set_labels: true }, 'the labels')} />
                </Show>
              </Prop>
              <Prop label="Pull request">
                <Show when={t().pr_url && !canEdit()}>
                  <a href={t().pr_url} target="_blank" rel="noopener noreferrer">
                    #{prNumber(t().pr_url)}
                  </a>
                </Show>
                <Show when={canEdit()}>
                  <div class="pr-field">
                    <input
                      value={t().pr_url || ''}
                      placeholder="https://github.com/…/pull/123"
                      onKeyDown={(e) => e.key === 'Enter' && e.currentTarget.blur()}
                      onBlur={(e) => {
                        const v = e.currentTarget.value.trim();
                        if (v !== (t().pr_url || '')) void save({ pr_url: v }, 'the PR link');
                      }}
                    />
                    <Show when={t().pr_url}>
                      <a href={t().pr_url} target="_blank" rel="noopener noreferrer" title="Open the PR">
                        ↗
                      </a>
                    </Show>
                  </div>
                </Show>
              </Prop>
              <Show when={t().lease}>
                {(l) => (
                  <Prop label="Lease">
                    <span>{l().holder_label}</span>
                    <span class="muted small">
                      until <Ago iso={l().expires_at} />
                    </span>
                  </Prop>
                )}
              </Show>
              <Show when={me()?.discord_enabled}>
                <Prop label="Discord">
                  <Show
                    when={t().discord_channel_id}
                    fallback={
                      <Show when={can('discord:create_channel')} fallback={<span class="muted">Project channel</span>}>
                        <Button size="sm" onClick={() => void createChannel()}>
                          Give it a channel
                        </Button>
                      </Show>
                    }
                  >
                    <span>Own channel</span>
                  </Show>
                </Prop>
              </Show>
              <Prop label="Created">
                <span title={fullDate(t().created_at)}>
                  <Ago iso={t().created_at} />
                </span>
              </Prop>
              <Prop label="Updated">
                <Ago iso={t().updated_at} />
              </Prop>
              <Show when={t().assignee_role}>
                <Prop label="Assigned role">
                  <span>{t().assignee_role}</span>
                </Prop>
              </Show>
            </aside>
          </div>
        )}
      </Show>
      <Show when={dispatching() && ticket()}>
        <DispatchDialog ticket={ticket()!} onClose={() => setDispatching(false)} onQueued={() => void load(true)} />
      </Show>
    </Dialog>
  );
}

function Prop(props: { label: string; children: any; group?: boolean }) {
  return (
    <div class="prop" role={props.group ? 'group' : undefined}>
      <span class="prop-label">{props.label}</span>
      <div class="prop-value">{props.children}</div>
    </div>
  );
}

function MessageItem(props: { m: ChannelMessage }) {
  const m = () => props.m;
  const isAgent = () => ['mcp', 'runner'].includes(m().source) || Boolean(m().assumed_role && m().assumed_role !== 'operator');
  return (
    <li class={`tl-msg ${isAgent() ? 'agent' : ''} ${m().trust_tier === 'foreign' ? 'foreign' : ''}`}>
      <div class="tl-head">
        <strong>{m().author_display}</strong>
        <Show when={m().trust_tier === 'foreign'}>
          <Badge tone="bad">foreign</Badge>
        </Show>
        <span class="muted small">
          via {m().source} · <Ago iso={m().created_at} />
        </span>
      </div>
      <Markdown source={m().content} breaks />
    </li>
  );
}

const FIELD_NAMES: Record<string, string> = { title: 'title', priority: 'priority', labels: 'labels', epic_id: 'epic', pr_url: 'PR', assignee_role: 'assigned role' };

// describeEvent says what an audit event did, in words.
function describeEvent(e: TicketEvent, epicName: (id?: string) => string | undefined): string[] {
  const p = e.payload || {};
  switch (e.kind) {
    case 'created':
      return [`created it in ${statusLabel(String(p.status || 'triage'))}`];
    case 'transition':
      return [`moved it from ${statusLabel(String(p.from))} to ${statusLabel(String(p.to))}`];
    case 'updated': {
      const ch = (p.changes || null) as Record<string, any> | null;
      if (!ch) return ['edited it'];
      const out: string[] = [];
      for (const [k, v] of Object.entries(ch)) {
        if (k === 'body_md') out.push('edited the description');
        else if (k === 'labels') {
          const from: string[] = v.from || [];
          const to: string[] = v.to || [];
          const added = to.filter((l) => !from.includes(l));
          const removed = from.filter((l) => !to.includes(l));
          if (added.length) out.push(`labelled it ${added.join(', ')}`);
          if (removed.length) out.push(`removed the label${removed.length > 1 ? 's' : ''} ${removed.join(', ')}`);
        } else if (k === 'epic_id') out.push(v.to ? `moved it to epic ${epicName(v.to) || 'another epic'}` : 'took it out of its epic');
        else if (k === 'pr_url') out.push(v.to ? `linked PR #${prNumber(v.to) || v.to}` : 'unlinked the PR');
        else if (k === 'title') out.push(`renamed it from “${v.from}”`);
        else out.push(`changed ${FIELD_NAMES[k] || k} from ${v.from || 'none'} to ${v.to || 'none'}`);
      }
      return out.length ? out : ['saved it unchanged'];
    }
  }
  return [e.kind.replace(/_/g, ' ')];
}

function EventItem(props: { e: TicketEvent; epicName: (id?: string) => string | undefined }) {
  return (
    <li class="tl-event">
      <span class="tl-dot" />
      <span>
        <strong>{props.e.actor_display || 'System'}</strong>
        <Show when={props.e.assumed_role}>
          <span class="muted"> ({props.e.assumed_role})</span>
        </Show>{' '}
        {describeEvent(props.e, props.epicName).join(', ')}
        <span class="muted small">
          {' · '}
          <Ago iso={props.e.created_at} />
        </span>
      </span>
    </li>
  );
}

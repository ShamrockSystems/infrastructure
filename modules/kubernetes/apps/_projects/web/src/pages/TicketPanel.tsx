// A ticket, in a drawer over the board. Title, status, priority, epic,
// labels and PR save as you change them; the description has an explicit
// edit mode with a preview. One timeline holds the ticket's messages from
// its Discord thread (a bare public thread in the project's board channel)
// and the audit trail, saying what changed. Runs on the ticket are listed
// with a way to start one.
import { For, Show, batch, createMemo, createSignal, onCleanup, onMount } from 'solid-js';
import { AgentRun, ChannelMessage, Clarification, Epic, PRIORITIES, Priority, STATUSES, Ticket, TicketEvent, TicketStatus, api, isActiveRun, statusLabel } from '../api';
import { ClarificationCard } from '../components/Clarification';
import { LabelsInput, OutcomeBadge, PriorityIcon, RoleBadge, RunStatusBadge, TicketFlags, TicketStatusBadge, WaitingBadge, describeBlockers, runModel } from '../components/bits';
import { EventLog } from '../components/Events';
import { MarkdownEditor, openCreate } from '../components/CreateDialogs';
import { DispatchDialog } from '../components/DispatchDialog';
import { moveTicket } from '../components/move';
import { duration, firstLine, fullDate, prNumber } from '../lib/format';
import { A } from '../lib/router';
import { toast, toastError } from '../lib/toast';
import { replaceStable, sameValue } from '../lib/stable';
import { Ago, Badge, Button, CopyButton, Dialog, Empty, Markdown, Segmented, Select, Skeleton, SkeletonList, action } from '../lib/ui';
import { activeRuns, boardLoaded, boardSlug, can, epics, me, normTicket, refreshBoard, tickets, upsertTicket } from '../state';

type Entry = { at: string; kind: 'message'; m: ChannelMessage } | { at: string; kind: 'event'; e: TicketEvent };

export function TicketPanel(props: { ticketKey: string; slug: string; onClose: () => void }) {
  const [ticket, setTicket] = createSignal<Ticket | null>(null);
  const [events, setEvents] = createSignal<TicketEvent[]>([]);
  const [messages, setMessages] = createSignal<ChannelMessage[]>([]);
  const [clarifications, setClarifications] = createSignal<Clarification[]>([]);
  const [runs, setRuns] = createSignal<AgentRun[]>([]);
  const [missing, setMissing] = createSignal('');
  const [editingTitle, setEditingTitle] = createSignal(false);
  const [descDraft, setDescDraft] = createSignal<string | null>(null);
  const [reply, setReply] = createSignal('');
  const [dispatching, setDispatching] = createSignal(false);
  const [depError, setDepError] = createSignal('');
  // The Activity section's tab: the thread and audit trail, or the ticket's
  // entries in the event log (live).
  const [tab, setTab] = createSignal<'thread' | 'events'>('thread');
  let timelineEnd: HTMLDivElement | undefined;
  let mutating = 0;
  let loadSeq = 0;

  const load = async (silent = false) => {
    if (silent && mutating > 0) return;
    const seq = ++loadSeq;
    try {
      const [data, rs] = await Promise.all([api.getTicket(props.ticketKey), api.listRuns({ ticket: props.ticketKey, limit: 20 })]);
      if (seq !== loadSeq || (silent && mutating > 0)) return;
      const t = normTicket(data.ticket);
      const grew = (data.messages || []).length + (data.events || []).length > messages().length + events().length;
      batch(() => {
        // Don't overwrite a title being typed.
        if (!editingTitle() || !ticket()) setTicket((prev) => (prev && sameValue(prev, t) ? prev : t));
        setEvents((prev) => replaceStable(prev, data.events || [], (e) => e.id));
        setMessages((prev) => replaceStable(prev, data.messages || [], (m) => m.id));
        setClarifications((prev) => replaceStable(prev, data.clarifications || [], (c) => c.id));
        setRuns((prev) => replaceStable(prev, rs || [], (r) => r.id));
        upsertTicket(t, true, true);
        setMissing('');
      });
      if (!silent || grew) queueMicrotask(() => timelineEnd?.scrollIntoView({ block: 'end' }));
    } catch (err) {
      if (!silent && seq === loadSeq) setMissing(err instanceof Error ? err.message : String(err));
    }
  };

  onMount(() => {
    void load();
    const timer = setInterval(() => document.visibilityState === 'visible' && void load(true), 10_000);
    onCleanup(() => clearInterval(timer));
  });

  const applyOptimistic = (t: Ticket, patch: Record<string, unknown>): Ticket => {
    const next = { ...t };
    if ('title' in patch) next.title = String(patch.title);
    if ('priority' in patch) next.priority = patch.priority as Priority;
    if ('epic_id' in patch) next.epic_id = patch.epic_id ? String(patch.epic_id) : undefined;
    if ('labels' in patch) next.labels = Array.isArray(patch.labels) ? (patch.labels as string[]) : [];
    if ('pr_url' in patch) next.pr_url = String(patch.pr_url);
    if ('body_md' in patch) next.body_md = String(patch.body_md);
    return next;
  };

  // Apply only the fields a PATCH touched, so a slower response for one
  // field cannot undo a newer change to another.
  const applySavedFields = (cur: Ticket, source: Ticket, patch: Record<string, unknown>): Ticket => {
    const next = { ...cur };
    if ('title' in patch) next.title = source.title;
    if ('priority' in patch) next.priority = source.priority;
    if ('epic_id' in patch) next.epic_id = source.epic_id;
    if ('labels' in patch) next.labels = source.labels;
    if ('pr_url' in patch) next.pr_url = source.pr_url;
    if ('body_md' in patch) next.body_md = source.body_md;
    if (source.updated_at) next.updated_at = source.updated_at;
    return next;
  };

  const save = async (patch: Record<string, unknown>, what: string) => {
    const t = ticket();
    if (!t) return;
    let ok = false;
    mutating++;
    try {
      const optimistic = applyOptimistic(t, patch);
      setTicket((cur) => (cur && cur.id === t.id ? optimistic : cur));
      upsertTicket(optimistic, false, true);
      const updated = normTicket(await api.updateTicket(t.key, patch));
      const merged = applySavedFields(ticket() || updated, updated, patch);
      setTicket((cur) => (cur && cur.id === t.id ? applySavedFields(cur, updated, patch) : merged));
      upsertTicket(merged, false, true);
      toast(`Saved ${what}`);
      ok = true;
    } catch (err) {
      const reverted = applySavedFields(ticket() || t, t, patch);
      setTicket((cur) => (cur && cur.id === t.id ? applySavedFields(cur, t, patch) : reverted));
      upsertTicket(reverted, false, true);
      toastError(err, `Couldn't save ${what}`);
    } finally {
      mutating--;
    }
    if (ok) void load(true);
  };

  const setStatus = async (to: TicketStatus) => {
    const t = ticket();
    if (!t || t.status === to) return;
    mutating++;
    let updated: Ticket | undefined;
    setTicket((cur) => (cur && cur.id === t.id ? { ...cur, status: to } : cur));
    try {
      updated = await moveTicket(t, to);
      if (updated) {
        const next = normTicket(updated);
        setTicket((cur) => (cur && cur.id === t.id ? { ...cur, status: next.status, pr_url: next.pr_url, updated_at: next.updated_at } : next));
      } else {
        setTicket((cur) => (cur && cur.id === t.id ? { ...cur, status: t.status, pr_url: t.pr_url } : cur));
      }
    } finally {
      mutating--;
    }
    if (updated) void load(true);
  };

  const applyDetail = (raw: Ticket) => {
    const next = normTicket(raw);
    setTicket((cur) => (cur && cur.id === next.id ? next : cur));
    upsertTicket(next, true, true);
  };

  const closed = () => {
    const st = ticket()?.status;
    return st === 'done' || st === 'wontfix';
  };

  const errorMessage = (err: unknown) => (err instanceof Error ? err.message : String(err));

  const addDependency = async (blockerKey: string) => {
    const t = ticket();
    if (!t || !blockerKey) return;
    setDepError('');
    let ok = false;
    mutating++;
    try {
      applyDetail(await api.addDependency(t.key, blockerKey));
      toast(`Added blocker ${blockerKey}`);
      ok = true;
    } catch (err) {
      setDepError(errorMessage(err));
      toastError(err, "Couldn't add the dependency");
    } finally {
      mutating--;
    }
    if (ok) void load(true);
  };

  const removeDependency = async (blockerKey: string) => {
    const t = ticket();
    if (!t) return;
    setDepError('');
    let ok = false;
    mutating++;
    try {
      applyDetail(await api.removeDependency(t.key, blockerKey));
      toast(`Removed blocker ${blockerKey}`);
      ok = true;
    } catch (err) {
      setDepError(errorMessage(err));
      toastError(err, "Couldn't remove the dependency");
    } finally {
      mutating--;
    }
    if (ok) void load(true);
  };

  const unlinkParent = async () => {
    const t = ticket();
    if (!t) return;
    setDepError('');
    let ok = false;
    mutating++;
    try {
      applyDetail(await api.setParent(t.key, null));
      toast('Unlinked from its parent');
      ok = true;
    } catch (err) {
      setDepError(errorMessage(err));
      toastError(err, "Couldn't unlink the parent");
    } finally {
      mutating--;
    }
    if (ok) void load(true);
  };

  const unlinkSubtask = async (key: string) => {
    let ok = false;
    mutating++;
    try {
      await api.setParent(key, null);
      toast(`Unlinked ${key}`);
      ok = true;
    } catch (err) {
      toastError(err, `Couldn't unlink ${key}`);
    } finally {
      mutating--;
    }
    if (ok) {
      await load(true);
      void refreshBoard();
    }
  };

  const subtaskTicket = (key: string) => tickets().find((x) => x.key === key);
  const subtaskRuns = (key: string) => activeRuns().filter((r) => r.ticket_key === key);
  const blockerCandidates = createMemo(() => {
    const t = ticket();
    if (!t) return [];
    const linked = new Set(t.blocked_by.map((b) => b.key));
    return tickets()
      .filter((x) => x.project_slug === props.slug && x.key !== t.key && !linked.has(x.key))
      .sort((a, b) => a.key.localeCompare(b.key, undefined, { numeric: true }));
  });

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

  const epicName = (id?: string) => epics().find((e) => e.id === id)?.title;
  const allLabels = createMemo(() => [...new Set(tickets().flatMap((t) => t.labels))].sort());
  const epicOptions = createMemo<Epic[]>(() => {
    const chosen = ticket()?.epic_id;
    const list = epics().filter((e) => e.status === 'open' || e.id === chosen);
    if (!chosen || list.some((e) => e.id === chosen)) return list;
    const selected = epics().find((e) => e.id === chosen);
    return selected ? [...list, selected] : [...list, { id: chosen, project_id: '', slug: '', title: 'Selected epic', description: '', status: 'closed' }];
  });
  const openClarifications = createMemo(() => clarifications().filter((c) => c.status === 'open'));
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
      <Show when={ticket()} fallback={<Show when={missing()} fallback={<TicketSkeleton />}>{<Empty title="Couldn't open this ticket">{missing()}</Empty>}</Show>}>
        {(t) => (
          <div class="ticket">
            <div class="ticket-main">
              <Show when={t().parent}>
                {(p) => (
                  <div class="parent-crumb">
                    <span class="muted small">Subtask of</span>
                    <A href={`/p/${props.slug}/t/${p().key}`} class="parent-link">
                      <span class="mono">{p().key}</span> {p().title}
                    </A>
                    <TicketStatusBadge status={p().status} />
                    <Show when={canEdit() && !closed()}>
                      <Button size="sm" variant="ghost" title={`Unlink from ${p().key}`} onClick={() => void unlinkParent()}>
                        Unlink
                      </Button>
                    </Show>
                  </div>
                )}
              </Show>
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

              <For each={openClarifications()}>
                {(c) => <ClarificationCard clarification={c} onAnswered={() => void load(true)} />}
              </For>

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
                  <h3>
                    Subtasks
                    <Show when={t().subtask_total > 0}>
                      <span class="muted small"> · {t().subtask_done}/{t().subtask_total} done</span>
                    </Show>
                  </h3>
                  <Show when={can('ticket:create') && !closed()}>
                    <Button
                      size="sm"
                      variant="ghost"
                      onClick={() => openCreate('ticket', { slug: props.slug, parentKey: t().key, epicId: t().epic_id })}
                    >
                      Add subtask
                    </Button>
                  </Show>
                </div>
                <Show when={t().subtasks.length} fallback={<p class="muted">No subtasks.</p>}>
                  <ul class="rel-list">
                    <For each={t().subtasks}>
                      {(s) => (
                        <li class="rel-row">
                          <A href={`/p/${props.slug}/t/${s.key}`} class="rel-key">
                            {s.key}
                          </A>
                          <A href={`/p/${props.slug}/t/${s.key}`} class="rel-title">
                            {s.title}
                          </A>
                          <TicketStatusBadge status={s.status} />
                          <Show when={subtaskRuns(s.key).length}>
                            <span class="small running">
                              <span class="dot accent pulse" /> {subtaskRuns(s.key).map(runModel).join(', ')}
                            </span>
                          </Show>
                          <Show when={subtaskTicket(s.key)?.lease}>
                            <span class="muted small">leased by {subtaskTicket(s.key)!.lease!.holder_label}</span>
                          </Show>
                          <Show when={canEdit() && s.status !== 'done' && s.status !== 'wontfix'}>
                            <Button size="sm" variant="ghost" title={`Unlink ${s.key} from ${t().key}`} onClick={() => void unlinkSubtask(s.key)}>
                              Unlink
                            </Button>
                          </Show>
                        </li>
                      )}
                    </For>
                  </ul>
                </Show>
              </section>

              <section class="section">
                <div class="section-head">
                  <h3>Dependencies</h3>
                </div>
                <Show when={t().dependency_blocked}>
                  <div class="callout warn dep-blocked-note">
                    Blocked by unfinished dependencies: {describeBlockers(t()) || 'unfinished dependencies'}. Dispatch and forward transitions (ready, in progress,
                    in review, done) are refused until every blocker is done or won't fix, except that a valid stacked dependency allows dispatch/review and
                    progression (not done); invalidated stacked edges must be re-stacked or unstacked. An in-flight blocker still blocks.
                  </div>
                </Show>
                <div class="rel-group">
                  <div class="rel-group-title">Blocked by</div>
                  <Show when={t().blocked_by.length} fallback={<p class="muted small">No blockers.</p>}>
                    <ul class="rel-list">
                      <For each={t().blocked_by}>
                        {(b) => (
                          <li class={`rel-row ${b.resolved ? 'dim' : ''}`}>
                            <A href={`/p/${props.slug}/t/${b.key}`} class="rel-key">
                              {b.key}
                            </A>
                            <A href={`/p/${props.slug}/t/${b.key}`} class="rel-title">
                              {b.title}
                            </A>
                            <TicketStatusBadge status={b.status} />
                            <Show when={b.in_flight}>
                              <Badge tone="accent" class="pulse" title="A run is active on this blocker; it still blocks">
                                in flight
                              </Badge>
                            </Show>
                            <Show when={b.stacked}>
                              <Badge
                                tone={b.stack_satisfied ? 'accent' : 'warn'}
                                title={
                                  b.stack_satisfied
                                    ? `Stacked dependency on ${b.stack_base_ref} (${b.stack_base_pr_url}) is satisfied${b.stack_link_status ? `; link: ${b.stack_link_status}` : ''}`
                                    : `Stacked dependency on ${b.stack_base_ref} is invalidated; re-stack with stack_dependency or unstack`
                                }
                              >
                                {b.stack_satisfied ? 'stacked' : 'stack invalidated'}
                              </Badge>
                            </Show>
                            <Show when={canEdit() && !closed()}>
                              <Button size="sm" variant="ghost" title={`Remove ${b.key} as a blocker`} onClick={() => void removeDependency(b.key)}>
                                Remove
                              </Button>
                            </Show>
                          </li>
                        )}
                      </For>
                    </ul>
                  </Show>
                  <Show when={canEdit() && !closed()}>
                    <div class="rel-add">
                      <select
                        value=""
                        aria-label="Add blocker"
                        onChange={(e) => {
                          const v = e.currentTarget.value;
                          e.currentTarget.value = '';
                          if (v) void addDependency(v);
                        }}
                      >
                        <option value="">Add blocker…</option>
                        <For each={blockerCandidates()}>
                          {(c) => (
                            <option value={c.key}>
                              {c.key} — {c.title} ({statusLabel(c.status)})
                            </option>
                          )}
                        </For>
                      </select>
                    </div>
                  </Show>
                  <Show when={depError()}>
                    <span class="field-error">{depError()}</span>
                  </Show>
                </div>
                <div class="rel-group">
                  <div class="rel-group-title">Blocks</div>
                  <Show when={t().blocks.length} fallback={<p class="muted small">Nothing is blocked by this ticket.</p>}>
                    <ul class="rel-list">
                      <For each={t().blocks}>
                        {(b) => (
                          <li class={`rel-row ${b.resolved ? 'dim' : ''}`}>
                            <A href={`/p/${props.slug}/t/${b.key}`} class="rel-key">
                              {b.key}
                            </A>
                            <A href={`/p/${props.slug}/t/${b.key}`} class="rel-title">
                              {b.title}
                            </A>
                            <TicketStatusBadge status={b.status} />
                            <Show when={b.in_flight}>
                              <Badge tone="accent" class="pulse" title="A run is active on this ticket; it still blocks">
                                in flight
                              </Badge>
                            </Show>
                            <Show when={b.stacked}>
                              <Badge
                                tone={b.stack_satisfied ? 'accent' : 'warn'}
                                title={
                                  b.stack_satisfied
                                    ? `Stacked dependency satisfied on ${b.stack_base_ref}`
                                    : `Stacked dependency on ${b.stack_base_ref} is invalidated`
                                }
                              >
                                {b.stack_satisfied ? 'stacked' : 'stack invalidated'}
                              </Badge>
                            </Show>
                          </li>
                        )}
                      </For>
                    </ul>
                  </Show>
                </div>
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
                <Show when={t().dependency_blocked}>
                  <div class="callout warn dep-blocked-note">
                    Dispatch is refused while dependencies are unfinished ({describeBlockers(t()) || 'unfinished blockers'}): only done or won't fix resolves a blocker.
                  </div>
                </Show>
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
                  <div class="row">
                    <h3>Activity</h3>
                    <Segmented
                      value={tab()}
                      label="Activity"
                      onChange={setTab}
                      options={[
                        { value: 'thread', label: 'Thread', title: 'Messages and changes' },
                        { value: 'events', label: 'Events', title: 'This ticket in the event log, live' },
                      ]}
                    />
                  </div>
                  <Show when={tab() === 'thread'}>
                    <span class="muted small">{t().discord_url ? 'Mirrored to its Discord thread' : me()?.discord_enabled ? 'Mirrored to the project board channel' : ''}</span>
                  </Show>
                </div>
                <Show when={tab() === 'events'}>
                  <EventLog filter={{ ticket: t().key }} live slug={props.slug} compact />
                </Show>
                <Show when={tab() === 'thread'}>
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
                      placeholder={
                        openClarifications().length
                          ? 'Add a comment to the thread… (Ctrl+Enter to send)'
                          : t().labels.includes('needs-info')
                            ? 'Answer the questions above…'
                            : 'Write to the thread… (Ctrl+Enter to send)'
                      }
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
                <Show when={boardSlug() === props.slug && (boardLoaded() || epics().length)} fallback={<Skeleton class="skeleton-control" label="Loading epics" />}>
                  <Select
                    value={t().epic_id || ''}
                    items={epicOptions()}
                    valueOf={(e) => e.id}
                    labelOf={(e) => e.title}
                    disabled={!canEdit()}
                    onChange={(v) => void save({ epic_id: v || null }, 'the epic')}
                  >
                    <option value="">None</option>
                  </Select>
                </Show>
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
              <Show when={t().waiting_on || t().wait_until}>
                <Prop label="Waiting on">
                  <WaitingBadge on={t().waiting_on} until={t().wait_until} />
                </Prop>
              </Show>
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
              <Show when={t().discord_url || me()?.discord_enabled}>
                <Prop label="Discord">
                  <Show when={t().discord_url} fallback={<span class="muted">Project board channel</span>}>
                    <a href={t().discord_url} target="_blank" rel="noopener noreferrer">
                      Open thread ↗
                    </a>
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

function TicketSkeleton() {
  return (
    <div class="ticket" role="status" aria-busy="true" aria-label="Loading ticket">
      <div class="ticket-main">
        <Skeleton class="skeleton-title" />
        <div class="row">
          <Skeleton class="skeleton-badge" />
          <Skeleton class="skeleton-badge" />
        </div>
        <Skeleton class="skeleton-heading" />
        <SkeletonList rows={3} />
        <Skeleton class="skeleton-heading" />
        <SkeletonList rows={2} />
        <Skeleton class="skeleton-heading" />
        <SkeletonList rows={4} />
      </div>
      <aside class="ticket-side">
        <For each={[0, 1, 2, 3, 4]}>
          {() => (
            <div class="prop">
              <Skeleton class="skeleton-prop-label" />
              <Skeleton class="skeleton-prop-value" />
            </div>
          )}
        </For>
      </aside>
    </div>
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
        else if (k === 'parent_id') {
          if (v.to && v.from) out.push(`moved it from parent ${v.from} to ${v.to}`);
          else if (v.to) out.push(`made it a subtask of ${v.to}`);
          else if (v.from) out.push(`unlinked it from parent ${v.from}`);
          else out.push('removed its parent');
        } else if (k === 'dependencies') {
          const from: string[] = v.from || [];
          const to: string[] = v.to || [];
          const added = to.filter((x) => !from.includes(x));
          const removed = from.filter((x) => !to.includes(x));
          if (added.length) out.push(`added blocker${added.length > 1 ? 's' : ''} ${added.join(', ')}`);
          if (removed.length) out.push(`removed blocker${removed.length > 1 ? 's' : ''} ${removed.join(', ')}`);
          if (!added.length && !removed.length) out.push('changed its dependencies');
        } else if (k === 'pr_url') out.push(v.to ? `linked PR #${prNumber(v.to) || v.to}` : 'unlinked the PR');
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

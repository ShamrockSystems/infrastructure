// Agent runs: a list that refreshes itself while anything is active, and a
// run's details in a drawer (what it was asked, which model and why, what
// the watchdog did, what it reported), with ways to talk to it or stop it.
import { For, Show, createMemo, createSignal, onCleanup, onMount } from 'solid-js';
import { AgentRun, SteeringMessage, api, isActiveRun } from '../api';
import { OutcomeBadge, RoleBadge, RunStatusBadge, WaitingBadge, runModel } from '../components/bits';
import { SubscriptionsTable, useSubscriptions } from '../components/Events';
import { OrchestrateButton } from '../components/Orchestrate';
import { RunActivitySections, RunActivitySummary } from '../components/RunActivity';
import { duration, firstLine, fullDate, seconds, shortId } from '../lib/format';
import { A, navigate, query, setQuery } from '../lib/router';
import { toast } from '../lib/toast';
import { replaceStable } from '../lib/stable';
import { Ago, Badge, Button, CopyButton, Dialog, Empty, Markdown, Segmented, Skeleton, SkeletonList, action, confirmAction, now } from '../lib/ui';
import { modelFor } from '../models';
import { can, refreshBoard } from '../state';

type Filter = 'active' | 'recent';

export function RunsPage(props: { slug: string; runId?: string }) {
  const [runs, setRuns] = createSignal<AgentRun[] | null>(null);
  const [loadError, setLoadError] = createSignal('');
  const filter = () => (query().get('show') as Filter) || 'recent';
  const anyActive = () => (runs() || []).some(isActiveRun);
  let loadSeq = 0;

  const load = async () => {
    const seq = ++loadSeq;
    const active = filter() === 'active';
    try {
      const list = await api.listRuns({ project: props.slug, active, limit: 100 });
      if (seq !== loadSeq) return;
      setRuns((prev) => (prev === null ? list : replaceStable(prev, list, (r) => r.id)));
      setLoadError('');
    } catch (err) {
      if (seq !== loadSeq) return;
      if (!runs()) {
        setLoadError(err instanceof Error ? err.message : String(err));
        setRuns([]);
      }
    }
  };
  let timer: number | undefined;
  const schedule = () => {
    clearTimeout(timer);
    timer = window.setTimeout(
      async () => {
        if (document.visibilityState === 'visible') await load();
        schedule();
      },
      anyActive() ? 5000 : 30000,
    );
  };
  onMount(() => {
    void load().then(schedule);
  });
  onCleanup(() => clearTimeout(timer));

  const shown = createMemo(() => runs() || []);

  return (
    <div class="page">
      <div class="toolbar">
        <div class="row">
          <h1 class="page-title">Agent runs</h1>
          <Segmented
            value={filter()}
            label="Show"
            onChange={(v) => {
              setQuery({ show: v === 'recent' ? '' : v });
              setRuns(null);
              setLoadError('');
              void load();
            }}
            options={[
              { value: 'recent', label: 'Recent' },
              { value: 'active', label: 'Active' },
            ]}
          />
        </div>
        <OrchestrateButton slug={props.slug} />
      </div>

      <Show when={runs()} fallback={<SkeletonList rows={6} label="Loading runs" />}>
        <Show
          when={!loadError() || shown().length}
          fallback={<Empty title="Couldn't load runs">{loadError()}</Empty>}
        >
          <Show
            when={shown().length}
            fallback={<Empty title={filter() === 'active' ? 'No agent is running' : 'No runs yet'}>Start one from a ticket, or run an orchestrator pass.</Empty>}
          >
            <div class="table-wrap">
              <table class="table runs">
                <thead>
                  <tr>
                    <th>Status</th>
                    <th>Role</th>
                    <th>Ticket</th>
                    <th>Model</th>
                    <th>Result</th>
                    <th>Started</th>
                    <th>Took</th>
                  </tr>
                </thead>
                <tbody>
                  <For each={shown()}>
                    {(r) => (
                      <tr
                        class={`clickable ${props.runId === r.id ? 'selected' : ''}`}
                        onClick={(e) => {
                          if (!(e.target as HTMLElement).closest('a')) navigate(`/p/${props.slug}/runs/${r.id}${location.search}`);
                        }}
                      >
                        <td>
                          <div class="run-status-cell">
                            <div class="row nowrap">
                              <A href={`/p/${props.slug}/runs/${r.id}${location.search}`} class="mono" aria-label={`Run ${shortId(r.id)}`}>
                                <RunStatusBadge status={r.status} />
                              </A>
                              <Show when={r.nudge_count > 0}>
                                <Badge tone="warn" title="The watchdog reminded it to report">
                                  nudged {r.nudge_count}×
                                </Badge>
                              </Show>
                            </div>
                            <WaitingBadge on={r.waiting_on} until={r.wait_until} />
                            <RunActivitySummary run={r} />
                          </div>
                        </td>
                        <td>
                          <RoleBadge role={r.assumed_role} />
                        </td>
                        <td>
                          <Show when={r.ticket_key} fallback={<span class="muted">{r.schedule_id ? 'schedule' : '—'}</span>}>
                            <A href={`/p/${props.slug}/t/${r.ticket_key}`} class="mono">
                              {r.ticket_key}
                            </A>
                          </Show>
                        </td>
                        <td>{runModel(r)}</td>
                        <td class="result">
                          <OutcomeBadge outcome={r.outcome} /> <span class="muted">{firstLine(r.outcome_summary || r.last_error, 100)}</span>
                        </td>
                        <td class="nowrap">
                          <Ago iso={r.started_at || r.created_at} />
                        </td>
                        <td class="nowrap">{(now(), duration(r.started_at || r.created_at, r.finished_at))}</td>
                      </tr>
                    )}
                  </For>
                </tbody>
              </table>
            </div>
          </Show>
        </Show>
      </Show>

      <Show when={props.runId} keyed>
        {(id) => (
          <RunPanel
            runId={id}
            slug={props.slug}
            onClose={() => navigate(`/p/${props.slug}/runs${location.search}`)}
            onChanged={() => {
              void load();
              void refreshBoard();
            }}
          />
        )}
      </Show>
    </div>
  );
}

function RunSkeleton() {
  return (
    <div class="stack" role="status" aria-busy="true" aria-label="Loading run">
      <Skeleton class="skeleton-title" />
      <SkeletonList rows={4} />
      <Skeleton class="skeleton-heading" />
      <SkeletonList rows={3} />
      <Skeleton class="skeleton-block" />
    </div>
  );
}

const STEER_MODES: { value: SteeringMessage['mode']; label: string; title: string }[] = [
  { value: 'queue', label: 'After this turn', title: 'Delivered when the agent next stops' },
  { value: 'interrupt', label: 'Interrupt', title: 'Stops the current turn, then sends it' },
  { value: 'immediate', label: 'Type now', title: 'Typed into the session at once' },
];

export function RunPanel(props: { runId: string; slug: string; onClose: () => void; onChanged: () => void }) {
  const [data, setData] = createSignal<{ run: AgentRun; steering: SteeringMessage[]; children: AgentRun[] } | null>(null);
  const [missing, setMissing] = createSignal('');
  const [msg, setMsg] = createSignal('');
  const [mode, setMode] = createSignal<SteeringMessage['mode']>('queue');
  const [showPrompt, setShowPrompt] = createSignal(false);

  const load = async () => {
    try {
      setData(await api.getRun(props.runId));
    } catch (err) {
      setMissing(err instanceof Error ? err.message : String(err));
    }
  };
  onMount(() => {
    void load();
    const t = setInterval(() => {
      if (document.visibilityState === 'visible' && data() && isActiveRun(data()!.run)) void load();
    }, 4000);
    onCleanup(() => clearInterval(t));
  });

  const [sending, send] = action(async () => {
    if (!msg().trim()) return;
    await api.steerRun(props.runId, msg().trim(), mode());
    setMsg('');
    toast('Message queued for the agent');
    await load();
  });

  const [stopping, stop] = action(async (kill: boolean) => {
    const r = data()?.run;
    if (!r) return;
    if (kill) {
      const ok = await confirmAction({
        title: r.status === 'queued' ? 'Cancel this run?' : 'Stop this run?',
        body:
          r.status === 'queued'
            ? 'It hasn’t started; it will be dropped from the queue.'
            : 'The runner closes its terminal and marks it abandoned. Uncommitted work stays in the ticket’s worktree until the sweep saves it as a patch.',
        confirm: r.status === 'queued' ? 'Cancel run' : 'Stop run',
        danger: true,
      });
      if (!ok) return;
    }
    const res = await api.stopRun(props.runId, kill);
    toast(res.action);
    await load();
    props.onChanged();
  });

  const model = () => modelFor(data()?.run.backend);

  return (
    <Dialog
      variant="drawer"
      size="md"
      onClose={props.onClose}
      dirty={() => Boolean(msg().trim())}
      title={
        <span class="row">
          <span>Run</span>
          <span class="mono muted">{shortId(props.runId)}</span>
          <Show when={data()}>{(d) => <RunStatusBadge status={d().run.status} />}</Show>
        </span>
      }
    >
      <Show
        when={data()}
        fallback={
          <Show when={missing()} fallback={<RunSkeleton />}>
            <Empty title="Couldn't load this run">{missing()}</Empty>
          </Show>
        }
      >
        {(d) => {
          const r = () => d().run;
          return (
            <div class="stack run-detail">
              <div class="kv">
                <span>Role</span>
                <span>
                  <RoleBadge role={r().assumed_role} />
                </span>
                <span>Ticket</span>
                <span>
                  <Show when={r().ticket_key} fallback={<span class="muted">none</span>}>
                    <A href={`/p/${props.slug}/t/${r().ticket_key}`} class="mono">
                      {r().ticket_key}
                    </A>
                  </Show>
                </span>
                <span>Model</span>
                <span>
                  {model()?.label || r().backend}
                  <Show when={model()}>
                    <span class="muted"> · tier {model()!.tier}</span>
                  </Show>
                  <div class="mono muted small">{r().backend}</div>
                </span>
                <Show when={r().model_note}>
                  <span>Why this model</span>
                  <span class="muted">{r().model_note}</span>
                </Show>
                <Show when={r().waiting_on || r().wait_until}>
                  <span>Waiting on</span>
                  <span>
                    <WaitingBadge on={r().waiting_on} until={r().wait_until} />
                  </span>
                </Show>
                <Show when={(r().waited_seconds || 0) > 0}>
                  <span>Time parked</span>
                  <span class="muted">{seconds(r().waited_seconds)}</span>
                </Show>
                <Show when={r().parent_run_id}>
                  <span>Started by</span>
                  <span>
                    <A href={`/p/${props.slug}/runs/${r().parent_run_id}`}>orchestrator pass {shortId(r().parent_run_id)}</A>
                  </span>
                </Show>
              </div>

              <RunActivitySections run={r()} />

              <Show when={r().agenda}>
                <section class="section">
                  <h3>Agenda</h3>
                  <p class="muted small">Events that triggered this pass; handle these first, then the brief.</p>
                  <pre class="brief">{r().agenda}</pre>
                </section>
              </Show>

              <RunWaits runId={r().id} slug={props.slug} onChanged={() => void load()} />

              <Show when={r().outcome || r().outcome_summary}>
                <section class="section">
                  <div class="section-head">
                    <h3>What it reported</h3>
                    <OutcomeBadge outcome={r().outcome} />
                  </div>
                  <Show when={r().outcome_summary}>
                    <Markdown source={r().outcome_summary!} />
                  </Show>
                </section>
              </Show>
              <Show when={r().last_error}>
                <div class="callout bad">
                  <strong>Error</strong>
                  <pre>{r().last_error}</pre>
                </div>
              </Show>

              <section class="section">
                <h3>Timeline</h3>
                <ul class="steps">
                  <li>
                    Queued <Ago iso={r().created_at} />
                  </li>
                  <Show when={r().started_at}>
                    <li>
                      Started <Ago iso={r().started_at} />
                    </li>
                  </Show>
                  <Show when={r().last_mcp_at}>
                    <li>
                      Last used its tools <Ago iso={r().last_mcp_at} />
                    </li>
                  </Show>
                  <Show when={r().nudge_count > 0}>
                    <li class="warn-text">
                      The watchdog reminded it to report {r().nudge_count} time{r().nudge_count === 1 ? '' : 's'}
                    </li>
                  </Show>
                  <Show when={r().runner_seen_at && isActiveRun(r())}>
                    <li class="muted">
                      Runner last checked it <Ago iso={r().runner_seen_at} />
                    </li>
                  </Show>
                  <Show when={r().finished_at}>
                    <li>
                      Ended <Ago iso={r().finished_at} /> after {duration(r().started_at || r().created_at, r().finished_at)}
                      <Show when={!r().reported_at && r().status !== 'finished'}>
                        <span class="muted"> without reporting</span>
                      </Show>
                    </li>
                  </Show>
                  <Show when={isActiveRun(r())}>
                    <li class="muted">Running for {(now(), duration(r().started_at || r().created_at))}</li>
                  </Show>
                </ul>
              </section>

              <Show when={r().hc_addr}>
                <section class="section">
                  <h3>Session</h3>
                  <div class="row">
                    <code>hc attach {r().hc_addr}</code>
                    <CopyButton text={`hc attach ${r().hc_addr}`} />
                  </div>
                  <p class="muted small">Watch or type into it from a shell on herdr. Ctrl+\ detaches.</p>
                </section>
              </Show>

              <Show when={isActiveRun(r()) && (can('herdr:steer') || can('run:stop'))}>
                <section class="section">
                  <h3>Talk to it</h3>
                  <Show when={can('herdr:steer') && r().status !== 'queued'}>
                    <form
                      class="stack"
                      onSubmit={(e) => {
                        e.preventDefault();
                        void send();
                      }}
                    >
                      <textarea rows={3} placeholder="A message for the agent…" value={msg()} onInput={(e) => setMsg(e.currentTarget.value)} />
                      <div class="row spread">
                        <Segmented value={mode()} options={STEER_MODES} onChange={setMode} label="When" />
                        <Button type="submit" variant="primary" busy={sending()} disabled={!msg().trim()}>
                          Send
                        </Button>
                      </div>
                    </form>
                  </Show>
                  <Show when={can('run:stop')}>
                    <div class="row">
                      <Show when={r().status !== 'queued'}>
                        <Button onClick={() => void stop(false)} busy={stopping()} title="Press the stop key: ends the current turn, keeps the session">
                          Interrupt turn
                        </Button>
                      </Show>
                      <Button variant="danger" onClick={() => void stop(true)} busy={stopping()}>
                        {r().status === 'queued' ? 'Cancel run' : 'Stop run'}
                      </Button>
                    </div>
                  </Show>
                </section>
              </Show>

              <Show when={d().steering.length}>
                <section class="section">
                  <h3>Messages sent to it</h3>
                  <ul class="steps">
                    <For each={d().steering}>
                      {(m) => (
                        <li>
                          <Badge tone={m.status === 'delivered' ? 'ok' : m.status === 'failed' ? 'bad' : 'muted'}>{m.status}</Badge>{' '}
                          {m.message.startsWith('__') ? (m.message === '__kill__' ? 'Stop' : 'Interrupt') : m.message}
                          <span class="muted small">
                            {' · '}
                            {m.mode} · <Ago iso={m.created_at} />
                          </span>
                          <Show when={m.error}>
                            <div class="error-text small">{m.error}</div>
                          </Show>
                        </li>
                      )}
                    </For>
                  </ul>
                </section>
              </Show>

              <Show when={d().children.length}>
                <section class="section">
                  <h3>Runs it started</h3>
                  <ul class="run-list">
                    <For each={d().children}>
                      {(c) => (
                        <li>
                          <A href={`/p/${props.slug}/runs/${c.id}`} class="run-row">
                            <RunStatusBadge status={c.status} />
                            <RoleBadge role={c.assumed_role} />
                            <span class="mono">{c.ticket_key || '—'}</span>
                            <span class="run-model">{runModel(c)}</span>
                            <OutcomeBadge outcome={c.outcome} />
                          </A>
                        </li>
                      )}
                    </For>
                  </ul>
                </section>
              </Show>

              <section class="section">
                <div class="section-head">
                  <h3>Prompt</h3>
                  <Button size="sm" variant="ghost" onClick={() => setShowPrompt(!showPrompt())} aria-expanded={showPrompt()}>
                    {showPrompt() ? 'Hide' : 'Show'}
                  </Button>
                </div>
                <Show when={showPrompt()} fallback={<p class="muted small">{firstLine(r().prompt, 160)}</p>}>
                  <pre class="brief">{r().prompt}</pre>
                </Show>
              </section>
              <p class="muted small" title={fullDate(r().created_at)}>
                Run {r().id}
              </p>
            </div>
          );
        }}
      </Show>
    </Dialog>
  );
}

// RunWaits lists a run's event subscriptions (its wait_for_event calls),
// open ones first, with the operator's cancel.
function RunWaits(props: { runId: string; slug: string; onChanged: () => void }) {
  const { subs, reload } = useSubscriptions(() => ({ run: props.runId }));
  const sorted = () => [...(subs() || [])].sort((a, b) => Number(b.status === 'open') - Number(a.status === 'open'));
  return (
    <Show when={sorted().length}>
      <section class="section">
        <h3>Waits</h3>
        <SubscriptionsTable
          subs={sorted()}
          slug={props.slug}
          compact
          onChanged={() => {
            void reload();
            props.onChanged();
          }}
        />
      </section>
    </Show>
  );
}

// Run activity (RunActivity v1): the one-liner in the runs list and the live
// Now, Helpers, Recent activity and Counters sections in the run drawer.
// Activity may be absent on runs from before the snapshot existed (or whose
// agent never posted one), so every piece renders nothing without it.
import { For, Show, createSignal } from 'solid-js';
import {
  AgentRun,
  RunActivity,
  RunActivityChild,
  RunActivityCounters,
  RunActivityRecent,
  isActiveRun,
} from '../api';
import { ActivityStateBadge, ConfidencePill } from './bits';
import { ago, compactCount, duration, firstLine, fullDate, millis } from '../lib/format';
import { Badge, Button, CopyButton, now } from '../lib/ui';

// Activity older than this on an active run is shown as stale rather than
// pretending it is current.
const STALE_MS = 30_000;

type Tone = 'ok' | 'warn' | 'bad' | 'info' | 'muted' | 'accent';

// isActivityStale is true when an active run's last snapshot is over 30 s old.
// A run that has never posted activity is not stale, just unknown.
export function isActivityStale(run: AgentRun, at?: string): boolean {
  if (!isActiveRun(run)) return false;
  const iso = at || run.activity_at;
  if (!iso) return false;
  now(); // subscribe to the clock tick; measure with the real current time
  return Date.now() - new Date(iso).getTime() > STALE_MS;
}

// The runs-list one-liner: activity_line, with a waiting fallback, an
// explicit blocked prefix and the helpers chip; greyed with "stale" when
// activity_at is too old on an active run.
export function RunActivitySummary(props: { run: AgentRun }) {
  const r = () => props.run;
  const line = () => {
    const text = (r().activity_line || '').trim();
    if (r().status === 'blocked') return text ? `blocked: ${text}` : 'blocked: waiting on input';
    if (text) return firstLine(text, 100);
    if (r().children_active) return `waiting on ${r().children_active} helper${r().children_active === 1 ? '' : 's'}`;
    return '';
  };
  const stale = () => isActivityStale(r());
  return (
    <Show when={line() || r().children_active || stale()}>
      <div class="activity-line" classList={{ stale: stale() }}>
        <Show when={line()}>
          <span class="activity-text" title={r().activity_line || line()}>
            {line()}
          </span>
        </Show>
        <Show when={r().children_active}>
          <Badge
            tone="info"
            title={`${r().children_active} helper${r().children_active === 1 ? '' : 's'} still running`}
          >
            {r().children_active} helper{r().children_active === 1 ? '' : 's'}
          </Badge>
        </Show>
        <Show when={stale()}>
          <span class="stale-tag" title={`No activity update for over ${STALE_MS / 1000} s`}>
            stale
          </span>
        </Show>
      </div>
    </Show>
  );
}

export function RunActivitySections(props: { run: AgentRun }) {
  return (
    <Show when={props.run.activity}>
      {(activity) => (
        <>
          <NowSection run={props.run} activity={activity()} />
          <HelpersSection run={props.run} activity={activity()} />
          <RecentActivitySection activity={activity()} />
          <CountersSection activity={activity()} />
        </>
      )}
    </Show>
  );
}

const CURRENT_LABELS: Record<string, string> = {
  responding: 'Responding',
  compacting: 'Compacting context',
  waiting_children: 'Waiting on helpers',
  blocked: 'Blocked',
  idle: 'Idle',
};

function NowSection(props: { run: AgentRun; activity: RunActivity }) {
  const a = () => props.activity;
  const end = () => (isActiveRun(props.run) ? undefined : a().observed_at);
  const stale = () => isActivityStale(props.run, a().observed_at);
  const since = () => a().state_since || a().observed_at;
  const current = () => a().current || ({} as RunActivity['current']);

  const currentLabel = () => {
    const cur = current();
    if (cur.kind === 'tool') return cur.summary || (cur.tool ? '' : 'Running a tool');
    return CURRENT_LABELS[cur.kind || ''] || '';
  };
  const elapsed = () => {
    now();
    const cur = current();
    const from = cur.started_at || a().state_since;
    return from ? duration(from, end()) : '';
  };

  return (
    <section class="section">
      <div class="section-head">
        <h3>Now</h3>
        <span class="row">
          <ConfidencePill confidence={a().source?.confidence} source={a().source} />
          <Show when={stale()}>
            <Badge tone="warn" title={`No activity snapshot for over ${STALE_MS / 1000} s`}>
              stale
            </Badge>
          </Show>
        </span>
      </div>
      <div class="row">
        <ActivityStateBadge state={a().state} />
        <span class="muted small" title={fullDate(since())}>
          since {(now(), duration(since(), end()) || 'just now')}
        </span>
        <Show when={a().thinking}>
          <span class="muted small">thinking: {a().thinking}</span>
        </Show>
        <Show when={a().model}>
          <span class="muted small">{a().model}</span>
        </Show>
      </div>
      <Show when={current().kind}>
        <div class="activity-current row">
          <Show when={current().kind === 'tool' && current().tool}>
            <code class="activity-tool">{current().tool}</code>
          </Show>
          <Show when={currentLabel()}>
            <span class="activity-desc">{currentLabel()}</span>
          </Show>
          <Show when={elapsed()}>
            <span class="muted small" title={fullDate(current().started_at || a().state_since)}>
              {elapsed()}
            </span>
          </Show>
        </div>
      </Show>
      <Show when={a().status_msg}>
        <div class="activity-status">{a().status_msg}</div>
      </Show>
      <Show when={a().blocked_kind}>
        <div class="row">
          <Badge tone="warn">blocked: {a().blocked_kind}</Badge>
        </div>
      </Show>
    </section>
  );
}

const CHILD_TONE: Record<string, Tone> = {
  working: 'accent',
  running: 'accent',
  live: 'accent',
  idle: 'info',
  blocked: 'warn',
  error: 'bad',
  failed: 'bad',
  finished: 'ok',
  done: 'ok',
  exited: 'muted',
  abandoned: 'warn',
};

function ChildRow(props: { child: RunActivityChild; end?: string }) {
  const c = () => props.child;
  const state = () => c().state || 'unknown';
  return (
    <li class="helper-item">
      <div class="row">
        <Show when={c().kind === 'hc' && c().id}>
          <code>hc attach {c().id}</code>
          <CopyButton text={`hc attach ${c().id}`} />
        </Show>
        <strong>{c().name || c().id || c().agent || 'helper'}</strong>
        <Show when={c().agent}>
          <span class="muted small">{c().agent}</span>
        </Show>
        <Badge tone={CHILD_TONE[state()] || 'muted'} title={`Helper state: ${state()}`}>
          {state()}
        </Badge>
        <Show when={c().started_at}>
          <span class="muted small" title={fullDate(c().started_at)}>
            {(now(), duration(c().started_at, props.end))}
          </span>
        </Show>
      </div>
      <Show when={c().summary}>
        <div class="muted small helper-summary">{c().summary}</div>
      </Show>
    </li>
  );
}

function HelpersSection(props: { run: AgentRun; activity: RunActivity }) {
  const end = () => (isActiveRun(props.run) ? undefined : props.activity.observed_at);
  const children = () => props.activity.children || [];
  const hc = () => children().filter((c) => c.kind === 'hc');
  const subagents = () => children().filter((c) => c.kind === 'subagent');
  const jobs = () => children().filter((c) => c.kind === 'background' || c.kind === 'job');

  return (
    <Show when={children().length}>
      <section class="section">
        <h3>Helpers</h3>
        <Show when={hc().length}>
          <div class="helper-group">
            <div class="helper-group-title">hc terminals</div>
            <ul class="helper-list">
              <For each={hc()}>{(c) => <ChildRow child={c} end={end()} />}</For>
            </ul>
          </div>
        </Show>
        <Show when={subagents().length}>
          <div class="helper-group">
            <div class="helper-group-title">Subagents</div>
            <ul class="helper-list">
              <For each={subagents()}>{(c) => <ChildRow child={c} end={end()} />}</For>
            </ul>
          </div>
        </Show>
        <Show when={jobs().length}>
          <div class="helper-group">
            <div class="helper-group-title">Background jobs</div>
            <ul class="helper-list">
              <For each={jobs()}>{(c) => <ChildRow child={c} end={end()} />}</For>
            </ul>
          </div>
        </Show>
      </section>
    </Show>
  );
}

function RecentRow(props: { entry: RunActivityRecent }) {
  const e = () => props.entry;
  const isErr = () => e().kind === 'error' || (e().kind === 'tool' && e().ok === false);
  const kindLabel = () => {
    const k = e().kind || 'event';
    if (k === 'tool') return e().tool || 'tool';
    return e().tool ? `${k} · ${e().tool}` : k;
  };
  return (
    <li class="recent-row" classList={{ err: isErr() }}>
      <time class="muted small" datetime={e().at} title={fullDate(e().at)}>
        {(now(), ago(e().at))}
      </time>
      <span class="recent-kind">{kindLabel()}</span>
      <span class="recent-summary">{e().summary || ''}</span>
      <Show when={e().ms}>
        <span class="muted small recent-ms">{millis(e().ms)}</span>
      </Show>
    </li>
  );
}

function RecentActivitySection(props: { activity: RunActivity }) {
  const [showAll, setShowAll] = createSignal(false);
  const [expandText, setExpandText] = createSignal(false);
  // The server's ring buffer is oldest to newest; show the newest first.
  const all = () => (props.activity.recent || []).slice().reverse();
  const shown = () => (showAll() ? all() : all().slice(0, 5));
  const lastText = () => (props.activity.last_text || '').trim();
  const longText = () => lastText().length > 140 || lastText().includes('\n');

  return (
    <Show when={all().length || lastText()}>
      <section class="section">
        <div class="section-head">
          <h3>Recent activity</h3>
          <Show when={all().length > 5}>
            <Button size="sm" variant="ghost" onClick={() => setShowAll(!showAll())}>
              {showAll() ? 'Show latest 5' : `Show all ${all().length}`}
            </Button>
          </Show>
        </div>
        <Show when={shown().length}>
          <ul class="recent-list">
            <For each={shown()}>{(e) => <RecentRow entry={e} />}</For>
          </ul>
        </Show>
        <Show when={lastText()}>
          <div class="last-text-wrap">
            <div class="row spread">
              <span class="muted small">Last text (redacted)</span>
              <Show when={longText()}>
                <Button size="sm" variant="ghost" onClick={() => setExpandText(!expandText())}>
                  {expandText() ? 'Show less' : 'Show more'}
                </Button>
              </Show>
            </div>
            <blockquote class="last-text" classList={{ open: expandText() }}>
              {lastText()}
            </blockquote>
          </div>
        </Show>
      </section>
    </Show>
  );
}

const ZERO_COUNTERS: RunActivityCounters = {
  tool_calls: 0,
  tool_errors: 0,
  assistant_messages: 0,
  input_tokens: 0,
  output_tokens: 0,
  cache_read_tokens: 0,
  context_pct: 0,
  cost_usd: 0,
};

function CountersSection(props: { activity: RunActivity }) {
  const c = () => props.activity.counters || ZERO_COUNTERS;
  const pct = () => `${Math.round((c().context_pct || 0) * 10) / 10}%`;
  return (
    <section class="section">
      <h3>Counters</h3>
      <div class="activity-stats">
        <div class="stat">
          <span class="stat-label">Turns</span>
          <span class="stat-value">{props.activity.turn || 0}</span>
          <Show when={c().assistant_messages}>
            <span class="muted small">
              {c().assistant_messages} message{c().assistant_messages === 1 ? '' : 's'}
            </span>
          </Show>
        </div>
        <div class="stat">
          <span class="stat-label">Tool calls</span>
          <span class="stat-value">{c().tool_calls}</span>
          <Show when={c().tool_errors > 0}>
            <span class="error-text small">
              {c().tool_errors} error{c().tool_errors === 1 ? '' : 's'}
            </span>
          </Show>
        </div>
        <div
          class="stat"
          title={`input ${c().input_tokens} · output ${c().output_tokens} · cache read ${c().cache_read_tokens}`}
        >
          <span class="stat-label">Tokens</span>
          <span class="stat-value">{compactCount(c().input_tokens + c().output_tokens)}</span>
          <span class="muted small">
            {compactCount(c().input_tokens)} in · {compactCount(c().output_tokens)} out
          </span>
        </div>
        <div class="stat">
          <span class="stat-label">Context</span>
          <span class="stat-value">{pct()}</span>
          <Show when={c().cache_read_tokens}>
            <span class="muted small">{compactCount(c().cache_read_tokens)} cached</span>
          </Show>
        </div>
      </div>
    </section>
  );
}

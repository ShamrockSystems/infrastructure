// Small domain components shared by the pages.
import { For, Show, createMemo, createSignal } from 'solid-js';
import { AgentRun, Priority, RunActivityConfidence, RunActivitySource, Ticket, statusLabel } from '../api';
import { until } from '../lib/format';
import { Badge, now } from '../lib/ui';
import { modelLabel } from '../models';

type Tone = 'ok' | 'warn' | 'bad' | 'info' | 'muted' | 'accent';

const RUN_TONE: Record<string, Tone> = {
  queued: 'muted',
  booting: 'info',
  working: 'accent',
  idle: 'info',
  blocked: 'warn',
  waiting: 'info',
  waking: 'accent',
  finished: 'ok',
  lost: 'bad',
  failed: 'bad',
  abandoned: 'warn',
};

const RUN_HINT: Record<string, string> = {
  queued: 'Waiting for a free slot on its model',
  booting: 'Starting its terminal on herdr',
  working: 'The agent is working',
  idle: 'The agent stopped without reporting yet; the watchdog nudges it',
  blocked: 'Waiting on a dialog in its terminal',
  waiting: 'Parked on an event (wait_for_event); its model lane is free',
  waking: 'A matching event arrived; it resumes when a lane is free',
  finished: 'Reported back with finish_run',
  lost: 'The runner lost track of it',
  failed: 'It failed',
  abandoned: 'Ended without reporting, or stopped',
};

export function RunStatusBadge(props: { status: string }) {
  return (
    <Badge tone={RUN_TONE[props.status] || 'muted'} title={RUN_HINT[props.status]} class={props.status === 'working' ? 'pulse' : ''}>
      {props.status}
    </Badge>
  );
}

// WaitingBadge says what a run (or the runs on a ticket) waits on and until
// when, from the server's waiting_on / wait_until projection.
export function WaitingBadge(props: { on?: string; until?: string; class?: string }) {
  const text = () => props.on || 'an event';
  const deadline = () => (props.until ? (now(), until(props.until)) : '');
  return (
    <Show when={props.on || props.until}>
      <Badge
        tone="info"
        class={`waiting-badge ${props.class || ''}`}
        title={`Waiting on ${text()}${props.until ? ` until ${new Date(props.until).toLocaleString()}` : ''}`}
      >
        ⏸ {text()}
        <Show when={deadline()}>
          <span class="waiting-until"> · {deadline()}</span>
        </Show>
      </Badge>
    </Show>
  );
}

const STATUS_TONE: Record<string, Tone> = {
  triage: 'info',
  backlog: 'muted',
  ready: 'ok',
  in_progress: 'accent',
  in_review: 'info',
  blocked: 'bad',
  done: 'ok',
  wontfix: 'muted',
};

export function TicketStatusBadge(props: { status: string }) {
  return <Badge tone={STATUS_TONE[props.status] || 'muted'}>{statusLabel(props.status)}</Badge>;
}

// describeBlockers names a ticket's unresolved blockers for badge titles and
// blocked-dispatch explanations. Detail and list tickets carry blocked_by
// summaries (with status, in-flight and stacked dependency state); older
// summaries fall back to blocker keys plus a status lookup over the board.
export function describeBlockers(t: Ticket, statusOf?: (key: string) => string | undefined): string {
  const unresolved = (t.blocked_by || []).filter(
    (b) => !b.resolved && !b.stack_satisfied && b.status !== 'done' && b.status !== 'wontfix',
  );
  if (unresolved.length) {
    return unresolved
      .map((b) => {
        const stack = b.stacked ? (b.stack_satisfied ? ', stacked' : ', stacked invalidated') : '';
        return `${b.key} (${b.status}${b.in_flight ? ', in flight' : ''}${stack})`;
      })
      .join(', ');
  }
  return (t.blocked_by_keys || [])
    .map((k) => {
      const s = statusOf?.(k);
      return s ? `${k} (${s})` : k;
    })
    .join(', ');
}

// DependencyBlockedBadge marks a ticket with unfinished blockers. Its warn,
// dashed style is deliberately distinct from the ticket's own blocked-status
// styling.
export function DependencyBlockedBadge(props: { ticket: Ticket; statusOf?: (key: string) => string | undefined }) {
  const title = () => {
    const names = describeBlockers(props.ticket, props.statusOf);
    return names ? `Blocked by ${names}` : 'Blocked by unfinished dependencies';
  };
  return (
    <Show when={props.ticket.dependency_blocked}>
      <Badge tone="warn" class="dep-blocked" title={title()}>
        Blocked by deps
      </Badge>
    </Show>
  );
}

const ACTIVITY_STATE_TONE: Record<string, Tone> = {
  working: 'accent',
  idle: 'info',
  done: 'ok',
  blocked: 'warn',
  error: 'bad',
  exited: 'muted',
};

const ACTIVITY_STATE_HINT: Record<string, string> = {
  working: 'The agent is working',
  idle: 'Waiting for input',
  done: 'Finished its turn',
  blocked: 'An interactive dialog is blocking the agent',
  error: 'The agent reported an error',
  exited: 'The agent process exited',
};

export function ActivityStateBadge(props: { state?: string }) {
  const state = () => props.state || 'idle';
  return (
    <Badge
      tone={ACTIVITY_STATE_TONE[state()] || 'muted'}
      title={ACTIVITY_STATE_HINT[state()]}
      class={state() === 'working' ? 'pulse' : ''}
    >
      {state()}
    </Badge>
  );
}

const CONFIDENCE: Record<RunActivityConfidence, { label: string; tone: Tone; hint: string }> = {
  transcript: { label: 'from transcript', tone: 'ok', hint: 'Derived from the CLI transcript tail' },
  status: { label: 'from status', tone: 'info', hint: 'Derived from hc / OSC 7501 status and the process tree' },
  screen: { label: 'from screen', tone: 'warn', hint: 'Inferred from the terminal screen' },
};

// ConfidencePill says how much to trust the activity snapshot, rather than
// presenting every reading as exact.
export function ConfidencePill(props: { confidence?: RunActivityConfidence; source?: RunActivitySource }) {
  const c = () => CONFIDENCE[props.confidence || 'status'] || CONFIDENCE.status;
  const detail = () =>
    [props.source?.cli, props.source?.version, props.source?.session_id ? `session ${props.source.session_id}` : '']
      .filter(Boolean)
      .join(' ');
  return (
    <Badge tone={c().tone} title={detail() ? `${c().hint} (${detail()})` : c().hint}>
      {c().label}
    </Badge>
  );
}

const OUTCOMES: Record<string, { label: string; tone: Tone }> = {
  pr_opened: { label: 'PR opened', tone: 'ok' },
  done: { label: 'done', tone: 'ok' },
  needs_info: { label: 'needs info', tone: 'warn' },
  blocked: { label: 'blocked', tone: 'warn' },
  no_change: { label: 'no change', tone: 'muted' },
  failed: { label: 'failed', tone: 'bad' },
};

export function OutcomeBadge(props: { outcome?: string }) {
  return (
    <Show when={props.outcome}>
      {(o) => <Badge tone={OUTCOMES[o()]?.tone || 'muted'}>{OUTCOMES[o()]?.label || o()}</Badge>}
    </Show>
  );
}

export function RoleBadge(props: { role: string }) {
  return <span class={`role role-${props.role}`}>{props.role}</span>;
}

export const runModel = (r: AgentRun) => modelLabel(r.backend);

const PRIO_HINT: Record<Priority, string> = { urgent: 'Urgent', high: 'High priority', medium: 'Medium priority', low: 'Low priority' };
export function PriorityIcon(props: { priority: Priority }) {
  return (
    <span class={`prio prio-${props.priority}`} title={PRIO_HINT[props.priority]} role="img" aria-label={PRIO_HINT[props.priority]}>
      <i />
      <i />
      <i />
    </span>
  );
}

// Labels the orchestration loop sets, shown as states rather than tags.
export const FLAG_LABELS: Record<string, { text: string; tone: Tone; hint: string }> = {
  'needs-info': { text: 'Needs your answer', tone: 'warn', hint: 'The orchestrator asked questions in the ticket thread' },
  'changes-requested': { text: 'Changes requested', tone: 'bad', hint: 'A review asked for changes; a fix-up run is next' },
  'review-approved': { text: 'Review approved', tone: 'ok', hint: 'An agent review found nothing that must change' },
  'needs-triage': { text: 'Needs triage', tone: 'bad', hint: 'A run ended without reporting' },
  'agent-failed': { text: 'Agent failed', tone: 'bad', hint: 'A run reported failure' },
  'agent-blocked': { text: 'Agent blocked', tone: 'warn', hint: 'A run reported it was blocked' },
};

export function TicketFlags(props: { ticket: Ticket }) {
  const flags = () => props.ticket.labels.filter((l) => FLAG_LABELS[l]);
  return (
    <For each={flags()}>
      {(l) => (
        <Badge tone={FLAG_LABELS[l].tone} title={FLAG_LABELS[l].hint}>
          {FLAG_LABELS[l].text}
        </Badge>
      )}
    </For>
  );
}

let labelsSeq = 0;

// LabelsInput edits a label list as chips, suggesting labels already used
// in the project.
export function LabelsInput(props: { value: string[]; onChange: (v: string[]) => void; suggestions?: string[]; id?: string }) {
  const [text, setText] = createSignal('');
  const listId = `labels-${++labelsSeq}`;
  const add = (raw: string) => {
    const parts = raw
      .split(',')
      .map((s) => s.trim().toLowerCase().replace(/\s+/g, '-'))
      .filter(Boolean);
    const next = [...props.value];
    for (const p of parts) if (!next.includes(p)) next.push(p);
    if (next.length !== props.value.length) props.onChange(next);
    setText('');
  };
  const suggestions = createMemo(() => (props.suggestions || []).filter((s) => !props.value.includes(s)));
  return (
    <div class="labels-input">
      <For each={props.value}>
        {(l) => (
          <span class={`chip ${FLAG_LABELS[l] ? 'flag' : ''}`}>
            {l}
            <button type="button" aria-label={`Remove ${l}`} onClick={() => props.onChange(props.value.filter((x) => x !== l))}>
              ×
            </button>
          </span>
        )}
      </For>
      <input
        id={props.id}
        list={listId}
        placeholder={props.value.length ? '' : 'Add a label…'}
        value={text()}
        onInput={(e) => {
          const v = e.currentTarget.value;
          if (v.includes(',')) add(v);
          else if (suggestions().includes(v) && (e as InputEvent).inputType !== 'insertText') add(v);
          else setText(v);
        }}
        onKeyDown={(e) => {
          if (e.key === 'Enter') {
            e.preventDefault();
            if (text().trim()) add(text());
          } else if (e.key === 'Backspace' && !text() && props.value.length) {
            props.onChange(props.value.slice(0, -1));
          }
        }}
        onBlur={() => text().trim() && add(text())}
      />
      <datalist id={listId}>
        <For each={suggestions()}>{(s) => <option value={s} />}</For>
      </datalist>
    </div>
  );
}

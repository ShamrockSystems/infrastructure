// Small domain components shared by the pages.
import { For, Show, createMemo, createSignal } from 'solid-js';
import { AgentRun, Priority, Ticket } from '../api';
import { Badge } from '../lib/ui';
import { modelLabel } from '../models';

type Tone = 'ok' | 'warn' | 'bad' | 'info' | 'muted' | 'accent';

const RUN_TONE: Record<string, Tone> = {
  queued: 'muted',
  booting: 'info',
  working: 'accent',
  idle: 'info',
  blocked: 'warn',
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

// Starting an agent run on a ticket by hand: a role, a model (auto: the
// strongest with budget at or above a tier, or one from the catalog), and
// the brief (the standard one for the role, or your own).
import { For, Show, createEffect, createSignal, on } from 'solid-js';
import { Ticket, api } from '../api';
import { prNumber } from '../lib/format';
import { toast } from '../lib/toast';
import { Badge, Button, Dialog, Field, Segmented, Skeleton, action } from '../lib/ui';
import { capacityLoaded, models, modelLabel } from '../models';
import { refreshBoard } from '../state';

export function DispatchDialog(props: { ticket: Ticket; onClose: () => void; onQueued: () => void }) {
  const hasPR = () => Boolean(prNumber(props.ticket.pr_url));
  const [role, setRole] = createSignal<'worker' | 'reviewer'>(props.ticket.status === 'in_review' && hasPR() ? 'reviewer' : 'worker');
  const [modelId, setModelId] = createSignal('auto');
  const [tierMin, setTierMin] = createSignal(role() === 'reviewer' ? 3 : 2);
  const [trivial, setTrivial] = createSignal(false);
  const [briefMode, setBriefMode] = createSignal<'standard' | 'custom'>('standard');
  const [brief, setBrief] = createSignal('');
  const [briefLoading, setBriefLoading] = createSignal(true);
  const [custom, setCustom] = createSignal('');
  const [customTouched, setCustomTouched] = createSignal(false);
  let briefSeq = 0;

  createEffect(
    on(role, async (r) => {
      const seq = ++briefSeq;
      setBriefLoading(true);
      setBrief('');
      try {
        const b = await api.ticketBrief(props.ticket.key, r);
        if (seq !== briefSeq) return;
        setBrief(b.prompt);
        if (!customTouched()) setCustom(b.prompt);
      } catch (err) {
        if (seq !== briefSeq) return;
        setBrief(`(${err instanceof Error ? err.message : err})`);
      } finally {
        if (seq === briefSeq) setBriefLoading(false);
      }
    }),
  );

  const [busy, submit] = action(async () => {
    const auto = modelId() === 'auto';
    const run = await api.createRun({
      project: props.ticket.project_slug,
      ticket_key: props.ticket.key,
      assumed_role: role(),
      backend: modelId(),
      tier_min: auto ? tierMin() : undefined,
      trivial: auto && role() === 'worker' ? trivial() : undefined,
      prompt: briefMode() === 'custom' ? custom() : undefined,
    });
    props.onClose();
    toast(`Queued a ${role()} on ${modelLabel(run.backend)}`, 'success', { label: 'Open run', href: `/p/${props.ticket.project_slug}/runs/${run.id}` });
    props.onQueued();
    void refreshBoard();
  });

  return (
    <Dialog
      title={`Start an agent on ${props.ticket.key}`}
      size="lg"
      onClose={props.onClose}
      dirty={() => briefMode() === 'custom' && customTouched()}
      footer={
        <>
          <Button onClick={props.onClose}>Cancel</Button>
          <Button variant="primary" busy={busy()} onClick={() => void submit()} disabled={role() === 'reviewer' && !hasPR()}>
            Queue run
          </Button>
        </>
      }
    >
      <div class="stack">
        <Field group label="Role">
          <Segmented
            value={role()}
            onChange={(r) => {
              setRole(r);
              if (modelId() === 'auto') setTierMin(r === 'reviewer' ? 3 : 2);
            }}
            options={[
              { value: 'worker', label: 'Worker: implement it' },
              {
                value: 'reviewer',
                label: 'Reviewer: review its PR',
                disabled: !hasPR(),
                title: hasPR() ? 'Reads the PR in a checkout of its head, comments on it, reports a verdict' : 'The ticket has no PR to review',
              },
            ]}
          />
        </Field>

        <Field group label="Model" hint="Auto picks the strongest model in range whose provider has budget. A run never silently drops below the minimum tier.">
          <div class="model-list" role="radiogroup">
            <label class={`model-opt ${modelId() === 'auto' ? 'on' : ''}`}>
              <input type="radio" name="model" checked={modelId() === 'auto'} onChange={() => setModelId('auto')} />
              <span class="model-main">
                <strong>Auto</strong>
                <span class="row">
                  <span class="muted small">at least</span>
                  <select value={String(tierMin())} onChange={(e) => setTierMin(Number(e.currentTarget.value))} disabled={modelId() !== 'auto'} aria-label="Minimum tier">
                    <For each={[1, 2, 3, 4]}>{(n) => <option value={n}>tier {n}</option>}</For>
                  </select>
                  <Show when={role() === 'worker'}>
                    <label class="check small" title="Caps the tier at 2 so routine work doesn't spend premium quota">
                      <input type="checkbox" checked={trivial()} onChange={(e) => setTrivial(e.currentTarget.checked)} disabled={modelId() !== 'auto'} />
                      trivial task
                    </label>
                  </Show>
                </span>
              </span>
            </label>
            <Show
              when={capacityLoaded()}
              fallback={
                <>
                  <Skeleton class="skeleton-row" />
                  <Skeleton class="skeleton-row" />
                  <Skeleton class="skeleton-row" />
                </>
              }
            >
              <For each={[...models()].sort((a, b) => b.tier - a.tier)}>
                {(m) => (
                  <label class={`model-opt ${modelId() === m.id ? 'on' : ''}`}>
                    <input type="radio" name="model" checked={modelId() === m.id} onChange={() => setModelId(m.id)} />
                    <span class="model-main">
                      <strong>{m.label}</strong>
                      <span class="muted small">
                        tier {m.tier} · {m.tier_name}
                        {m.active_runs ? ` · ${m.active_runs}${m.max_concurrent ? `/${m.max_concurrent}` : ''} running` : ''}
                      </span>
                    </span>
                    <Show when={m.available} fallback={<Badge tone="warn" title={m.why}>{m.why ? m.why.slice(0, 40) : 'no budget'}</Badge>}>
                      <Badge tone={m.quota_known ? 'ok' : 'muted'}>{m.quota_known ? 'has budget' : 'quota unknown'}</Badge>
                    </Show>
                  </label>
                )}
              </For>
            </Show>
          </div>
        </Field>

        <Field group label="Brief" hint="The runner adds the workspace and the reporting contract (finish_run) to whichever brief you send.">
          <Segmented
            value={briefMode()}
            onChange={setBriefMode}
            options={[
              { value: 'standard', label: `Standard ${role()} brief` },
              { value: 'custom', label: 'Write my own' },
            ]}
          />
          <Show when={briefMode() === 'standard'} fallback={<textarea rows={12} value={custom()} onInput={(e) => (setCustom(e.currentTarget.value), setCustomTouched(true))} />}>
            <Show when={brief() && !briefLoading()} fallback={<Skeleton class="skeleton-brief" label={`Loading ${role()} brief`} />}>
              <pre class="brief">{brief()}</pre>
            </Show>
          </Show>
        </Field>
      </div>
    </Dialog>
  );
}

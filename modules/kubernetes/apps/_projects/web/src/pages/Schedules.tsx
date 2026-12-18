// Schedules: agent runs on a cadence. The list says when each fires in
// words; the editor previews the next five times from the server's own
// scheduler, takes any "nth weekday of the month", and defaults to the
// browser's time zone.
import { For, Show, createEffect, createSignal, on, onCleanup, onMount } from 'solid-js';
import { Schedule, api } from '../api';
import { ORDINALS, WEEKDAYS, describeCron, firstLine, fullDate } from '../lib/format';
import { toast } from '../lib/toast';
import { replaceStable } from '../lib/stable';
import { Ago, Badge, Button, Dialog, Empty, Field, Menu, Segmented, Select, Skeleton, SkeletonList, action, confirmAction } from '../lib/ui';
import { capacityLoaded, modelLabel, models } from '../models';
import { can } from '../state';

const PRESETS = [
  { label: 'Every hour', cron: '0 * * * *' },
  { label: 'Every 2 hours, 9–17 weekdays', cron: '0 9-17/2 * * 1-5' },
  { label: 'Daily at 09:00', cron: '0 9 * * *' },
  { label: 'Weekdays at 09:00', cron: '0 9 * * 1-5' },
  { label: 'Mondays at 09:00', cron: '0 9 * * 1' },
  { label: 'First of the month at 09:00', cron: '0 9 1 * *' },
];

const browserTZ = () => Intl.DateTimeFormat().resolvedOptions().timeZone || 'UTC';
const timeZones = (): string[] => {
  const f = (Intl as unknown as { supportedValuesOf?: (k: string) => string[] }).supportedValuesOf;
  return f ? f('timeZone') : ['UTC', browserTZ()];
};

export function SchedulesPage(props: { slug: string }) {
  const [items, setItems] = createSignal<Schedule[] | null>(null);
  const [loadError, setLoadError] = createSignal('');
  const [editing, setEditing] = createSignal<Schedule | 'new' | null>(null);
  const [expanded, setExpanded] = createSignal('');

  const load = async () => {
    try {
      const list = await api.listSchedules(props.slug);
      setItems((prev) => (prev === null ? list : replaceStable(prev, list, (s) => s.id)));
      setLoadError('');
    } catch (err) {
      if (!items()) {
        setLoadError(err instanceof Error ? err.message : String(err));
        setItems([]);
      }
    }
  };
  onMount(() => void load());

  const [, toggle] = action(async (s: Schedule) => {
    const r = await api.toggleSchedule(s.id);
    toast(`${s.name} ${r.enabled ? 'enabled' : 'paused'}`);
    await load();
  });
  const [, runNow] = action(async (s: Schedule) => {
    if (!(await confirmAction({ title: `Run ${s.name} now?`, body: `Queues a ${s.assumed_role} run on ${modelLabel(s.backend) || 'auto'} right away.`, confirm: 'Run now' }))) return;
    const r = await api.runScheduleNow(s.id);
    if (r && r.id) toast(`Queued ${s.name}`, 'success', { label: 'Open run', href: `/p/${props.slug}/runs/${r.id}` });
    else toast(`${s.name} is still running from last time; skipped`, 'info');
    await load();
  });
  const [, remove] = action(async (s: Schedule) => {
    if (!(await confirmAction({ title: `Delete ${s.name}?`, body: 'Runs it already started are kept.', confirm: 'Delete', danger: true }))) return;
    await api.deleteSchedule(s.id);
    toast(`Deleted ${s.name}`);
    await load();
  });

  const manage = () => can('schedule:manage');

  return (
    <div class="page">
      <div class="toolbar">
        <h1 class="page-title">Schedules</h1>
        <Show when={manage()}>
          <Button variant="primary" onClick={() => setEditing('new')}>
            New schedule
          </Button>
        </Show>
      </div>
      <Show when={items()} fallback={<SkeletonList rows={5} label="Loading schedules" />}>
        <Show
          when={!loadError() || items()!.length}
          fallback={<Empty title="Couldn't load schedules">{loadError()}</Empty>}
        >
          <Show
            when={items()!.length}
            fallback={
              <Empty title="No schedules">
                A schedule queues an agent run on a cadence: an orchestrator pass every few hours, a weekly audit, a monthly dependency bump.
              </Empty>
            }
          >
            <div class="table-wrap">
              <table class="table">
                <thead>
                  <tr>
                    <th aria-label="Enabled" />
                    <th>Name</th>
                    <th>When</th>
                    <th>Runs as</th>
                    <th>Next</th>
                    <th>Last</th>
                    <th aria-label="Actions" />
                  </tr>
                </thead>
                <tbody>
                  <For each={items()!}>
                    {(s) => (
                      <>
                        <tr class={s.enabled ? '' : 'dim'}>
                          <td>
                            <label class="switch" title={s.enabled ? 'Pause' : 'Enable'}>
                              <input type="checkbox" checked={s.enabled} disabled={!manage()} onChange={() => void toggle(s)} aria-label={`${s.name} enabled`} />
                              <span />
                            </label>
                          </td>
                          <td>
                            <button class="link strong" onClick={() => setExpanded(expanded() === s.id ? '' : s.id)} aria-expanded={expanded() === s.id}>
                              {s.name}
                            </button>
                            <div class="muted small">{firstLine(s.prompt_template, 80) || (s.assumed_role === 'orchestrator' ? "The project's orchestrator prompt" : '')}</div>
                          </td>
                          <td>
                            <div>{describeCron(s.cron_expr, s.nth_weekday)}</div>
                            <div class="muted small mono">
                              {describeCron(s.cron_expr, s.nth_weekday).startsWith(s.cron_expr) ? s.timezone : `${s.cron_expr} · ${s.timezone}`}
                            </div>
                          </td>
                          <td>
                            <div>{s.assumed_role}</div>
                            <div class="muted small">{s.backend === 'auto' || !s.backend ? 'auto' : modelLabel(s.backend)}</div>
                          </td>
                          <td class="nowrap">{s.enabled ? <Ago iso={s.next_run_at} /> : <Badge>paused</Badge>}</td>
                          <td class="nowrap">
                            <Show when={s.last_run_at} fallback={<span class="muted">never</span>}>
                              <Ago iso={s.last_run_at} />
                            </Show>
                          </td>
                          <td>
                            <Show when={manage()}>
                              <Menu
                                label="⋯"
                                ariaLabel={`Actions for ${s.name}`}
                                size="sm"
                                variant="ghost"
                                items={[
                                  { label: 'Run now', onSelect: () => void runNow(s) },
                                  { label: 'Edit', onSelect: () => setEditing(s) },
                                  { label: 'Delete', danger: true, onSelect: () => void remove(s) },
                                ]}
                              />
                            </Show>
                          </td>
                        </tr>
                        <Show when={expanded() === s.id}>
                          <tr class="expanded">
                            <td />
                            <td colSpan={6}>
                              <pre class="brief">{s.prompt_template || "(empty: uses the project's orchestrator prompt)"}</pre>
                              <p class="muted small">
                                Overlap: {s.overlap_policy === 'queue' ? 'queue another run even if the last is still going' : 'skip while the last run is still going'}
                                {s.next_run_at ? ` · next ${fullDate(s.next_run_at)}` : ''}
                              </p>
                            </td>
                          </tr>
                        </Show>
                      </>
                    )}
                  </For>
                </tbody>
              </table>
            </div>
          </Show>
        </Show>
      </Show>
      <Show when={editing()} keyed>
        {(e) => (
          <ScheduleEditor
            slug={props.slug}
            schedule={e === 'new' ? null : e}
            onClose={() => setEditing(null)}
            onSaved={() => {
              setEditing(null);
              void load();
            }}
          />
        )}
      </Show>
    </div>
  );
}

function ScheduleEditor(props: { slug: string; schedule: Schedule | null; onClose: () => void; onSaved: () => void }) {
  const s = props.schedule;
  const [name, setName] = createSignal(s?.name || '');
  const [cron, setCron] = createSignal(s?.cron_expr || '0 9 * * 1-5');
  const [tz, setTz] = createSignal(s?.timezone || browserTZ());
  const [useNth, setUseNth] = createSignal(Boolean(s?.nth_weekday));
  const [nth, setNth] = createSignal(s?.nth_weekday?.nth || 2);
  const [weekday, setWeekday] = createSignal(s?.nth_weekday?.weekday ?? 2);
  const [role, setRole] = createSignal<'worker' | 'orchestrator'>(!s || s.assumed_role === 'orchestrator' ? 'orchestrator' : 'worker');
  const [backend, setBackend] = createSignal(s?.backend || 'auto');
  const [overlap, setOverlap] = createSignal(s?.overlap_policy || 'forbid');
  const [prompt, setPrompt] = createSignal(s?.prompt_template || '');
  const [preview, setPreview] = createSignal<{ next: string[]; error?: string } | null>(null);
  const nthValue = () => (useNth() ? { nth: nth(), weekday: weekday() } : null);

  let debounce: number | undefined;
  let previewSeq = 0;
  createEffect(
    on([cron, tz, useNth, nth, weekday], () => {
      clearTimeout(debounce);
      const seq = ++previewSeq;
      debounce = window.setTimeout(async () => {
        try {
          const p = await api.schedulePreview(cron(), tz(), nthValue());
          if (seq === previewSeq) setPreview(p);
        } catch (err) {
          if (seq === previewSeq) setPreview({ next: [], error: err instanceof Error ? err.message : String(err) });
        }
      }, 300);
    }),
  );
  onCleanup(() => clearTimeout(debounce));

  const [busy, save] = action(async () => {
    if (!name().trim()) throw new Error('Give the schedule a name');
    if (preview()?.error) throw new Error(`Cadence: ${preview()!.error}`);
    if (role() === 'worker' && !prompt().trim()) throw new Error('A worker schedule needs a prompt');
    const body = {
      name: name().trim(),
      cron_expr: cron().trim(),
      timezone: tz(),
      nth_weekday: nthValue(),
      assumed_role: role(),
      backend: backend(),
      overlap_policy: overlap(),
      prompt_template: prompt(),
    };
    if (s) await api.updateSchedule(s.id, body);
    else await api.createSchedule({ ...body, project: props.slug, enabled: true });
    toast(s ? `Saved ${body.name}` : `Created ${body.name}`);
    props.onSaved();
  });

  return (
    <Dialog
      title={s ? `Edit ${s.name}` : 'New schedule'}
      size="lg"
      onClose={props.onClose}
      dirty={() => (s ? name() !== s.name || prompt() !== s.prompt_template || cron() !== s.cron_expr : Boolean(name() || prompt()))}
      footer={
        <>
          <Button onClick={props.onClose}>Cancel</Button>
          <Button variant="primary" busy={busy()} onClick={() => void save()}>
            {s ? 'Save' : 'Create schedule'}
          </Button>
        </>
      }
    >
      <form
        class="stack"
        onSubmit={(e) => {
          e.preventDefault();
          void save();
        }}
      >
        <Field label="Name">
          <input value={name()} onInput={(e) => setName(e.currentTarget.value)} placeholder="weekday-orchestrator" autofocus />
        </Field>
        <div class="grid-2">
          <Field label="Cadence (cron)" hint={describeCron(cron(), nthValue())}>
            <div class="row nowrap">
              <input class="mono grow" value={cron()} onInput={(e) => setCron(e.currentTarget.value)} />
              <Menu label="Presets" size="sm" items={PRESETS.map((p) => ({ label: p.label, onSelect: () => setCron(p.cron) }))} />
            </div>
          </Field>
          <Field label="Time zone">
            <input list="tz-list" value={tz()} onChange={(e) => setTz(e.currentTarget.value)} />
            <datalist id="tz-list">
              <For each={timeZones()}>{(z) => <option value={z} />}</For>
            </datalist>
          </Field>
        </div>
        <div class="row">
          <label class="check">
            <input type="checkbox" checked={useNth()} onChange={(e) => setUseNth(e.currentTarget.checked)} />
            Only on the
          </label>
          <select value={String(nth())} disabled={!useNth()} onChange={(e) => setNth(Number(e.currentTarget.value))} aria-label="Which week">
            <For each={ORDINALS}>{(o, i) => <option value={i() + 1}>{o}</option>}</For>
          </select>
          <select value={String(weekday())} disabled={!useNth()} onChange={(e) => setWeekday(Number(e.currentTarget.value))} aria-label="Weekday">
            <For each={WEEKDAYS}>{(d, i) => <option value={i()}>{d}</option>}</For>
          </select>
          <span class={useNth() ? '' : 'muted'} title="The cron must also match that day. Patch Tuesday: 2nd Tuesday, with a cron that runs on Tuesdays">
            of the month
          </span>
        </div>
        <div class="preview">
          <Show when={preview()} fallback={<Skeleton class="skeleton-line skeleton-w-60" label="Working out the next runs" />}>
            {(p) => (
              <Show when={!p().error} fallback={<span class="error-text small">{p().error}</span>}>
                <span class="muted small">Next: </span>
                <For each={p().next}>
                  {(t, i) => (
                    <span class="small">
                      {i() ? ' · ' : ''}
                      {new Date(t).toLocaleString(undefined, { weekday: 'short', month: 'short', day: 'numeric', hour: '2-digit', minute: '2-digit', timeZone: tz() })}
                    </span>
                  )}
                </For>
                <span class="muted small"> ({tz()})</span>
              </Show>
            )}
          </Show>
        </div>
        <div class="grid-2">
          <Field group label="Runs as">
            <Segmented
              value={role()}
              onChange={setRole}
              options={[
                { value: 'orchestrator', label: 'Orchestrator pass' },
                { value: 'worker', label: 'Worker task' },
              ]}
            />
          </Field>
          <Field label="Model">
            <Show when={capacityLoaded()} fallback={<Skeleton class="skeleton-control" label="Loading models" />}>
              <Select value={backend()} items={models()} valueOf={(m) => m.id} labelOf={(m) => `${m.label} (tier ${m.tier})`} onChange={setBackend}>
                <option value="auto">Auto: strongest with budget when it fires</option>
                <Show when={backend() !== 'auto' && !models().some((m) => m.id === backend())}>
                  <option value={backend()}>{backend()}</option>
                </Show>
              </Select>
            </Show>
          </Field>
        </div>
        <Field
          label={role() === 'orchestrator' ? 'Prompt (optional)' : 'Prompt'}
          hint={
            role() === 'orchestrator'
              ? "Empty: the project's orchestrator prompt (Settings), like the Orchestrate button. Only one pass runs per project at a time."
              : 'The whole task: what to do, how to verify it, what to report. The runner adds the workspace and the reporting contract.'
          }
        >
          <textarea rows={8} value={prompt()} onInput={(e) => setPrompt(e.currentTarget.value)} />
        </Field>
        <Field label="If the last run is still going">
          <select value={overlap()} onChange={(e) => setOverlap(e.currentTarget.value)}>
            <option value="forbid">Skip this time</option>
            <option value="queue">Queue another run anyway</option>
          </select>
        </Field>
      </form>
    </Dialog>
  );
}

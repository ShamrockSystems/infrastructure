import { For, Show, createEffect, createSignal } from 'solid-js';
import { Schedule, api } from '../api';
import { models } from '../models';

// "auto" or a catalog model id, resolved when the schedule fires; a raw
// backend spec already stored on a schedule stays selectable.
const BACKENDS = () => ['auto', ...models().map((m) => m.id)];

export function SchedulesPanel(props: { projectSlug: string; onError: (m: string) => void }) {
  const [items, setItems] = createSignal<Schedule[]>([]);
  const [name, setName] = createSignal('');
  const [cronExpr, setCronExpr] = createSignal('0 9 * * *');
  const [nthWeekday, setNthWeekday] = createSignal('');
  const [backend, setBackend] = createSignal('auto');
  const [role, setRole] = createSignal('worker');
  const [prompt, setPrompt] = createSignal('');

  const [editing, setEditing] = createSignal<Schedule | null>(null);
  const [editName, setEditName] = createSignal('');
  const [editCron, setEditCron] = createSignal('');
  const [editTimezone, setEditTimezone] = createSignal('America/New_York');
  const [editNth, setEditNth] = createSignal('');
  const [editBackend, setEditBackend] = createSignal('auto');
  const [editRole, setEditRole] = createSignal('worker');
  const [editOverlap, setEditOverlap] = createSignal('forbid');
  const [editPrompt, setEditPrompt] = createSignal('');

  async function load() {
    try {
      setItems(await api.listSchedules(props.projectSlug));
    } catch (err: any) {
      props.onError(err.message);
    }
  }

  createEffect(() => {
    if (props.projectSlug) load();
  });

  function startEdit(sc: Schedule) {
    setEditing(sc);
    setEditName(sc.name);
    setEditCron(sc.cron_expr);
    setEditTimezone(sc.timezone || 'America/New_York');
    if (sc.nth_weekday) {
      setEditNth(sc.nth_weekday.weekday === 2 && sc.nth_weekday.nth === 2 ? 'patch-tuesday' : 'keep');
    } else {
      setEditNth('');
    }
    setEditBackend(sc.backend);
    setEditRole(sc.assumed_role);
    setEditOverlap(sc.overlap_policy || 'forbid');
    setEditPrompt(sc.prompt_template);
  }

  async function saveEdit(e: Event) {
    e.preventDefault();
    const sc = editing();
    if (!sc) return;
    try {
      let nth: { weekday: number; nth: number } | null = null;
      if (editNth() === 'patch-tuesday') {
        nth = { weekday: 2, nth: 2 };
      } else if (editNth() === 'keep' && sc.nth_weekday) {
        nth = sc.nth_weekday;
      }
      await api.updateSchedule(sc.id, {
        name: editName(),
        cron_expr: editCron(),
        timezone: editTimezone(),
        nth_weekday: nth,
        backend: editBackend(),
        assumed_role: editRole(),
        overlap_policy: editOverlap(),
        prompt_template: editPrompt(),
      });
      setEditing(null);
      await load();
    } catch (err: any) {
      props.onError(err.message);
    }
  }

  async function removeSchedule() {
    const sc = editing();
    if (!sc) return;
    try {
      await api.deleteSchedule(sc.id);
      setEditing(null);
      await load();
    } catch (err: any) {
      props.onError(err.message);
    }
  }

  async function toggle(id: string) {
    try {
      await api.toggleSchedule(id);
      await load();
    } catch (err: any) {
      props.onError(err.message);
    }
  }

  async function runNow(id: string) {
    try {
      await api.runScheduleNow(id);
      await load();
    } catch (err: any) {
      props.onError(err.message);
    }
  }

  async function create(e: Event) {
    e.preventDefault();
    try {
      let nth = null;
      if (nthWeekday() === 'patch-tuesday') {
        nth = { weekday: 2, nth: 2 };
      }
      await api.createSchedule({
        project: props.projectSlug,
        name: name(),
        cron_expr: cronExpr(),
        nth_weekday: nth,
        timezone: 'America/New_York',
        assumed_role: role(),
        backend: backend(),
        prompt_template: prompt(),
        overlap_policy: 'forbid',
        enabled: true,
      });
      setName('');
      setPrompt('');
      await load();
    } catch (err: any) {
      props.onError(err.message);
    }
  }

  return (
    <div style={{ display: 'flex', 'flex-direction': 'column', gap: '16px' }}>
      <div class="panel">
        <div class="toolbar">
          <h3 style={{ margin: 0 }}>Scheduled Agent Tasks</h3>
          <button class="btn" onClick={load}>Refresh</button>
        </div>
        <table class="table">
          <thead>
            <tr>
              <th>Name & Prompt</th>
              <th>Schedule</th>
              <th>Role / Backend</th>
              <th>Next Run</th>
              <th>State</th>
              <th>Actions</th>
            </tr>
          </thead>
          <tbody>
            <For each={items()}>
              {(s) => (
                <tr>
                  <td>
                    <strong>{s.name}</strong>
                    <div
                      style={{
                        'font-size': '12px',
                        color: 'var(--muted)',
                        'margin-top': '4px',
                        'max-width': '520px',
                        'white-space': 'pre-wrap',
                      }}
                    >
                      {s.prompt_template}
                    </div>
                  </td>
                  <td>
                    <code>{s.cron_expr}</code> ({s.timezone})
                    <Show when={s.nth_weekday}>
                      <span class="pill ok">nth={s.nth_weekday?.nth} dow={s.nth_weekday?.weekday}</span>
                    </Show>
                  </td>
                  <td>{s.assumed_role} · <code>{s.backend}</code></td>
                  <td style={{ 'font-size': '12px' }}>{s.next_run_at ? new Date(s.next_run_at).toLocaleString() : '-'}</td>
                  <td><span class={`pill ${s.enabled ? 'ok' : ''}`}>{s.enabled ? 'enabled' : 'paused'}</span></td>
                  <td class="row">
                    <button class="btn" onClick={() => startEdit(s)}>Edit</button>
                    <button class="btn" onClick={() => toggle(s.id)}>{s.enabled ? 'Pause' : 'Enable'}</button>
                    <button class="btn primary" onClick={() => runNow(s.id)}>Run Now</button>
                  </td>
                </tr>
              )}
            </For>
          </tbody>
        </table>
      </div>

      <form class="panel" onSubmit={create} style={{ display: 'flex', 'flex-direction': 'column', gap: '8px' }}>
        <h4 style={{ margin: 0 }}>Add Schedule</h4>
        <div class="row">
          <input placeholder="Name (e.g. weekly-audit)" value={name()} onInput={(e) => setName(e.currentTarget.value)} required />
          <input placeholder="Cron (e.g. 0 9 * * *)" value={cronExpr()} onInput={(e) => setCronExpr(e.currentTarget.value)} required />
          <select value={nthWeekday()} onChange={(e) => setNthWeekday(e.currentTarget.value)}>
            <option value="">Standard cron</option>
            <option value="patch-tuesday">2nd Tuesday (Patch Tuesday)</option>
          </select>
          <select value={backend()} onChange={(e) => setBackend(e.currentTarget.value)}>
            <For each={BACKENDS()}>
              {(b) => <option value={b}>{b}</option>}
            </For>
          </select>
          <select value={role()} onChange={(e) => setRole(e.currentTarget.value)}>
            <option value="worker">worker</option>
            <option value="orchestrator">orchestrator</option>
          </select>
        </div>
        <textarea placeholder="Task prompt template" value={prompt()} onInput={(e) => setPrompt(e.currentTarget.value)} required />
        <button type="submit" class="btn primary" style={{ 'align-self': 'flex-start' }}>Create Schedule</button>
      </form>

      <Show when={editing()}>
        {(sc) => (
          <div class="modal-backdrop" onClick={(e) => { if (e.target === e.currentTarget) setEditing(null); }}>
            <form class="modal" onSubmit={saveEdit} style={{ display: 'flex', 'flex-direction': 'column', gap: '12px' }}>
              <div class="row" style={{ 'justify-content': 'space-between' }}>
                <h3 style={{ margin: 0 }}>Edit Schedule: {sc().name}</h3>
                <button type="button" class="btn" onClick={() => setEditing(null)}>Close</button>
              </div>
              <div class="row">
                <input placeholder="Name" value={editName()} onInput={(e) => setEditName(e.currentTarget.value)} required />
                <input placeholder="Cron (e.g. 0 9 * * *)" value={editCron()} onInput={(e) => setEditCron(e.currentTarget.value)} required />
                <input placeholder="Timezone" value={editTimezone()} onInput={(e) => setEditTimezone(e.currentTarget.value)} required />
                <select value={editNth()} onChange={(e) => setEditNth(e.currentTarget.value)}>
                  <option value="">Standard cron</option>
                  <option value="patch-tuesday">2nd Tuesday (Patch Tuesday)</option>
                  <Show when={sc().nth_weekday && !(sc().nth_weekday?.weekday === 2 && sc().nth_weekday?.nth === 2)}>
                    <option value="keep">Keep existing nth_weekday ({sc().nth_weekday?.nth}/{sc().nth_weekday?.weekday})</option>
                  </Show>
                </select>
              </div>
              <div class="row">
                <select value={editBackend()} onChange={(e) => setEditBackend(e.currentTarget.value)}>
                  <For each={BACKENDS().includes(editBackend()) ? BACKENDS() : [editBackend(), ...BACKENDS()]}>
                    {(b) => <option value={b}>{b}</option>}
                  </For>
                </select>
                <select value={editRole()} onChange={(e) => setEditRole(e.currentTarget.value)}>
                  <option value="worker">worker</option>
                  <option value="orchestrator">orchestrator</option>
                </select>
                <select value={editOverlap()} onChange={(e) => setEditOverlap(e.currentTarget.value)}>
                  <option value="forbid">Overlap: forbid</option>
                  <option value="queue">Overlap: queue</option>
                </select>
              </div>
              <textarea
                rows={6}
                placeholder="Task prompt template"
                value={editPrompt()}
                onInput={(e) => setEditPrompt(e.currentTarget.value)}
                required
              />
              <div class="row" style={{ 'justify-content': 'space-between' }}>
                <button type="button" class="btn danger" onClick={removeSchedule}>Delete Schedule</button>
                <div class="row">
                  <button type="button" class="btn" onClick={() => setEditing(null)}>Cancel</button>
                  <button type="submit" class="btn primary">Save Changes</button>
                </div>
              </div>
            </form>
          </div>
        )}
      </Show>
    </div>
  );
}

import { For, Show, createEffect, createSignal } from 'solid-js';
import { Schedule, api } from '../api';

export function SchedulesPanel(props: { projectSlug: string; onError: (m: string) => void }) {
  const [items, setItems] = createSignal<Schedule[]>([]);
  const [name, setName] = createSignal('');
  const [cronExpr, setCronExpr] = createSignal('0 9 * * *');
  const [nthWeekday, setNthWeekday] = createSignal('');
  const [backend, setBackend] = createSignal('qwen:low');
  const [role, setRole] = createSignal('worker');
  const [prompt, setPrompt] = createSignal('');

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
              <th>Name</th>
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
                  <td><strong>{s.name}</strong></td>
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
            <option value="qwen:low">qwen:low</option>
            <option value="qwen4:low">qwen4:low</option>
            <option value="go:muse-ember-1.1-free:high">go:muse-ember-1.1-free:high</option>
          </select>
          <select value={role()} onChange={(e) => setRole(e.currentTarget.value)}>
            <option value="worker">worker</option>
            <option value="orchestrator">orchestrator</option>
          </select>
        </div>
        <textarea placeholder="Task prompt template" value={prompt()} onInput={(e) => setPrompt(e.currentTarget.value)} required />
        <button type="submit" class="btn primary" style={{ 'align-self': 'flex-start' }}>Create Schedule</button>
      </form>
    </div>
  );
}

import { For, Show, createEffect, createSignal } from 'solid-js';
import { AgentRun, api } from '../api';

export function RunsPanel(props: { projectSlug: string; onError: (m: string) => void }) {
  const [runs, setRuns] = createSignal<AgentRun[]>([]);

  async function load() {
    try {
      setRuns(await api.listRuns(props.projectSlug));
    } catch (err: any) {
      props.onError(err.message);
    }
  }

  createEffect(() => {
    if (props.projectSlug) load();
  });

  return (
    <div class="panel">
      <div class="toolbar">
        <h3 style={{ margin: 0 }}>herdr Sessions & Queue</h3>
        <button class="btn" onClick={load}>Refresh</button>
      </div>
      <table class="table">
        <thead>
          <tr>
            <th>Run</th>
            <th>Ticket</th>
            <th>Role</th>
            <th>Backend</th>
            <th>hc</th>
            <th>Status</th>
            <th>Turns</th>
            <th>Created</th>
          </tr>
        </thead>
        <tbody>
          <For each={runs()}>
            {(r) => (
              <tr>
                <td class="card-key">{r.id.slice(0, 8)}</td>
                <td>{r.ticket_key || '-'}</td>
                <td><span class="pill">{r.assumed_role}</span></td>
                <td>
                  <code>{r.backend}</code>
                  <Show when={r.model_note}>
                    <div style={{ 'font-size': '11px', color: 'var(--muted)', 'max-width': '320px' }}>{r.model_note}</div>
                  </Show>
                </td>
                <td class="card-key">{r.hc_addr || '-'}</td>
                <td>
                  <span class={`pill ${r.status === 'working' || r.status === 'idle' ? 'ok' : ['failed', 'blocked', 'lost', 'abandoned'].includes(r.status) ? 'foreign' : ''}`}>
                    {r.status}
                  </span>
                  <Show when={r.outcome}>
                    <span class="pill">{r.outcome}</span>
                  </Show>
                  <Show when={r.nudge_count > 0}>
                    <span class="pill warn">nudged {r.nudge_count}×</span>
                  </Show>
                  <Show when={r.outcome_summary}>
                    <div style={{ 'font-size': '12px', color: 'var(--muted)', 'white-space': 'pre-wrap', 'max-width': '520px' }}>{r.outcome_summary}</div>
                  </Show>
                  <Show when={r.last_error}>
                    <div style={{ color: 'var(--danger)', 'font-size': '12px' }}>{r.last_error}</div>
                  </Show>
                </td>
                <td>{r.turn_count}</td>
                <td style={{ 'font-size': '12px', color: 'var(--muted)' }}>{new Date(r.created_at).toLocaleString()}</td>
              </tr>
            )}
          </For>
        </tbody>
      </table>
    </div>
  );
}

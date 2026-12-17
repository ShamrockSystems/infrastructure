// The "Orchestrate" button: starts one orchestrator pass, or shows the pass
// already running (only one runs per project at a time).
import { Show } from 'solid-js';
import { api } from '../api';
import { duration } from '../lib/format';
import { A } from '../lib/router';
import { toast } from '../lib/toast';
import { Button, action, now } from '../lib/ui';
import { capacity, modelLabel } from '../models';
import { activeRuns, can, projectBySlug, refreshBoard } from '../state';

export function OrchestrateButton(props: { slug: string }) {
  const pass = () => activeRuns().find((r) => r.assumed_role === 'orchestrator' && r.project_slug === props.slug);
  const model = () => modelLabel(projectBySlug(props.slug)?.orchestrator_backend || capacity()?.policy.orchestrator);
  const [busy, run] = action(async () => {
    const r = await api.orchestrate(props.slug);
    toast(`Orchestrator pass queued on ${modelLabel(r.backend)}`, 'success', { label: 'Open', href: `/p/${props.slug}/runs/${r.id}` });
    await refreshBoard();
  });
  return (
    <Show when={can('run:dispatch')}>
      <Show
        when={pass()}
        fallback={
          <Button
            busy={busy()}
            onClick={() => void run()}
            title={`One pass over the board: answer follow-ups, triage, ask, dispatch and review. Runs on ${model() || 'the catalog orchestrator'}.`}
          >
            Orchestrate
          </Button>
        }
      >
        {(r) => (
          <A class="btn default pass-running" href={`/p/${props.slug}/runs/${r().id}`} title="An orchestrator pass is running">
            <span class="dot accent pulse" /> Pass {r().status} · {(now(), duration(r().started_at || r().created_at))}
          </A>
        )}
      </Show>
    </Show>
  );
}

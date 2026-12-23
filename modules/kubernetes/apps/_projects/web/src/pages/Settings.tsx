// A project's settings: what it is, its repository, how its orchestrator
// runs, its epics, its Discord board channel, and archiving it.
import { For, Show, createMemo, createSignal } from 'solid-js';
import { Project, api } from '../api';
import { openCreate } from '../components/CreateDialogs';
import { navigate } from '../lib/router';
import { toast } from '../lib/toast';
import { Badge, Button, Field, Select, Skeleton, action, confirmAction } from '../lib/ui';
import { capacity, capacityLoaded, modelLabel, models } from '../models';
import { boardError, boardLoaded, boardSlug, can, epics, loadBoard, loadProjects, me, projectBySlug, tickets } from '../state';

export function SettingsPage(props: { slug: string }) {
  return (
    <Show
      when={projectBySlug(props.slug)}
      keyed
      fallback={
        <div class="page">
          <Skeleton class="skeleton-panel" label="Loading settings" />
        </div>
      }
    >
      {(p) => <SettingsForm project={p} />}
    </Show>
  );
}

function SettingsForm(props: { project: Project }) {
  const p = props.project;
  const [name, setName] = createSignal(p.name);
  const [desc, setDesc] = createSignal(p.description);
  const [repo, setRepo] = createSignal(p.repo_url || '');
  const [branch, setBranch] = createSignal(p.base_branch || 'main');
  const [orchModel, setOrchModel] = createSignal(p.orchestrator_backend || '');
  const [orchMode, setOrchMode] = createSignal<'scheduled' | 'reactive'>(p.orchestration_mode === 'reactive' ? 'reactive' : 'scheduled');
  const [eventRules, setEventRules] = createSignal<string[]>(p.event_rules || []);
  const [customPrompt, setCustomPrompt] = createSignal(Boolean(p.orchestrator_prompt?.trim()));
  const [prompt, setPrompt] = createSignal(p.orchestrator_prompt || me()?.default_orchestrator_prompt || '');
  const manage = () => can('project:manage');

  const dirty = () =>
    name() !== p.name ||
    desc() !== p.description ||
    repo() !== (p.repo_url || '') ||
    branch() !== (p.base_branch || 'main') ||
    orchModel() !== (p.orchestrator_backend || '') ||
    orchMode() !== (p.orchestration_mode === 'reactive' ? 'reactive' : 'scheduled') ||
    [...eventRules()].sort().join(',') !== [...(p.event_rules || [])].sort().join(',') ||
    (customPrompt() ? prompt() : '') !== (p.orchestrator_prompt || '');

  const [saving, save] = action(async () => {
    await api.updateProject(p.slug, {
      name: name().trim(),
      description: desc(),
      repo_url: repo().trim(),
      base_branch: branch().trim() || 'main',
      orchestrator_backend: orchModel(),
      orchestration_mode: orchMode(),
      event_rules: eventRules(),
      orchestrator_prompt: customPrompt() ? prompt() : '',
    });
    toast('Settings saved');
    await loadProjects();
  });

  const [, archive] = action(async () => {
    const ok = await confirmAction({
      title: `Archive ${p.name}?`,
      body: 'It leaves the sidebar and its schedules stop mattering to you; tickets, runs and history are kept.',
      confirm: 'Archive',
      danger: true,
      typeToConfirm: p.slug,
    });
    if (!ok) return;
    await api.archiveProject(p.slug);
    toast(`Archived ${p.name}`);
    await loadProjects();
    navigate('/');
  });

  const [, createChannel] = action(async () => {
    await api.createProjectChannel(p.slug);
    toast('Discord channel created');
    await loadProjects();
  });

  const counts = createMemo(() => {
    const m = new Map<string, { open: number; all: number }>();
    for (const t of tickets()) {
      if (!t.epic_id) continue;
      const c = m.get(t.epic_id) || { open: 0, all: 0 };
      c.all++;
      if (!['done', 'wontfix'].includes(t.status)) c.open++;
      m.set(t.epic_id, c);
    }
    return m;
  });

  const [, closeEpic] = action(async (id: string, title: string) => {
    const open = counts().get(id)?.open || 0;
    const ok = await confirmAction({
      title: `Close epic ${title}?`,
      body: open ? `${open} of its tickets are still open; they keep the epic but it leaves the pickers.` : 'Its tickets keep the epic.',
      confirm: 'Close epic',
    });
    if (!ok) return;
    await api.closeEpic(id);
    toast(`Closed ${title}`);
    await loadBoard(p.slug, true);
  });

  return (
    <div class="page settings">
      <div class="toolbar sticky">
        <h1 class="page-title">Settings</h1>
        <Show when={manage()}>
          <div class="row">
            <Show when={dirty()}>
              <span class="muted small">Unsaved changes</span>
            </Show>
            <Button variant="primary" busy={saving()} disabled={!dirty()} onClick={() => void save()}>
              Save
            </Button>
          </div>
        </Show>
      </div>

      <fieldset disabled={!manage()} class="settings-sections">
        <section class="card-section">
          <h2>Project</h2>
          <div class="grid-2">
            <Field label="Name">
              <input value={name()} onInput={(e) => setName(e.currentTarget.value)} />
            </Field>
            <Field label="Slug and key prefix" hint="Fixed once created">
              <input value={`${p.slug} · ${p.key_prefix}-…`} disabled />
            </Field>
          </div>
          <Field label="Description" hint="Agents see this; say what the project is and where its conventions live.">
            <textarea rows={3} value={desc()} onInput={(e) => setDesc(e.currentTarget.value)} />
          </Field>
        </section>

        <section class="card-section">
          <h2>Repository</h2>
          <div class="grid-2">
            <Field label="Repository URL" hint="Each worker gets its own git worktree of it on herdr, on branch agent/<ticket>. Empty: runs get scratch directories.">
              <input value={repo()} onInput={(e) => setRepo(e.currentTarget.value)} placeholder="https://github.com/owner/repo.git" />
            </Field>
            <Field label="Base branch" hint="Worktrees branch from it; PRs target it">
              <input value={branch()} onInput={(e) => setBranch(e.currentTarget.value)} />
            </Field>
          </div>
        </section>

        <section class="card-section">
          <h2>Orchestrator</h2>
          <p class="muted">
            A pass reads the board, answers follow-ups, triages, asks you about unclear tickets, dispatches agents at a tier that fits each task, and sends stale
            PRs for review. It runs from the Orchestrate button and schedules, and in reactive mode also from board events.
          </p>
          <Field
            label="Passes"
            hint={orchMode() === 'reactive'
              ? 'Reactive: board events queue passes, coalesced (2 min quiet, 10 min at most) and limited to 6 per hour; the existing cron schedule stays as a safety sweep.'
              : 'Scheduled: passes start from the Orchestrate button and cron schedules only.'}
          >
            <Select
              value={orchMode()}
              items={['scheduled', 'reactive'] as const}
              valueOf={(v) => v}
              labelOf={(v) => (v === 'reactive' ? 'Reactive (events + cron safety sweep)' : 'Scheduled (button and cron)')}
              onChange={(v) => setOrchMode(v === 'reactive' ? 'reactive' : 'scheduled')}
            />
          </Field>
          <Field label="Model">
            <Show when={capacityLoaded()} fallback={<Skeleton class="skeleton-control" label="Loading models" />}>
              <Select value={orchModel()} items={models()} valueOf={(m) => m.id} labelOf={(m) => `${m.label} (tier ${m.tier})`} onChange={setOrchModel}>
                <option value="">Default ({modelLabel(capacity()?.policy.orchestrator) || 'the catalog orchestrator'})</option>
                <Show when={orchModel() && !models().some((m) => m.id === orchModel())}>
                  <option value={orchModel()}>{orchModel()}</option>
                </Show>
              </Select>
            </Show>
          </Field>
          <label class="check">
            <input
              type="checkbox"
              checked={customPrompt()}
              onChange={(e) => {
                setCustomPrompt(e.currentTarget.checked);
                if (e.currentTarget.checked && !prompt().trim()) setPrompt(me()?.default_orchestrator_prompt || '');
              }}
            />
            Use my own prompt for this project
          </label>
          <Show
            when={customPrompt()}
            fallback={
              <details>
                <summary class="muted">The default prompt</summary>
                <pre class="brief">{me()?.default_orchestrator_prompt}</pre>
              </details>
            }
          >
            <Field label="Prompt" hint="{{project}}, {{agenda}}, {{max_dispatches}} and {{max_conflict_fixes}} are filled in for each pass. Name tools and tiers, not models.">
              <textarea class="mono" rows={18} value={prompt()} onInput={(e) => setPrompt(e.currentTarget.value)} />
            </Field>
            <div>
              <Button size="sm" variant="ghost" onClick={() => setPrompt(me()?.default_orchestrator_prompt || '')}>
                Start over from the default
              </Button>
            </div>
          </Show>
        </section>

        <section class="card-section">
          <h2>Event rules</h2>
          <p class="muted">
            Server-side rules act directly on board events without an orchestrator pass. Each enabled rule appears as its own subscription in Events →
            Subscriptions, where you can see its matches or cancel it. Rules only queue runs: they never approve, merge, enqueue or arm a PR.
          </p>
          <label class="check">
            <input
              type="checkbox"
              checked={eventRules().includes('review_on_in_review')}
              onChange={(e) => {
                const on = e.currentTarget.checked;
                setEventRules((prev) => (on ? [...new Set([...prev, 'review_on_in_review'])] : prev.filter((r) => r !== 'review_on_in_review')));
              }}
            />
            Queue a review when a ticket with a PR enters in_review
          </label>
          <p class="muted small">
            When a ticket carrying a pull request moves into in_review, queue a reviewer run immediately (same model choice and delta review prompt as
            dispatch_review). Skipped when the ticket already has an active run, is dependency-blocked, or no reviewer model has budget.
          </p>
          <label class="check">
            <input
              type="checkbox"
              checked={eventRules().includes('conflict_fix_on_conflict')}
              onChange={(e) => {
                const on = e.currentTarget.checked;
                setEventRules((prev) => (on ? [...new Set([...prev, 'conflict_fix_on_conflict'])] : prev.filter((r) => r !== 'conflict_fix_on_conflict')));
              }}
            />
            Queue a conflict fix when an agent PR starts conflicting
          </label>
          <p class="muted small">
            When the PR probe finds a ticket's PR newly CONFLICTING, queue a conflict-fix run immediately under dispatch_conflict_fix's rules (agent
            branch, at most 8 files, no sops files, two attempts). Skipped when one of those refuses, the ticket has an active run or lease, or no
            worker model has budget; the orchestrator brief still lists it.
          </p>
        </section>
      </fieldset>

      <section class="card-section">
        <div class="section-head">
          <h2>Epics</h2>
          <Show when={can('epic:manage')}>
            <Button size="sm" onClick={() => openCreate('epic', { slug: p.slug })}>
              New epic
            </Button>
          </Show>
        </div>
        <Show when={boardSlug() === p.slug && (boardLoaded() || epics().length)} fallback={<Skeleton class="skeleton-panel skeleton-panel-sm" label="Loading epics" />}>
          <Show
            when={!boardError() || epics().length}
            fallback={<p class="error-text">Couldn't load epics: {boardError()}</p>}
          >
            <Show when={epics().length} fallback={<p class="muted">No epics. An epic groups tickets toward one larger goal.</p>}>
              <table class="table">
                <tbody>
                  <For each={epics()}>
                    {(ep) => (
                      <tr class={ep.status === 'closed' ? 'dim' : ''}>
                        <td>
                          <strong>{ep.title}</strong>
                          <div class="muted small mono">{ep.slug}</div>
                        </td>
                        <td class="muted">
                          {counts().get(ep.id)?.open || 0} open / {counts().get(ep.id)?.all || 0} tickets
                        </td>
                        <td>
                          <Badge tone={ep.status === 'open' ? 'ok' : 'muted'}>{ep.status}</Badge>
                        </td>
                        <td class="row end">
                          <Show when={ep.status === 'open' && can('epic:manage')}>
                            <Button size="sm" variant="ghost" onClick={() => void closeEpic(ep.id, ep.title)}>
                              Close
                            </Button>
                          </Show>
                        </td>
                      </tr>
                    )}
                  </For>
                </tbody>
              </table>
            </Show>
          </Show>
        </Show>
      </section>

      <Show when={me()?.discord_enabled}>
        <section class="card-section">
          <h2>Discord</h2>
          <Show
            when={projectBySlug(p.slug)?.discord_channel_id}
            fallback={
              <div class="row spread">
                <span class="muted">No board channel yet. Every project gets one; tickets get their own threads inside it.</span>
                <Show when={manage()}>
                  <Button onClick={() => void createChannel()}>Create its board channel</Button>
                </Show>
              </div>
            }
          >
            <p>
              Board channel <span class="mono">#{p.slug}</span>. Each ticket posts to its own thread there; epics post in the board channel with a label.
            </p>
          </Show>
        </section>
      </Show>

      <Show when={manage()}>
        <section class="card-section danger-zone">
          <h2>Archive</h2>
          <div class="row spread">
            <span class="muted">Hides the project. Tickets, runs and history are kept.</span>
            <Button variant="danger" onClick={() => void archive()}>
              Archive project
            </Button>
          </div>
        </section>
      </Show>
    </div>
  );
}

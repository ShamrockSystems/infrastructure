// A project's settings: what it is, its repository, how its orchestrator
// runs, its epics, its Discord channel, and archiving it.
import { For, Show, createMemo, createSignal } from 'solid-js';
import { Project, api } from '../api';
import { openCreate } from '../components/CreateDialogs';
import { navigate } from '../lib/router';
import { toast } from '../lib/toast';
import { Badge, Button, Field, action, confirmAction } from '../lib/ui';
import { capacity, modelLabel, models } from '../models';
import { can, epics, loadBoard, loadProjects, me, projectBySlug, tickets } from '../state';

export function SettingsPage(props: { slug: string }) {
  return (
    <Show when={projectBySlug(props.slug)} keyed fallback={<div class="loading">Loading…</div>}>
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
  const [customPrompt, setCustomPrompt] = createSignal(Boolean(p.orchestrator_prompt?.trim()));
  const [prompt, setPrompt] = createSignal(p.orchestrator_prompt || me()?.default_orchestrator_prompt || '');
  const manage = () => can('project:manage');

  const dirty = () =>
    name() !== p.name ||
    desc() !== p.description ||
    repo() !== (p.repo_url || '') ||
    branch() !== (p.base_branch || 'main') ||
    orchModel() !== (p.orchestrator_backend || '') ||
    (customPrompt() ? prompt() : '') !== (p.orchestrator_prompt || '');

  const [saving, save] = action(async () => {
    await api.updateProject(p.slug, {
      name: name().trim(),
      description: desc(),
      repo_url: repo().trim(),
      base_branch: branch().trim() || 'main',
      orchestrator_backend: orchModel(),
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

  const [, epicChannel] = action(async (id: string) => {
    await api.createEpicChannel(id);
    toast('Discord channel created');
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
            PRs for review. It runs from the Orchestrate button or a schedule.
          </p>
          <Field label="Model">
            <select value={orchModel()} onChange={(e) => setOrchModel(e.currentTarget.value)}>
              <option value="">Default ({modelLabel(capacity()?.policy.orchestrator) || 'the catalog orchestrator'})</option>
              <For each={models()}>{(m) => <option value={m.id}>{`${m.label} (tier ${m.tier})`}</option>}</For>
              <Show when={orchModel() && !models().some((m) => m.id === orchModel())}>
                <option value={orchModel()}>{orchModel()}</option>
              </Show>
            </select>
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
            <Field label="Prompt" hint="{{project}} and {{max_dispatches}} are filled in for each pass. Name tools and tiers, not models.">
              <textarea class="mono" rows={18} value={prompt()} onInput={(e) => setPrompt(e.currentTarget.value)} />
            </Field>
            <div>
              <Button size="sm" variant="ghost" onClick={() => setPrompt(me()?.default_orchestrator_prompt || '')}>
                Start over from the default
              </Button>
            </div>
          </Show>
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
                      <Show when={ep.discord_channel_id}>
                        <Badge tone="info">own channel</Badge>
                      </Show>
                    </td>
                    <td class="row end">
                      <Show when={me()?.discord_enabled && !ep.discord_channel_id && ep.status === 'open' && can('discord:create_channel')}>
                        <Button size="sm" variant="ghost" onClick={() => void epicChannel(ep.id)}>
                          Give it a channel
                        </Button>
                      </Show>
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
      </section>

      <Show when={me()?.discord_enabled}>
        <section class="card-section">
          <h2>Discord</h2>
          <Show
            when={projectBySlug(p.slug)?.discord_channel_id}
            fallback={
              <div class="row spread">
                <span class="muted">No channel yet. Tickets and runs post to it, and you can talk to agents from it.</span>
                <Show when={can('discord:create_channel')}>
                  <Button onClick={() => void createChannel()}>Create its channel</Button>
                </Show>
              </div>
            }
          >
            <p>
              Posts to <span class="mono">#{p.slug}</span>. Tickets and epics with their own channel post there instead.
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

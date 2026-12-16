import { For, Show, createSignal } from 'solid-js';
import { BOARD_COLUMNS, Epic, Project, Ticket, TicketStatus, api } from '../api';

interface Props {
  projects: Project[];
  activeSlug: string;
  onSelectProject: (slug: string) => void;
  epics: Epic[];
  tickets: Ticket[];
  onRefresh: () => Promise<void>;
  onOpenTicket: (key: string) => void;
  onError: (msg: string) => void;
  canManageProject: boolean;
  canDispatch: boolean;
  canCreateChannel: boolean;
  discordEnabled: boolean;
  defaultOrchBackend: string;
  defaultOrchPrompt: string;
}

const ORCH_BACKEND_PRESETS = [
  'qwen:high',
  'qwen:low',
  'qwen4:low',
  'qwen9b:low',
  'go:deepseek-v4.1-flash:high',
  'pi:claude-sonnet-5-5:high',
  'pi:claude-opus-5-5:medium',
  'claude:claude-sonnet-5-5',
  'agy:gemini-4-hydrogen-high',
];

export function Board(props: Props) {
  const [epicFilter, setEpicFilter] = createSignal('');
  const [showNewProj, setShowNewProj] = createSignal(false);
  const [showNewTicket, setShowNewTicket] = createSignal(false);
  const [showNewEpic, setShowNewEpic] = createSignal(false);
  const [showOrchSettings, setShowOrchSettings] = createSignal(false);

  const [orchBackend, setOrchBackend] = createSignal('');
  const [orchPrompt, setOrchPrompt] = createSignal('');
  const [repoURL, setRepoURL] = createSignal('');
  const [baseBranch, setBaseBranch] = createSignal('main');

  const [projName, setProjName] = createSignal('');
  const [projSlug, setProjSlug] = createSignal('');
  const [projPrefix, setProjPrefix] = createSignal('');
  const [projDesc, setProjDesc] = createSignal('');
  const [projAutoChan, setProjAutoChan] = createSignal(true);

  const [epicSlug, setEpicSlug] = createSignal('');
  const [epicTitle, setEpicTitle] = createSignal('');
  const [epicChan, setEpicChan] = createSignal(false);

  const [tTitle, setTTitle] = createSignal('');
  const [tBody, setTBody] = createSignal('');
  const [tStatus, setTStatus] = createSignal<TicketStatus>('ready');
  const [tPriority, setTPriority] = createSignal('medium');
  const [tLabels, setTLabels] = createSignal('');
  const [tEpicId, setTEpicId] = createSignal('');
  const [tCreateChan, setTCreateChan] = createSignal(false);

  const activeProject = () => props.projects.find((p) => p.slug === props.activeSlug);

  const filteredTickets = () =>
    props.tickets.filter((t) => !epicFilter() || t.epic_id === epicFilter());

  async function submitProject(e: Event) {
    e.preventDefault();
    try {
      await api.createProject({
        slug: projSlug(),
        key_prefix: projPrefix(),
        name: projName(),
        description: projDesc(),
        auto_create_channel: projAutoChan(),
      });
      setShowNewProj(false);
      await props.onRefresh();
      props.onSelectProject(projSlug().toLowerCase());
    } catch (err: any) {
      props.onError(err.message);
    }
  }

  async function submitEpic(e: Event) {
    e.preventDefault();
    try {
      await api.createEpic(props.activeSlug, {
        slug: epicSlug(),
        title: epicTitle(),
        description: '',
        create_channel: epicChan(),
      });
      setShowNewEpic(false);
      setEpicSlug('');
      setEpicTitle('');
      await props.onRefresh();
    } catch (err: any) {
      props.onError(err.message);
    }
  }

  async function submitTicket(e: Event) {
    e.preventDefault();
    try {
      await api.createTicket(props.activeSlug, {
        title: tTitle(),
        body_md: tBody(),
        status: tStatus(),
        priority: tPriority(),
        labels: tLabels().split(',').map((s) => s.trim()).filter(Boolean),
        epic_id: tEpicId() || null,
        create_channel: tCreateChan(),
      });
      setShowNewTicket(false);
      setTTitle('');
      setTBody('');
      await props.onRefresh();
    } catch (err: any) {
      props.onError(err.message);
    }
  }

  async function triggerOrchestrator() {
    try {
      await api.orchestrate(props.activeSlug);
      await props.onRefresh();
    } catch (err: any) {
      props.onError(err.message);
    }
  }

  function openOrchSettings() {
    const p = activeProject();
    if (!p) return;
    setOrchBackend(p.orchestrator_backend || props.defaultOrchBackend);
    setOrchPrompt(p.orchestrator_prompt || props.defaultOrchPrompt);
    setRepoURL(p.repo_url || '');
    setBaseBranch(p.base_branch || 'main');
    setShowOrchSettings(true);
  }

  async function saveOrchSettings(runAfter = false) {
    if (!props.activeSlug) return;
    try {
      await api.updateProject(props.activeSlug, {
        orchestrator_backend: orchBackend().trim(),
        orchestrator_prompt: orchPrompt(),
        repo_url: repoURL().trim(),
        base_branch: baseBranch().trim() || 'main',
      });
      if (runAfter) {
        await api.orchestrate(props.activeSlug);
      }
      setShowOrchSettings(false);
      await props.onRefresh();
    } catch (err: any) {
      props.onError(err.message);
    }
  }

  async function createProjectChannel() {
    if (!props.activeSlug) return;
    try {
      await api.createProjectChannel(props.activeSlug);
      await props.onRefresh();
    } catch (err: any) {
      props.onError(err.message);
    }
  }

  return (
    <div>
      <div class="toolbar">
        <div class="row">
          <select value={props.activeSlug} onChange={(e) => props.onSelectProject(e.currentTarget.value)}>
            <For each={props.projects}>
              {(p) => <option value={p.slug}>{p.name} ({p.key_prefix})</option>}
            </For>
          </select>
          <select value={epicFilter()} onChange={(e) => setEpicFilter(e.currentTarget.value)}>
            <option value="">All epics</option>
            <For each={props.epics}>
              {(ep) => <option value={ep.id}>{ep.title} ({ep.status})</option>}
            </For>
          </select>
          <Show when={activeProject()?.discord_channel_id}>
            <span class="pill ok">Discord #{activeProject()?.slug}</span>
          </Show>
          <Show when={props.discordEnabled && activeProject() && !activeProject()?.discord_channel_id && props.canCreateChannel}>
            <button class="btn" onClick={createProjectChannel}>Create Discord Channel</button>
          </Show>
        </div>

        <div class="row">
          <Show when={props.canDispatch}>
            <button class="btn" onClick={triggerOrchestrator}>
              Run Orchestrator ({activeProject()?.orchestrator_backend || props.defaultOrchBackend})
            </button>
          </Show>
          <Show when={props.canManageProject && activeProject()}>
            <button class="btn" onClick={openOrchSettings}>Orchestrator Settings</button>
          </Show>
          <button class="btn primary" onClick={() => setShowNewTicket(true)}>+ Ticket</button>
          <button class="btn" onClick={() => setShowNewEpic(true)}>+ Epic</button>
          <Show when={props.canManageProject}>
            <button class="btn" onClick={() => setShowNewProj(true)}>+ Project</button>
          </Show>
        </div>
      </div>

      <div class="board">
        <For each={BOARD_COLUMNS}>
          {(col) => {
            const items = () => filteredTickets().filter((t) => t.status === col.id);
            return (
              <div class="column">
                <div class="col-header">
                  <span>{col.label}</span>
                  <span class="pill">{items().length}</span>
                </div>
                <For each={items()}>
                  {(t) => (
                    <div class="card" onClick={() => props.onOpenTicket(t.key)}>
                      <div class="row" style={{ 'justify-content': 'space-between' }}>
                        <span class="card-key">{t.key}</span>
                        <span class={`pill ${t.priority === 'urgent' || t.priority === 'high' ? 'warn' : ''}`}>{t.priority}</span>
                      </div>
                      <div class="card-title">{t.title}</div>
                      <div class="row">
                        <Show when={t.source_trust === 'foreign'}>
                          <span class="pill foreign">foreign</span>
                        </Show>
                        <Show when={t.lease}>
                          <span class="pill ok">leased: {t.lease?.holder_label}</span>
                        </Show>
                        <Show when={t.active_run_count > 0}>
                          <span class="pill ok">{t.active_run_count} run(s)</span>
                        </Show>
                        <For each={t.labels}>{(lbl) => <span class="pill">{lbl}</span>}</For>
                      </div>
                    </div>
                  )}
                </For>
              </div>
            );
          }}
        </For>
      </div>

      <Show when={showNewProj()}>
        <div class="modal-backdrop" onClick={() => setShowNewProj(false)}>
          <form class="modal" onClick={(e) => e.stopPropagation()} onSubmit={submitProject}>
            <h3>New Project</h3>
            <input placeholder="Name (e.g. Transit Tracker)" value={projName()} onInput={(e) => setProjName(e.currentTarget.value)} required />
            <div class="row">
              <input placeholder="Slug (e.g. transit-tracker)" value={projSlug()} onInput={(e) => setProjSlug(e.currentTarget.value)} required />
              <input placeholder="Key prefix (e.g. TT)" value={projPrefix()} onInput={(e) => setProjPrefix(e.currentTarget.value)} required />
            </div>
            <textarea placeholder="Description" value={projDesc()} onInput={(e) => setProjDesc(e.currentTarget.value)} />
            <label class="row">
              <input type="checkbox" checked={projAutoChan()} onChange={(e) => setProjAutoChan(e.currentTarget.checked)} />
              Auto-create Discord channel in active category
            </label>
            <div class="row" style={{ 'justify-content': 'flex-end' }}>
              <button type="button" class="btn" onClick={() => setShowNewProj(false)}>Cancel</button>
              <button type="submit" class="btn primary">Create Project</button>
            </div>
          </form>
        </div>
      </Show>

      <Show when={showNewEpic()}>
        <div class="modal-backdrop" onClick={() => setShowNewEpic(false)}>
          <form class="modal" onClick={(e) => e.stopPropagation()} onSubmit={submitEpic}>
            <h3>New Epic / Subproject</h3>
            <input placeholder="Slug (e.g. k8s-v2)" value={epicSlug()} onInput={(e) => setEpicSlug(e.currentTarget.value)} required />
            <input placeholder="Title" value={epicTitle()} onInput={(e) => setEpicTitle(e.currentTarget.value)} required />
            <label class="row">
              <input type="checkbox" checked={epicChan()} onChange={(e) => setEpicChan(e.currentTarget.checked)} />
              Create dedicated Discord channel now
            </label>
            <div class="row" style={{ 'justify-content': 'flex-end' }}>
              <button type="button" class="btn" onClick={() => setShowNewEpic(false)}>Cancel</button>
              <button type="submit" class="btn primary">Create Epic</button>
            </div>
          </form>
        </div>
      </Show>

      <Show when={showNewTicket()}>
        <div class="modal-backdrop" onClick={() => setShowNewTicket(false)}>
          <form class="modal" onClick={(e) => e.stopPropagation()} onSubmit={submitTicket}>
            <h3>New Ticket ({props.activeSlug})</h3>
            <input placeholder="Title" value={tTitle()} onInput={(e) => setTTitle(e.currentTarget.value)} required />
            <div class="row">
              <select value={tStatus()} onChange={(e) => setTStatus(e.currentTarget.value as TicketStatus)}>
                <For each={BOARD_COLUMNS}>{(c) => <option value={c.id}>{c.label}</option>}</For>
              </select>
              <select value={tPriority()} onChange={(e) => setTPriority(e.currentTarget.value)}>
                <option value="low">low</option>
                <option value="medium">medium</option>
                <option value="high">high</option>
                <option value="urgent">urgent</option>
              </select>
              <select value={tEpicId()} onChange={(e) => setTEpicId(e.currentTarget.value)}>
                <option value="">No epic</option>
                <For each={props.epics}>{(ep) => <option value={ep.id}>{ep.title}</option>}</For>
              </select>
            </div>
            <input placeholder="Labels (comma-separated, e.g. swarm-eligible, security)" value={tLabels()} onInput={(e) => setTLabels(e.currentTarget.value)} />
            <textarea placeholder="Markdown description" value={tBody()} onInput={(e) => setTBody(e.currentTarget.value)} />
            <label class="row">
              <input type="checkbox" checked={tCreateChan()} onChange={(e) => setTCreateChan(e.currentTarget.checked)} />
              Create dedicated Discord channel for this ticket
            </label>
            <div class="row" style={{ 'justify-content': 'flex-end' }}>
              <button type="button" class="btn" onClick={() => setShowNewTicket(false)}>Cancel</button>
              <button type="submit" class="btn primary">Create Ticket</button>
            </div>
          </form>
        </div>
      </Show>

      <Show when={showOrchSettings() && activeProject()}>
        {(proj) => (
          <div class="modal-backdrop" onClick={() => setShowOrchSettings(false)}>
            <form
              class="modal"
              onClick={(e) => e.stopPropagation()}
              onSubmit={(e) => {
                e.preventDefault();
                void saveOrchSettings(false);
              }}
              style={{ display: 'flex', 'flex-direction': 'column', gap: '10px' }}
            >
              <div class="row" style={{ 'justify-content': 'space-between' }}>
                <h3 style={{ margin: 0 }}>Orchestrator Settings ({proj().slug})</h3>
                <button type="button" class="btn" onClick={() => setShowOrchSettings(false)}>Close</button>
              </div>
              <label style={{ display: 'flex', 'flex-direction': 'column', gap: '4px' }}>
                <span>Backend</span>
                <input
                  list="orchestrator-backends"
                  placeholder={props.defaultOrchBackend}
                  value={orchBackend()}
                  onInput={(e) => setOrchBackend(e.currentTarget.value)}
                  required
                />
                <datalist id="orchestrator-backends">
                  <For each={ORCH_BACKEND_PRESETS}>{(b) => <option value={b} />}</For>
                </datalist>
                <span style={{ 'font-size': '12px', color: 'var(--muted)' }}>
                  Supports <code>qwen:high</code>, <code>qwen:low</code>, <code>qwen4:low</code>, <code>qwen9b:low</code>, <code>go:deepseek-v4.1-flash:high</code>, <code>pi:provider/model:thinking</code>, <code>claude[:model]</code>, <code>agy[:model]</code>.
                </span>
              </label>
              <label style={{ display: 'flex', 'flex-direction': 'column', gap: '4px' }}>
                <span>Repository</span>
                <div class="row">
                  <input
                    style={{ flex: 1 }}
                    placeholder="https://github.com/owner/repo.git (empty: runs get scratch directories)"
                    value={repoURL()}
                    onInput={(e) => setRepoURL(e.currentTarget.value)}
                  />
                  <input placeholder="main" value={baseBranch()} onInput={(e) => setBaseBranch(e.currentTarget.value)} />
                </div>
                <span style={{ 'font-size': '12px', color: 'var(--muted)' }}>
                  Each worker run gets its own git worktree of this repository on herdr, on branch <code>agent/&lt;ticket&gt;</code> from the base branch.
                </span>
              </label>
              <label style={{ display: 'flex', 'flex-direction': 'column', gap: '4px' }}>
                <span>Prompt Template</span>
                <textarea
                  rows={8}
                  placeholder={props.defaultOrchPrompt}
                  value={orchPrompt()}
                  onInput={(e) => setOrchPrompt(e.currentTarget.value)}
                />
              </label>
              <div class="row" style={{ 'justify-content': 'space-between' }}>
                <button
                  type="button"
                  class="btn"
                  onClick={() => {
                    setOrchBackend(props.defaultOrchBackend);
                    setOrchPrompt(props.defaultOrchPrompt);
                  }}
                >
                  Reset to Default
                </button>
                <div class="row">
                  <button type="button" class="btn" onClick={() => setShowOrchSettings(false)}>Cancel</button>
                  <button type="submit" class="btn primary">Save</button>
                  <Show when={props.canDispatch}>
                    <button type="button" class="btn primary" onClick={() => void saveOrchSettings(true)}>Save &amp; Run</button>
                  </Show>
                </div>
              </div>
            </form>
          </div>
        )}
      </Show>
    </div>
  );
}

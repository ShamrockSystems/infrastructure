import { Show, createEffect, createSignal } from 'solid-js';
import { Epic, MeResponse, Project, Ticket, api, setCSRF } from './api';
import { Board } from './components/Board';
import { TicketModal } from './components/TicketModal';
import { RunsPanel } from './components/RunsPanel';
import { SchedulesPanel } from './components/SchedulesPanel';
import { AdminPanel } from './components/AdminPanel';

type Tab = 'board' | 'runs' | 'schedules' | 'rbac';

export function App() {
  const [me, setMe] = createSignal<MeResponse | null>(null);
  const [tab, setTab] = createSignal<Tab>('board');
  const [projects, setProjects] = createSignal<Project[]>([]);
  const [activeSlug, setActiveSlug] = createSignal('');
  const [epics, setEpics] = createSignal<Epic[]>([]);
  const [tickets, setTickets] = createSignal<Ticket[]>([]);
  const [openTicketKey, setOpenTicketKey] = createSignal('');
  const [error, setError] = createSignal('');

  async function loadAll() {
    try {
      const m = await api.me();
      setMe(m);
      if (!m.authenticated) return;
      if (m.csrf) setCSRF(m.csrf);
      const projs = await api.listProjects();
      setProjects(projs);
      const slug = activeSlug() || projs[0]?.slug || '';
      if (slug && slug !== activeSlug()) setActiveSlug(slug);
      if (slug) {
        const [eps, tix] = await Promise.all([api.listEpics(slug), api.listTickets(slug)]);
        setEpics(eps);
        setTickets(tix);
      }
    } catch (err: any) {
      setError(err.message);
    }
  }

  createEffect(() => {
    loadAll();
  });

  async function selectProject(slug: string) {
    setActiveSlug(slug);
    try {
      const [eps, tix] = await Promise.all([api.listEpics(slug), api.listTickets(slug)]);
      setEpics(eps);
      setTickets(tix);
    } catch (err: any) {
      setError(err.message);
    }
  }

  const caps = () => me()?.role?.capabilities || [];

  return (
    <div>
      <header class="topbar">
        <div class="brand">
          <span>Shamrock Projects</span>
          <span class={`pill ${me()?.discord_enabled ? 'ok' : ''}`}>
            Discord: {me()?.discord_enabled ? 'connected' : 'standby'}
          </span>
        </div>

        <Show when={me()?.authenticated}>
          <nav class="nav">
            <button class={tab() === 'board' ? 'active' : ''} onClick={() => setTab('board')}>Board</button>
            <button class={tab() === 'runs' ? 'active' : ''} onClick={() => setTab('runs')}>herdr Runs</button>
            <button class={tab() === 'schedules' ? 'active' : ''} onClick={() => setTab('schedules')}>Schedules</button>
            <button class={tab() === 'rbac' ? 'active' : ''} onClick={() => setTab('rbac')}>RBAC & Swarms</button>
          </nav>

          <div class="row">
            <span class="pill ok">{me()?.principal?.display_name} ({me()?.role?.name})</span>
            <button class="btn" onClick={async () => { await api.logout(); await loadAll(); }}>Log out</button>
          </div>
        </Show>
      </header>

      <main class="container">
        <Show when={error()}>
          <div class="error-banner" onClick={() => setError('')}>{error()}</div>
        </Show>

        <Show
          when={me()?.authenticated}
          fallback={
            <div class="panel" style={{ 'max-width': '480px', margin: '60px auto', 'text-align': 'center' }}>
              <h2>Shamrock Projects</h2>
              <p style={{ color: 'var(--muted)' }}>
                Sign in with your Keycloak passkey account to manage projects, Kanban boards, scheduled agent tasks, and herdr sessions.
              </p>
              <a class="btn primary" href="/auth/login?return_to=/" style={{ display: 'inline-block', 'margin-top': '10px' }}>
                Sign in with Keycloak
              </a>
            </div>
          }
        >
          <Show when={tab() === 'board'}>
            <Board
              projects={projects()}
              activeSlug={activeSlug()}
              onSelectProject={selectProject}
              epics={epics()}
              tickets={tickets()}
              onRefresh={loadAll}
              onOpenTicket={(k) => setOpenTicketKey(k)}
              onError={setError}
              canManageProject={caps().includes('project:manage')}
              canDispatch={caps().includes('run:dispatch')}
              canCreateChannel={caps().includes('discord:create_channel')}
              discordEnabled={Boolean(me()?.discord_enabled)}
              defaultOrchBackend={me()?.default_orchestrator_backend || 'qwen:high'}
              defaultOrchPrompt={me()?.default_orchestrator_prompt || ''}
            />
          </Show>
          <Show when={tab() === 'runs'}>
            <RunsPanel projectSlug={activeSlug()} onError={setError} />
          </Show>
          <Show when={tab() === 'schedules'}>
            <SchedulesPanel projectSlug={activeSlug()} onError={setError} />
          </Show>
          <Show when={tab() === 'rbac'}>
            <AdminPanel onError={setError} />
          </Show>
        </Show>
      </main>

      <Show when={openTicketKey()}>
        <TicketModal
          ticketKey={openTicketKey()}
          onClose={() => setOpenTicketKey('')}
          onUpdated={loadAll}
          onError={setError}
          discordEnabled={Boolean(me()?.discord_enabled)}
        />
      </Show>
    </div>
  );
}

// The app shell: a sidebar with the projects (and, for the open one, its
// pages and epics), a top bar with where you are, quota and "New", and the
// page for the URL. Routes:
//   /p/:slug                board (filters in the query string)
//   /p/:slug/t/:key         a ticket, over the board
//   /p/:slug/runs[/:id]     runs, and one run
//   /p/:slug/events         event log (live tail) and subscriptions
//   /p/:slug/schedules      schedules
//   /p/:slug/settings       project settings
//   /admin                  access (principals and roles)
//   /budget                 model budget (catalog defaults and overrides)
//   /t/:key                 a ticket by key (links from Discord, markdown)
import { For, JSX, Match, Show, Switch, createEffect, createSignal, onCleanup, onMount } from 'solid-js';
import { api } from './api';
import { CapacityWidget } from './components/Capacity';
import { CreateDialogs, openCreate } from './components/CreateDialogs';
import { A, match, navigate, path, query, withQuery } from './lib/router';
import { Toaster } from './lib/toast';
import { ConfirmHost, Menu, PromptHost, Skeleton } from './lib/ui';
import { startCapacityPolling } from './models';
import { AdminPage } from './pages/Admin';
import { BoardPage } from './pages/Board';
import { BudgetPage } from './pages/Budget';
import { EventsPage } from './pages/Events';
import { RunsPage } from './pages/Runs';
import { SchedulesPage } from './pages/Schedules';
import { SettingsPage } from './pages/Settings';
import { TicketPanel } from './pages/TicketPanel';
import {
  activeRuns,
  boardLoaded,
  boardSlug,
  can,
  epics,
  lastProject,
  loadBoard,
  loadMe,
  loadProjects,
  me,
  projectBySlug,
  projectForKey,
  projects,
  rememberProject,
  startPolling,
  tickets,
} from './state';

export function App() {
  const [ready, setReady] = createSignal(false);
  onMount(async () => {
    await loadMe();
    if (me()?.authenticated) {
      await loadProjects();
      startPolling();
      startCapacityPolling();
    }
    setReady(true);
  });

  return (
    <>
      <Show
        when={ready()}
        fallback={
          <div class="splash" role="status" aria-busy="true" aria-label="Loading Projects">
            <Skeleton class="splash-block" />
          </div>
        }
      >
        <Show when={me()?.authenticated} fallback={<SignIn />}>
          <Shell />
        </Show>
      </Show>
      <Toaster />
      <ConfirmHost />
      <PromptHost />
    </>
  );
}

function SignIn() {
  const returnTo = encodeURIComponent(location.pathname + location.search);
  return (
    <div class="signin">
      <div class="signin-card">
        <div class="logo">🍀</div>
        <h1>Shamrock Projects</h1>
        <p class="muted">Boards, agent runs and schedules for the Shamrock estate.</p>
        <a class="btn primary" href={`/auth/login?return_to=${returnTo}`}>
          Sign in with Keycloak
        </a>
      </div>
    </div>
  );
}

// route works out which page the URL is.
const route = () => {
  const p = path();
  let m: Record<string, string> | null;
  if ((m = match('/p/:slug/t/:key', p))) return { page: 'board' as const, slug: m.slug, ticket: m.key };
  if ((m = match('/p/:slug/runs/:id', p))) return { page: 'runs' as const, slug: m.slug, run: m.id };
  if ((m = match('/p/:slug/runs', p))) return { page: 'runs' as const, slug: m.slug };
  if ((m = match('/p/:slug/events', p))) return { page: 'events' as const, slug: m.slug };
  if ((m = match('/p/:slug/schedules', p))) return { page: 'schedules' as const, slug: m.slug };
  if ((m = match('/p/:slug/settings', p))) return { page: 'settings' as const, slug: m.slug };
  if ((m = match('/p/:slug', p))) return { page: 'board' as const, slug: m.slug };
  if (match('/admin', p)) return { page: 'admin' as const, slug: '' };
  if (match('/budget', p)) return { page: 'budget' as const, slug: '' };
  if ((m = match('/t/:key', p))) return { page: 'ticket-redirect' as const, slug: '', ticket: m.key };
  return { page: 'home' as const, slug: '' };
};

function Shell() {
  const [navOpen, setNavOpen] = createSignal(false);
  const slug = () => route().slug;

  // Redirects: home to the last project; /t/KEY to its project.
  createEffect(() => {
    const r = route();
    const ps = projects();
    if (r.page === 'home' && ps.length) {
      const s = projectBySlug(lastProject()) ? lastProject() : ps[0].slug;
      navigate(`/p/${s}`, { replace: true });
    } else if (r.page === 'ticket-redirect' && ps.length) {
      const p = projectForKey(r.ticket!);
      navigate(p ? `/p/${p.slug}/t/${r.ticket}` : '/', { replace: true });
    }
  });

  // The open project's board data follows the URL.
  createEffect(() => {
    const s = slug();
    if (s && s !== boardSlug()) {
      rememberProject(s);
      void loadBoard(s);
    }
  });
  createEffect(() => {
    path();
    setNavOpen(false);
  });

  const project = () => projectBySlug(slug());

  // Keyboard: c new ticket, / filter the board.
  const onKey = (e: KeyboardEvent) => {
    const el = e.target as HTMLElement;
    if (e.defaultPrevented || e.metaKey || e.ctrlKey || e.altKey || el.closest('input, textarea, select, [contenteditable]') || document.querySelector('[role=dialog]')) return;
    if (e.key === 'c' && slug() && can('ticket:create')) {
      e.preventDefault();
      openCreate('ticket', { slug: slug() });
    } else if (e.key === '/' && route().page === 'board') {
      e.preventDefault();
      document.getElementById('board-search')?.focus();
    }
  };
  onMount(() => document.addEventListener('keydown', onKey));
  onCleanup(() => document.removeEventListener('keydown', onKey));

  return (
    <div class={`app ${navOpen() ? 'nav-open' : ''}`}>
      <Sidebar slug={slug()} />
      <div class="nav-scrim" onClick={() => setNavOpen(false)} />
      <div class="main">
        <header class="topbar">
          <button class="icon-btn nav-toggle" aria-label="Menu" onClick={() => setNavOpen(!navOpen())}>
            ☰
          </button>
          <nav class="crumbs" aria-label="Breadcrumb">
            <Show when={project()} fallback={<span>{route().page === 'admin' ? 'Access' : route().page === 'budget' ? 'Budget' : ''}</span>}>
              {(p) => (
                <>
                  <A href={`/p/${p().slug}`} class="crumb-project">
                    {p().name}
                  </A>
                  <span class="crumb-sep">/</span>
                  <span>{{ board: 'Board', runs: 'Runs', events: 'Events', schedules: 'Schedules', settings: 'Settings' }[route().page as string] || ''}</span>
                </>
              )}
            </Show>
          </nav>
          <div class="topbar-right">
            <CapacityWidget />
            <Show when={can('ticket:create') || can('project:manage')}>
              <Menu
                label="New"
                variant="primary"
                items={[
                  !!slug() && can('ticket:create') && { label: 'Ticket', hint: 'c', onSelect: () => openCreate('ticket', { slug: slug() }) },
                  !!slug() && can('epic:manage') && { label: 'Epic', onSelect: () => openCreate('epic', { slug: slug() }) },
                  can('project:manage') && { label: 'Project', onSelect: () => openCreate('project') },
                ]}
              />
            </Show>
          </div>
        </header>
        <main class="content">
          <Switch fallback={<Show when={!projects().length}><NoProjects /></Show>}>
            <Match when={route().slug && !project() && projects().length}>
              <div class="page">
                <h1 class="page-title">No project “{route().slug}”</h1>
                <p class="muted">It may have been archived or renamed.</p>
              </div>
            </Match>
            <Match when={route().page === 'board' && route().slug}>
              <BoardPage slug={route().slug} />
            </Match>
            <Match when={route().page === 'runs' && route().slug}>
              <RunsPage slug={route().slug} runId={route().run} />
            </Match>
            <Match when={route().page === 'events' && route().slug}>
              <EventsPage slug={route().slug} />
            </Match>
            <Match when={route().page === 'schedules' && route().slug}>
              <SchedulesPage slug={route().slug} />
            </Match>
            <Match when={route().page === 'settings' && route().slug}>
              <SettingsPage slug={route().slug} />
            </Match>
            <Match when={route().page === 'admin'}>
              <AdminPage />
            </Match>
            <Match when={route().page === 'budget'}>
              <BudgetPage />
            </Match>
          </Switch>
        </main>
      </div>
      <Show when={route().page === 'board' && route().slug ? route().ticket : undefined} keyed>
        {(key) => <TicketPanel ticketKey={key} slug={route().slug} onClose={() => navigate(withQuery(`/p/${route().slug}`))} />}
      </Show>
      <CreateDialogs />
    </div>
  );
}

function NoProjects() {
  return (
    <div class="page">
      <div class="empty">
        <strong>No projects yet</strong>
        <Show when={can('project:manage')} fallback={<p class="muted">Ask the operator to create one.</p>}>
          <button class="btn primary" onClick={() => openCreate('project')}>
            Create the first project
          </button>
        </Show>
      </div>
    </div>
  );
}

function NavItem(props: { href: string; active: boolean; children: JSX.Element; badge?: JSX.Element }) {
  return (
    <A href={props.href} class={`nav-item ${props.active ? 'active' : ''}`} aria-current={props.active ? 'page' : undefined}>
      <span>{props.children}</span>
      {props.badge}
    </A>
  );
}

function Sidebar(props: { slug: string }) {
  const page = () => route().page;
  // Parked runs (waiting, waking) hold no model lane: counted on Events.
  const running = () => activeRuns().filter((r) => r.project_slug === props.slug && !['queued', 'waiting', 'waking'].includes(r.status)).length;
  const queued = () => activeRuns().filter((r) => r.project_slug === props.slug && r.status === 'queued').length;
  const waiting = () => activeRuns().filter((r) => r.project_slug === props.slug && (r.status === 'waiting' || r.status === 'waking')).length;
  const openCount = (epicId: string) => tickets().filter((t) => t.epic_id === epicId && !['done', 'wontfix'].includes(t.status)).length;
  const epicParam = () => query().get('epic');
  const logout = async () => {
    try {
      await api.logout();
    } finally {
      location.href = '/';
    }
  };

  return (
    <aside class="sidebar" aria-label="Projects">
      <A href="/" class="brand">
        <span class="logo">🍀</span> Projects
      </A>
      <nav class="side-nav">
        <For each={projects()}>
          {(p) => (
            <div class={`side-project ${p.slug === props.slug ? 'open' : ''}`}>
              <A href={`/p/${p.slug}`} class="side-project-name">
                <span>{p.name}</span>
                <span class="muted mono small">{p.key_prefix}</span>
              </A>
              <Show when={p.slug === props.slug}>
                <div class="side-sub">
                  <NavItem href={`/p/${p.slug}`} active={page() === 'board'}>
                    Board
                  </NavItem>
                  <NavItem
                    href={`/p/${p.slug}/runs`}
                    active={page() === 'runs'}
                    badge={
                      <Show when={running() || queued()}>
                        <span class="nav-badge" title={`${running()} running, ${queued()} queued`}>
                          <Show when={running()}>
                            <span class="dot accent pulse" />
                          </Show>
                          {running() + queued()}
                        </span>
                      </Show>
                    }
                  >
                    Runs
                  </NavItem>
                  <NavItem
                    href={`/p/${p.slug}/events`}
                    active={page() === 'events'}
                    badge={
                      <Show when={waiting()}>
                        <span class="nav-badge" title={`${waiting()} run${waiting() === 1 ? '' : 's'} waiting on events`}>
                          ⏸ {waiting()}
                        </span>
                      </Show>
                    }
                  >
                    Events
                  </NavItem>
                  <NavItem href={`/p/${p.slug}/schedules`} active={page() === 'schedules'}>
                    Schedules
                  </NavItem>
                  <NavItem href={`/p/${p.slug}/settings`} active={page() === 'settings'}>
                    Settings
                  </NavItem>
                  <Show
                    when={boardSlug() === p.slug && (boardLoaded() || epics().length)}
                    fallback={
                      <>
                        <div class="side-heading">Epics</div>
                        <div class="side-skeleton" role="status" aria-busy="true" aria-label="Loading epics">
                          <Skeleton class="skeleton-line" />
                          <Skeleton class="skeleton-line skeleton-w-70" />
                          <Skeleton class="skeleton-line skeleton-w-50" />
                        </div>
                      </>
                    }
                  >
                    <Show when={epics().some((e) => e.status === 'open')}>
                      <div class="side-heading">Epics</div>
                      <For each={epics().filter((e) => e.status === 'open')}>
                        {(ep) => (
                          <NavItem href={`/p/${p.slug}?epic=${ep.id}`} active={page() === 'board' && epicParam() === ep.id} badge={<span class="muted small">{openCount(ep.id)}</span>}>
                            {ep.title}
                          </NavItem>
                        )}
                      </For>
                    </Show>
                  </Show>
                </div>
              </Show>
            </div>
          )}
        </For>
        <Show when={can('project:manage')}>
          <button class="nav-item add" onClick={() => openCreate('project')}>
            + New project
          </button>
        </Show>
      </nav>
      <div class="side-foot">
        <NavItem href="/budget" active={page() === 'budget'}>
          Budget
        </NavItem>
        <Show when={can('project:manage') || (me()?.special_roles?.length || 0) > 0}>
          <NavItem href="/admin" active={page() === 'admin'}>
            Access
          </NavItem>
        </Show>
        <div class="me">
          <div>
            <div class="me-name">{me()?.principal?.display_name}</div>
            <div class="muted small">
              {me()?.role?.name}
              <Show when={(me()?.special_roles?.length || 0) > 0}> + {me()?.special_roles?.join(', ')}</Show>
              <Show when={me()?.discord_enabled}> · Discord on</Show>
            </div>
          </div>
          <button class="link small" onClick={() => void logout()}>
            Sign out
          </button>
        </div>
      </div>
    </aside>
  );
}

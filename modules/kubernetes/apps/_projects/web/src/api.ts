export type TrustTier = 'operator' | 'internal' | 'foreign';
export type TicketStatus =
  | 'triage'
  | 'backlog'
  | 'ready'
  | 'in_progress'
  | 'in_review'
  | 'blocked'
  | 'done'
  | 'wontfix';

export const BOARD_COLUMNS: { id: TicketStatus; label: string }[] = [
  { id: 'triage', label: 'Triage' },
  { id: 'backlog', label: 'Backlog' },
  { id: 'ready', label: 'Ready' },
  { id: 'in_progress', label: 'In Progress' },
  { id: 'in_review', label: 'In Review' },
  { id: 'blocked', label: 'Blocked' },
  { id: 'done', label: 'Done' },
];

export interface Principal {
  id: string;
  kind: 'human' | 'workload';
  issuer: string;
  subject: string;
  azp?: string;
  discord_actor_id?: string;
  display_name: string;
  trust_tier: TrustTier;
  created_at: string;
}

export interface VirtualRole {
  name: string;
  description: string;
  capabilities: string[];
  require_swarm_eligible: boolean;
  require_pr_for_review: boolean;
  max_ttl_seconds: number;
}

export interface RoleBinding {
  id: string;
  principal_id: string;
  role_name: string;
  project_id?: string;
}

export interface MeResponse {
  authenticated: boolean;
  discord_enabled: boolean;
  default_orchestrator_backend?: string;
  default_orchestrator_prompt?: string;
  principal?: Principal;
  role?: VirtualRole;
  csrf?: string;
}

export interface Project {
  id: string;
  slug: string;
  key_prefix: string;
  name: string;
  description: string;
  auto_create_channel: boolean;
  orchestrator_backend: string;
  orchestrator_prompt: string;
  repo_url: string;
  base_branch: string;
  discord_channel_id?: string;
  archived_at?: string;
}

export interface Epic {
  id: string;
  project_id: string;
  slug: string;
  title: string;
  description: string;
  status: 'open' | 'closed';
  discord_channel_id?: string;
}

export interface TicketLease {
  ticket_id: string;
  holder_label: string;
  expires_at: string;
}

export interface Ticket {
  id: string;
  project_id: string;
  project_slug: string;
  epic_id?: string;
  number: number;
  key: string;
  title: string;
  body_md: string;
  status: TicketStatus;
  priority: 'low' | 'medium' | 'high' | 'urgent';
  labels: string[];
  assignee_role?: string;
  pr_url?: string;
  source_trust: TrustTier;
  created_at: string;
  updated_at: string;
  lease?: TicketLease;
  active_run_count: number;
  discord_channel_id?: string;
}

export interface TicketEvent {
  id: string;
  actor_display?: string;
  assumed_role?: string;
  kind: string;
  payload: Record<string, unknown>;
  created_at: string;
}

export interface ChannelMessage {
  id: string;
  source: string;
  assumed_role?: string;
  author_display: string;
  trust_tier: TrustTier;
  content: string;
  created_at: string;
}

export interface AgentRun {
  id: string;
  project_slug: string;
  ticket_key?: string;
  assumed_role: string;
  backend: string;
  prompt: string;
  hc_addr?: string;
  hc_name?: string;
  status: string;
  model_note?: string;
  turn_count: number;
  last_error?: string;
  outcome?: string;
  outcome_summary?: string;
  nudge_count: number;
  created_at: string;
  finished_at?: string;
}

export interface Schedule {
  id: string;
  project_slug: string;
  name: string;
  cron_expr: string;
  nth_weekday?: { weekday: number; nth: number };
  timezone: string;
  assumed_role: string;
  backend: string;
  prompt_template: string;
  overlap_policy: string;
  enabled: boolean;
  last_run_at?: string;
  next_run_at?: string;
}

export interface ModelAvailability {
  id: string;
  label: string;
  tier: number;
  tier_name: string;
  backend: string;
  quota?: string;
  max_concurrent?: number;
  available: boolean;
  quota_known: boolean;
  why?: string;
  active_runs: number;
}

export interface QuotaWindow {
  name: string;
  used_pct: number;
  resets_at?: string;
  limited?: boolean;
  elapsed_pct?: number;
}

export interface Capacity {
  generated_at: string;
  models: ModelAvailability[];
  providers: { provider: string; windows: QuotaWindow[]; budget_ok: boolean; known: boolean; why?: string; error?: string; age_minutes: number }[];
  active_runs_by_lane: Record<string, number>;
  queued_runs: number;
  policy: { orchestrator: string; trivial_max_tier: number; reviewer_min_tier: number };
  unprobed_providers?: string[];
}

let csrfToken = '';
export function setCSRF(token: string) {
  csrfToken = token;
}

async function req<T>(path: string, init?: RequestInit): Promise<T> {
  const headers = new Headers(init?.headers || {});
  if (init?.method && init.method !== 'GET') {
    headers.set('Content-Type', 'application/json');
    if (csrfToken) {
      headers.set('X-CSRF-Token', csrfToken);
    }
  }
  const res = await fetch(path, { ...init, headers });
  if (!res.ok) {
    let msg = `HTTP ${res.status}`;
    try {
      const data = await res.json();
      if (data?.error) msg = data.error;
    } catch {
      // ignore non-json error
    }
    throw new Error(msg);
  }
  return res.json();
}

export const api = {
  me: () => req<MeResponse>('/api/v1/me'),
  logout: () => req('/auth/logout', { method: 'POST' }),
  listProjects: () => req<Project[]>('/api/v1/projects'),
  createProject: (body: { slug: string; key_prefix: string; name: string; description: string; auto_create_channel: boolean; orchestrator_backend?: string; orchestrator_prompt?: string }) =>
    req<Project>('/api/v1/projects', { method: 'POST', body: JSON.stringify(body) }),
  updateProject: (slug: string, body: { name?: string; description?: string; orchestrator_backend?: string; orchestrator_prompt?: string; repo_url?: string; base_branch?: string }) =>
    req<Project>(`/api/v1/projects/${slug}`, { method: 'PATCH', body: JSON.stringify(body) }),
  archiveProject: (slug: string) => req<Project>(`/api/v1/projects/${slug}/archive`, { method: 'POST' }),
  createProjectChannel: (slug: string) => req(`/api/v1/projects/${slug}/channel`, { method: 'POST' }),
  listEpics: (slug: string) => req<Epic[]>(`/api/v1/projects/${slug}/epics`),
  createEpic: (slug: string, body: { slug: string; title: string; description: string; create_channel: boolean }) =>
    req<Epic>(`/api/v1/projects/${slug}/epics`, { method: 'POST', body: JSON.stringify(body) }),
  closeEpic: (id: string) => req<Epic>(`/api/v1/epics/${id}/close`, { method: 'POST' }),
  createEpicChannel: (id: string) => req(`/api/v1/epics/${id}/channel`, { method: 'POST' }),
  listTickets: (slug: string) => req<Ticket[]>(`/api/v1/projects/${slug}/tickets?include_closed=1`),
  createTicket: (slug: string, body: Record<string, unknown>) =>
    req<Ticket>(`/api/v1/projects/${slug}/tickets`, { method: 'POST', body: JSON.stringify(body) }),
  getTicket: (key: string) => req<{ ticket: Ticket; events: TicketEvent[]; messages: ChannelMessage[] }>(`/api/v1/tickets/${key}`),
  updateTicket: (key: string, body: Record<string, unknown>) =>
    req<Ticket>(`/api/v1/tickets/${key}`, { method: 'PATCH', body: JSON.stringify(body) }),
  transitionTicket: (key: string, to_status: TicketStatus, pr_url = '') =>
    req<Ticket>(`/api/v1/tickets/${key}/transition`, { method: 'POST', body: JSON.stringify({ to_status, pr_url }) }),
  createTicketChannel: (key: string) => req(`/api/v1/tickets/${key}/channel`, { method: 'POST' }),
  listMessages: (owner_type: string, owner_id: string) =>
    req<ChannelMessage[]>(`/api/v1/messages?owner_type=${encodeURIComponent(owner_type)}&owner_id=${encodeURIComponent(owner_id)}`),
  postMessage: (owner_type: string, owner_id: string, content: string) =>
    req<ChannelMessage>('/api/v1/messages', { method: 'POST', body: JSON.stringify({ owner_type, owner_id, content }) }),
  capacity: () => req<Capacity>('/api/v1/capacity'),
  listRuns: (project?: string) => req<AgentRun[]>(`/api/v1/runs${project ? `?project=${encodeURIComponent(project)}` : ''}`),
  createRun: (body: { project: string; ticket_key?: string; assumed_role: string; backend: string; prompt: string; tier_min?: number; trivial?: boolean }) =>
    req<AgentRun>('/api/v1/runs', { method: 'POST', body: JSON.stringify(body) }),
  orchestrate: (slug: string, backend?: string, prompt?: string) =>
    req<AgentRun>(`/api/v1/projects/${slug}/orchestrate`, {
      method: 'POST',
      body: JSON.stringify({ ...(backend ? { backend } : {}), ...(prompt ? { prompt } : {}) }),
    }),
  listSchedules: (project?: string) => req<Schedule[]>(`/api/v1/schedules${project ? `?project=${encodeURIComponent(project)}` : ''}`),
  createSchedule: (body: Record<string, unknown>) =>
    req<Schedule>('/api/v1/schedules', { method: 'POST', body: JSON.stringify(body) }),
  updateSchedule: (id: string, body: Record<string, unknown>) =>
    req<Schedule>(`/api/v1/schedules/${id}`, { method: 'PATCH', body: JSON.stringify(body) }),
  deleteSchedule: (id: string) => req(`/api/v1/schedules/${id}`, { method: 'DELETE' }),
  toggleSchedule: (id: string) => req<{ enabled: boolean }>(`/api/v1/schedules/${id}/toggle`, { method: 'POST' }),
  runScheduleNow: (id: string) => req<AgentRun>(`/api/v1/schedules/${id}/run-now`, { method: 'POST' }),
  getRBAC: () => req<{ principals: Principal[]; roles: VirtualRole[]; bindings: RoleBinding[] }>('/api/v1/admin/rbac'),
  createPrincipal: (body: Record<string, unknown>) =>
    req<Principal>('/api/v1/admin/principals', { method: 'POST', body: JSON.stringify(body) }),
  createBinding: (body: Record<string, unknown>) =>
    req('/api/v1/admin/bindings', { method: 'POST', body: JSON.stringify(body) }),
};

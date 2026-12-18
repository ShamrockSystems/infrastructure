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

export const STATUSES: { id: TicketStatus; label: string; hint: string }[] = [
  { id: 'triage', label: 'Triage', hint: 'New: the orchestrator sharpens it or asks you about it' },
  { id: 'backlog', label: 'Backlog', hint: 'Accepted, not for now' },
  { id: 'ready', label: 'Ready', hint: 'Clear enough for an agent to pick up' },
  { id: 'in_progress', label: 'In Progress', hint: 'Someone is on it' },
  { id: 'in_review', label: 'In Review', hint: 'A PR is waiting for review' },
  { id: 'blocked', label: 'Blocked', hint: 'Waiting on something outside the ticket' },
  { id: 'done', label: 'Done', hint: 'Merged or otherwise finished' },
  { id: 'wontfix', label: "Won't fix", hint: 'Closed without doing it' },
];

export const statusLabel = (s: string) => STATUSES.find((x) => x.id === s)?.label || s;

export type Priority = 'low' | 'medium' | 'high' | 'urgent';
export const PRIORITIES: Priority[] = ['urgent', 'high', 'medium', 'low'];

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
  special: boolean;
  require_swarm_eligible: boolean;
  require_pr_for_review: boolean;
  max_ttl_seconds: number;
}

export interface RoleBinding {
  id: string;
  principal_id: string;
  role_name: string;
  project_id?: string;
  created_at?: string;
}

export interface MeResponse {
  authenticated: boolean;
  discord_enabled: boolean;
  default_orchestrator_backend?: string;
  default_orchestrator_prompt?: string;
  principal?: Principal;
  role?: VirtualRole;
  capabilities?: string[];
  special_roles?: string[];
  csrf?: string;
}

export interface Project {
  id: string;
  slug: string;
  key_prefix: string;
  name: string;
  description: string;
  orchestrator_backend: string;
  orchestrator_prompt: string;
  orchestration_mode: 'scheduled' | 'reactive';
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
  priority: Priority;
  labels: string[];
  assignee_role?: string;
  pr_url?: string;
  source_trust: TrustTier;
  created_at: string;
  updated_at: string;
  closed_at?: string;
  lease?: TicketLease;
  active_run_count: number;
  discord_thread_id?: string;
  discord_url?: string;
}

export interface TicketEvent {
  id: string;
  actor_display?: string;
  assumed_role?: string;
  kind: string;
  payload: Record<string, any>;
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

export type RunActivityConfidence = 'transcript' | 'status' | 'screen';
export type RunActivityState = 'working' | 'idle' | 'done' | 'blocked' | 'error' | 'exited';
export type RunActivityBlockedKind = 'permission' | 'question' | 'auth';
export type RunActivityCurrentKind = 'tool' | 'responding' | 'compacting' | 'waiting_children' | 'idle' | 'blocked';
export type RunActivityChildKind = 'hc' | 'subagent' | 'background' | 'job';
export type RunActivityRecentKind = 'tool' | 'text' | 'error' | 'compaction' | 'nudge' | 'steer';

export interface RunActivitySource {
  cli: string;
  version?: string;
  session_id?: string;
  confidence: RunActivityConfidence;
}

export interface RunActivityCurrent {
  kind: RunActivityCurrentKind;
  tool?: string;
  summary?: string;
  started_at?: string;
}

export interface RunActivityCounters {
  tool_calls: number;
  tool_errors: number;
  assistant_messages: number;
  input_tokens: number;
  output_tokens: number;
  cache_read_tokens: number;
  context_pct: number;
  context_tokens?: number;
  cost_usd: number;
}

export interface RunActivityChild {
  kind: RunActivityChildKind;
  id: string;
  name?: string;
  agent?: string;
  state?: string;
  summary?: string;
  started_at?: string;
}

export interface RunActivityRecent {
  at: string;
  kind: RunActivityRecentKind;
  tool?: string;
  summary?: string;
  ok: boolean;
  ms?: number;
}

// model.RunActivity v1: the runner's snapshot of what a run's agent is doing.
export interface RunActivity {
  v: 1;
  observed_at: string;
  source: RunActivitySource;
  state: RunActivityState;
  state_since?: string;
  status_msg?: string;
  blocked_kind?: RunActivityBlockedKind;
  turn: number;
  model?: string;
  thinking?: string;
  current: RunActivityCurrent;
  counters: RunActivityCounters;
  children: RunActivityChild[];
  recent: RunActivityRecent[];
  last_text?: string;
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
  status: RunStatus;
  model_note?: string;
  turn_count: number;
  last_error?: string;
  outcome?: string;
  outcome_summary?: string;
  nudge_count: number;
  created_at: string;
  started_at?: string;
  finished_at?: string;
  reported_at?: string;
  runner_seen_at?: string;
  last_mcp_at?: string;
  parent_run_id?: string;
  schedule_id?: string;
  ticket_pr_url?: string;
  agenda?: string;
  activity?: RunActivity;
  activity_line?: string;
  children_active?: number;
  activity_at?: string;
}

export type RunStatus = 'queued' | 'booting' | 'working' | 'idle' | 'blocked' | 'waiting' | 'waking' | 'finished' | 'lost' | 'failed' | 'abandoned';
export const ACTIVE_RUN_STATUSES: RunStatus[] = ['queued', 'booting', 'working', 'idle', 'blocked', 'waiting', 'waking'];
export const isActiveRun = (r: AgentRun) => ACTIVE_RUN_STATUSES.includes(r.status);

export interface SteeringMessage {
  id: string;
  run_id: string;
  mode: 'queue' | 'interrupt' | 'immediate';
  message: string;
  status: 'pending' | 'delivered' | 'failed';
  error?: string;
  created_at: string;
  delivered_at?: string;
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

export interface CatalogPolicy {
  orchestrator: string;
  reviewer_min_tier: number;
  trivial_max_tier: number;
  reserve_5h_pct: number;
  pace_slack_pct: number;
}

export interface CatalogModel {
  id: string;
  label: string;
  tier: number;
  backend: string;
  quota?: string;
  max_concurrent?: number;
  notes?: string;
}

export interface PolicyOverride {
  reserve_5h_pct?: number | null;
  pace_slack_pct?: number | null;
  reviewer_min_tier?: number | null;
  trivial_max_tier?: number | null;
  orchestrator?: string | null;
  updated_by?: string;
  updated_at?: string;
}

export interface ModelOverride {
  tier?: number | null;
  max_concurrent?: number | null;
  updated_by?: string;
  updated_at?: string;
}

export interface CatalogOverrides {
  policy: PolicyOverride;
  models?: Record<string, ModelOverride>;
}

export interface CatalogResponse {
  defaults: { policy: CatalogPolicy; models: CatalogModel[] };
  overrides: CatalogOverrides;
  effective: { policy: CatalogPolicy; models: CatalogModel[] };
  tiers: Record<string, string>;
  warnings: string[];
  can_edit: boolean;
}

export interface Capacity {
  generated_at: string;
  models: ModelAvailability[];
  providers: { provider: string; windows: QuotaWindow[]; budget_ok: boolean; known: boolean; why?: string; error?: string; age_minutes: number }[];
  active_runs_by_lane: Record<string, number>;
  queued_runs: number;
  policy: CatalogPolicy;
  overrides?: CatalogOverrides;
  warnings?: string[];
  tiers?: Record<string, string>;
  unprobed_providers?: string[];
}

let csrfToken = '';
let onUnauthorized: (() => void) | null = null;
// Called when a request finds the session gone (expired, logged out
// elsewhere), so the app can show the sign-in screen.
export function setUnauthorizedHandler(fn: () => void) {
  onUnauthorized = fn;
}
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
  if (res.status === 401 && onUnauthorized) onUnauthorized();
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
  createProject: (body: { slug: string; key_prefix: string; name: string; description: string; orchestrator_backend?: string; orchestrator_prompt?: string; orchestration_mode?: 'scheduled' | 'reactive' }) =>
    req<Project>('/api/v1/projects', { method: 'POST', body: JSON.stringify(body) }),
  updateProject: (slug: string, body: { name?: string; description?: string; orchestrator_backend?: string; orchestrator_prompt?: string; orchestration_mode?: 'scheduled' | 'reactive'; repo_url?: string; base_branch?: string }) =>
    req<Project>(`/api/v1/projects/${slug}`, { method: 'PATCH', body: JSON.stringify(body) }),
  archiveProject: (slug: string) => req<Project>(`/api/v1/projects/${slug}/archive`, { method: 'POST' }),
  createProjectChannel: (slug: string) => req(`/api/v1/projects/${slug}/channel`, { method: 'POST' }),
  listEpics: (slug: string) => req<Epic[]>(`/api/v1/projects/${slug}/epics`),
  createEpic: (slug: string, body: { slug: string; title: string; description: string }) =>
    req<Epic>(`/api/v1/projects/${slug}/epics`, { method: 'POST', body: JSON.stringify(body) }),
  closeEpic: (id: string) => req<Epic>(`/api/v1/epics/${id}/close`, { method: 'POST' }),
  listTickets: (slug: string) => req<Ticket[]>(`/api/v1/projects/${slug}/tickets?include_closed=1`),
  ticketBrief: (key: string, role: string) => req<{ prompt: string }>(`/api/v1/tickets/${key}/brief?role=${encodeURIComponent(role)}`),
  createTicket: (slug: string, body: Record<string, unknown>) =>
    req<Ticket>(`/api/v1/projects/${slug}/tickets`, { method: 'POST', body: JSON.stringify(body) }),
  getTicket: (key: string) => req<{ ticket: Ticket; events: TicketEvent[]; messages: ChannelMessage[] }>(`/api/v1/tickets/${key}`),
  updateTicket: (key: string, body: Record<string, unknown>) =>
    req<Ticket>(`/api/v1/tickets/${key}`, { method: 'PATCH', body: JSON.stringify(body) }),
  transitionTicket: (key: string, to_status: TicketStatus, pr_url = '') =>
    req<Ticket>(`/api/v1/tickets/${key}/transition`, { method: 'POST', body: JSON.stringify({ to_status, pr_url }) }),
  listMessages: (owner_type: string, owner_id: string) =>
    req<ChannelMessage[]>(`/api/v1/messages?owner_type=${encodeURIComponent(owner_type)}&owner_id=${encodeURIComponent(owner_id)}`),
  postMessage: (owner_type: string, owner_id: string, content: string) =>
    req<ChannelMessage>('/api/v1/messages', { method: 'POST', body: JSON.stringify({ owner_type, owner_id, content }) }),
  capacity: () => req<Capacity>('/api/v1/capacity'),
  catalog: () => req<CatalogResponse>('/api/v1/catalog'),
  putCatalogOverrides: (body: CatalogOverrides) =>
    req<CatalogResponse>('/api/v1/catalog/overrides', { method: 'PUT', body: JSON.stringify(body) }),
  resetCatalogOverrides: () => req<CatalogResponse>('/api/v1/catalog/overrides', { method: 'DELETE' }),
  listRuns: (f: { project?: string; ticket?: string; parent?: string; active?: boolean; limit?: number } = {}) => {
    const q = new URLSearchParams();
    if (f.project) q.set('project', f.project);
    if (f.ticket) q.set('ticket', f.ticket);
    if (f.parent) q.set('parent', f.parent);
    if (f.active) q.set('active', '1');
    if (f.limit) q.set('limit', String(f.limit));
    return req<AgentRun[]>(`/api/v1/runs?${q}`);
  },
  getRun: (id: string) => req<{ run: AgentRun; steering: SteeringMessage[]; children: AgentRun[] }>(`/api/v1/runs/${id}`),
  stopRun: (id: string, kill: boolean) =>
    req<{ action: string }>(`/api/v1/runs/${id}/stop`, { method: 'POST', body: JSON.stringify({ kill }) }),
  steerRun: (id: string, message: string, mode: SteeringMessage['mode']) =>
    req<SteeringMessage>(`/api/v1/runs/${id}/steer`, { method: 'POST', body: JSON.stringify({ message, mode }) }),
  createRun: (body: { project: string; ticket_key?: string; assumed_role: string; backend: string; prompt?: string; tier_min?: number; trivial?: boolean }) =>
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
  schedulePreview: (cron: string, tz: string, nth?: { nth: number; weekday: number } | null) => {
    const q = new URLSearchParams({ cron, tz });
    if (nth) q.set('nth', `${nth.nth}:${nth.weekday}`);
    return req<{ next: string[]; error?: string }>(`/api/v1/schedules/preview?${q}`);
  },
  getRBAC: () => req<{ principals: Principal[]; roles: VirtualRole[]; bindings: RoleBinding[] }>('/api/v1/admin/rbac'),
  createPrincipal: (body: Record<string, unknown>) =>
    req<Principal>('/api/v1/admin/principals', { method: 'POST', body: JSON.stringify(body) }),
  createBinding: (body: { principal_id: string; role_name: string; project_id?: string | null }) =>
    req('/api/v1/admin/bindings', { method: 'POST', body: JSON.stringify(body) }),
  deleteBinding: (id: string) => req<RoleBinding>(`/api/v1/admin/bindings/${id}`, { method: 'DELETE' }),
};

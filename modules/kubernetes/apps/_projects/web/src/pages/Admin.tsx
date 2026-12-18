// Access: who (people, workloads, foreign agents) may act in which roles,
// and what each role can do.
import { For, Show, batch, createMemo, createSignal, onMount } from 'solid-js';
import { Principal, RoleBinding, VirtualRole, api } from '../api';
import { toast } from '../lib/toast';
import { replaceStable } from '../lib/stable';
import { Badge, Button, Dialog, Empty, Field, Segmented, SkeletonList, action, confirmAction } from '../lib/ui';
import { can, me, projects } from '../state';

export function AdminPage() {
  const [principals, setPrincipals] = createSignal<Principal[]>([]);
  const [roles, setRoles] = createSignal<VirtualRole[]>([]);
  const [bindings, setBindings] = createSignal<RoleBinding[]>([]);
  const [loaded, setLoaded] = createSignal(false);
  const [loadError, setLoadError] = createSignal('');
  const [adding, setAdding] = createSignal(false);
  const [binding, setBinding] = createSignal<Principal | null>(null);

  const load = async () => {
    try {
      const d = await api.getRBAC();
      batch(() => {
        setPrincipals((prev) => replaceStable(prev, d.principals || [], (p) => p.id));
        setRoles((prev) => replaceStable(prev, d.roles || [], (r) => r.name));
        setBindings((prev) => replaceStable(prev, d.bindings || [], (b) => b.id));
        setLoadError('');
      });
    } catch (err) {
      setLoadError(err instanceof Error ? err.message : String(err));
    } finally {
      setLoaded(true);
    }
  };
  onMount(() => void load());

  const projectName = (id?: string) => (id ? projects().find((p) => p.id === id)?.slug || 'a project' : 'all projects');
  const bindingsOf = (pid: string) => bindings().filter((b) => b.principal_id === pid);

  const [, unbind] = action(async (b: RoleBinding, p: Principal) => {
    const ok = await confirmAction({
      title: `Remove ${b.role_name} from ${p.display_name}?`,
      body: `They can no longer act as ${b.role_name} in ${projectName(b.project_id)}. Sessions they already hold run until they expire.`,
      confirm: 'Remove',
      danger: true,
    });
    if (!ok) return;
    await api.deleteBinding(b.id);
    toast(`Removed ${b.role_name} from ${p.display_name}`);
    await load();
  });

  const manage = () => can('project:manage');
  const canGrant = (r: VirtualRole) => (r.special ? r.capabilities.length > 0 && r.capabilities.every((c) => can(c)) : manage());
  const canManageBinding = (b: RoleBinding) => {
    const r = roles().find((x) => x.name === b.role_name);
    return Boolean(r && canGrant(r));
  };
  const canBindSome = () => roles().some((r) => r.special && canGrant(r));

  return (
    <div class="page">
      <div class="toolbar">
        <h1 class="page-title">Access</h1>
        <Show when={manage()}>
          <Button variant="primary" onClick={() => setAdding(true)}>
            Add principal
          </Button>
        </Show>
      </div>
      <p class="muted">
        A principal is a person (Keycloak login), a workload (an agent with a Keycloak token, like herdr) or a foreign agent swarm. It acts in the roles bound
        to it; a role's capabilities decide what it may do. Foreign principals only touch tickets labelled swarm-eligible.
      </p>
      <Show when={loaded()} fallback={<SkeletonList rows={5} label="Loading access" />}>
        <Show when={!loadError()} fallback={<Empty title="Couldn't load access">{loadError()}</Empty>}>
          <section class="card-section">
            <h2>Principals</h2>
            <div class="table-wrap">
              <table class="table">
                <thead>
                  <tr>
                    <th>Name</th>
                    <th>Identity</th>
                    <th>Roles</th>
                  </tr>
                </thead>
                <tbody>
                  <For each={principals()} fallback={<tr><td colSpan={3}><Empty title="No principals" /></td></tr>}>
                    {(p) => (
                      <tr>
                        <td>
                          <strong>{p.display_name}</strong>
                          <Show when={p.id === me()?.principal?.id}>
                            <Badge tone="info">you</Badge>
                          </Show>
                          <div class="row">
                            <Badge tone="muted">{p.kind}</Badge>
                            <Badge tone={p.trust_tier === 'foreign' ? 'bad' : p.trust_tier === 'operator' ? 'accent' : 'ok'}>{p.trust_tier}</Badge>
                          </div>
                        </td>
                        <td class="small">
                          <div class="mono">{p.issuer}</div>
                          <div class="muted">
                            subject <span class="mono">{p.subject}</span>
                            {p.azp ? (
                              <>
                                {' '}
                                · client <span class="mono">{p.azp}</span>
                              </>
                            ) : (
                              ''
                            )}
                          </div>
                          <Show when={p.discord_actor_id}>
                            <div class="muted">
                              Discord <span class="mono">{p.discord_actor_id}</span>
                            </div>
                          </Show>
                        </td>
                        <td>
                          <div class="row">
                            <For each={bindingsOf(p.id)}>
                              {(b) => (
                                <span class="chip" title={`in ${projectName(b.project_id)}`}>
                                  {b.role_name}
                                  <Show when={b.project_id}>
                                    <span class="muted"> · {projectName(b.project_id)}</span>
                                  </Show>
                                  <Show when={canManageBinding(b)}>
                                    <button aria-label={`Remove ${b.role_name}`} onClick={() => void unbind(b, p)}>
                                      ×
                                    </button>
                                  </Show>
                                </span>
                              )}
                            </For>
                            <Show when={manage() || canBindSome()}>
                              <Button size="sm" variant="ghost" onClick={() => setBinding(p)}>
                                + role
                              </Button>
                            </Show>
                          </div>
                        </td>
                      </tr>
                    )}
                  </For>
                </tbody>
              </table>
            </div>
          </section>

          <section class="card-section">
            <h2>Roles</h2>
            <div class="roles">
              <For each={roles()}>
                {(r) => (
                  <details class="role-card">
                    <summary>
                      <strong>{r.name}</strong>
                      <Show when={r.special}>
                        {' '}
                        <Badge tone="accent" title="Additive: never a session's role, cannot be assumed, binds globally">
                          special
                        </Badge>
                      </Show>{' '}
                      <span class="muted">{r.description}</span>
                    </summary>
                    <div class="row">
                      <For each={r.capabilities}>{(c) => <span class="tag mono">{c}</span>}</For>
                    </div>
                    <p class="muted small">
                      {r.special ? 'Additive: bound globally only, never a session\'s role, never assumable. ' : ''}
                      {r.require_swarm_eligible ? 'Only swarm-eligible tickets. ' : ''}
                      {r.require_pr_for_review ? 'Needs a PR to move a ticket to review. ' : ''}
                      <Show when={!r.special}>Sessions last up to {Math.round(r.max_ttl_seconds / 60)} minutes.</Show>
                    </p>
                  </details>
                )}
              </For>
            </div>
          </section>
        </Show>
      </Show>

      <Show when={adding()}>
        <AddPrincipal onClose={() => setAdding(false)} onDone={() => (setAdding(false), void load())} />
      </Show>
      <Show when={binding()} keyed>
        {(p) => <BindRole principal={p} roles={roles()} existing={bindingsOf(p.id)} onClose={() => setBinding(null)} onDone={() => (setBinding(null), void load())} />}
      </Show>
    </div>
  );
}

function AddPrincipal(props: { onClose: () => void; onDone: () => void }) {
  const [kind, setKind] = createSignal<'workload' | 'human'>('workload');
  const [name, setName] = createSignal('');
  const [issuer, setIssuer] = createSignal('https://id.shamrock.systems/realms/shamrock');
  const [subject, setSubject] = createSignal('');
  const [azp, setAzp] = createSignal('');
  const [discord, setDiscord] = createSignal('');
  const [trust, setTrust] = createSignal<'foreign' | 'internal'>('foreign');

  const [busy, submit] = action(async () => {
    if (!name().trim() || !issuer().trim() || !subject().trim()) throw new Error('Name, issuer and subject are required');
    await api.createPrincipal({
      kind: kind(),
      display_name: name().trim(),
      issuer: issuer().trim(),
      subject: subject().trim(),
      azp: azp().trim(),
      discord_actor_id: discord().trim(),
      trust_tier: trust(),
    });
    toast(`Added ${name().trim()}; bind a role to let it act`);
    props.onDone();
  });

  return (
    <Dialog
      title="Add principal"
      size="md"
      onClose={props.onClose}
      dirty={() => Boolean(name() || subject())}
      footer={
        <>
          <Button onClick={props.onClose}>Cancel</Button>
          <Button variant="primary" busy={busy()} onClick={() => void submit()}>
            Add
          </Button>
        </>
      }
    >
      <form
        class="stack"
        onSubmit={(e) => {
          e.preventDefault();
          void submit();
        }}
      >
        <Field group label="Kind">
          <Segmented
            value={kind()}
            onChange={setKind}
            options={[
              { value: 'workload', label: 'Workload or agent swarm' },
              { value: 'human', label: 'Person' },
            ]}
          />
        </Field>
        <Field label="Display name">
          <input value={name()} onInput={(e) => setName(e.currentTarget.value)} placeholder={kind() === 'human' ? 'Alex' : 'Partner swarm A'} autofocus />
        </Field>
        <Field label="OIDC issuer" hint="Who signs its tokens">
          <input class="mono" value={issuer()} onInput={(e) => setIssuer(e.currentTarget.value)} />
        </Field>
        <div class="grid-2">
          <Field label="Subject (sub)" hint={kind() === 'human' ? "The person's Keycloak user id" : "The token's sub claim, e.g. a service account id"}>
            <input class="mono" value={subject()} onInput={(e) => setSubject(e.currentTarget.value)} />
          </Field>
          <Field label="Client (azp), optional" hint="Matches any token issued to this client instead of one subject">
            <input class="mono" value={azp()} onInput={(e) => setAzp(e.currentTarget.value)} />
          </Field>
        </div>
        <div class="grid-2">
          <Field label="Discord user or bot id, optional" hint="So its Discord messages count as it">
            <input class="mono" value={discord()} onInput={(e) => setDiscord(e.currentTarget.value)} />
          </Field>
          <Field group label="Trust">
            <Segmented
              value={trust()}
              onChange={setTrust}
              options={[
                { value: 'foreign', label: 'Foreign', title: 'Outside agents: only swarm-eligible tickets, marked in every thread' },
                { value: 'internal', label: 'Internal', title: 'Your own agents and people' },
              ]}
            />
          </Field>
        </div>
      </form>
    </Dialog>
  );
}

function BindRole(props: { principal: Principal; roles: VirtualRole[]; existing: RoleBinding[]; onClose: () => void; onDone: () => void }) {
  const canGrant = (r: VirtualRole) => (r.special ? r.capabilities.length > 0 && r.capabilities.every((c) => can(c)) : can('project:manage'));
  const available = createMemo(() => props.roles.filter((r) => canGrant(r) && !props.existing.some((b) => b.role_name === r.name && !b.project_id)));
  const [role, setRole] = createSignal(available()[0]?.name || '');
  const [project, setProject] = createSignal('');
  const desc = () => props.roles.find((r) => r.name === role());
  const [busy, submit] = action(async () => {
    if (!role()) throw new Error('Pick a role');
    await api.createBinding({ principal_id: props.principal.id, role_name: role(), project_id: desc()?.special ? null : project() || null });
    toast(`${props.principal.display_name} can now act as ${role()}`);
    props.onDone();
  });
  return (
    <Dialog
      title={`Give ${props.principal.display_name} a role`}
      size="sm"
      onClose={props.onClose}
      footer={
        <>
          <Button onClick={props.onClose}>Cancel</Button>
          <Button variant="primary" busy={busy()} onClick={() => void submit()}>
            Bind role
          </Button>
        </>
      }
    >
      <div class="stack">
        <Field label="Role" hint={desc()?.description}>
          <select value={role()} onChange={(e) => setRole(e.currentTarget.value)} autofocus>
            <For each={available()}>{(r) => <option value={r.name}>{r.name}{r.special ? ' (special)' : ''}</option>}</For>
          </select>
        </Field>
        <Show
          when={!desc()?.special}
          fallback={<p class="muted small">Special roles always apply globally; they cannot be scoped to one project.</p>}
        >
          <Field label="In" hint="Limit the role to one project, or allow it everywhere">
            <select value={project()} onChange={(e) => setProject(e.currentTarget.value)}>
              <option value="">All projects</option>
              <For each={projects()}>{(p) => <option value={p.id}>{p.name}</option>}</For>
            </select>
          </Field>
        </Show>
      </div>
    </Dialog>
  );
}

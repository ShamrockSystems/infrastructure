import { For, createEffect, createSignal } from 'solid-js';
import { Principal, RoleBinding, VirtualRole, api } from '../api';

export function AdminPanel(props: { onError: (m: string) => void }) {
  const [principals, setPrincipals] = createSignal<Principal[]>([]);
  const [roles, setRoles] = createSignal<VirtualRole[]>([]);
  const [bindings, setBindings] = createSignal<RoleBinding[]>([]);

  const [displayName, setDisplayName] = createSignal('');
  const [issuer, setIssuer] = createSignal('https://id.shamrock.systems/realms/shamrock');
  const [subject, setSubject] = createSignal('');
  const [azp, setAzp] = createSignal('');
  const [discordID, setDiscordID] = createSignal('');
  const [trustTier, setTrustTier] = createSignal<'internal' | 'foreign'>('foreign');

  const [bindPID, setBindPID] = createSignal('');
  const [bindRole, setBindRole] = createSignal('foreign-contributor');

  async function load() {
    try {
      const data = await api.getRBAC();
      setPrincipals(data.principals || []);
      setRoles(data.roles || []);
      setBindings(data.bindings || []);
    } catch (err: any) {
      props.onError(err.message);
    }
  }

  createEffect(() => {
    load();
  });

  async function addPrincipal(e: Event) {
    e.preventDefault();
    try {
      await api.createPrincipal({
        kind: 'workload',
        issuer: issuer(),
        subject: subject(),
        azp: azp(),
        discord_actor_id: discordID(),
        display_name: displayName(),
        trust_tier: trustTier(),
      });
      setDisplayName('');
      setSubject('');
      setAzp('');
      setDiscordID('');
      await load();
    } catch (err: any) {
      props.onError(err.message);
    }
  }

  async function addBinding(e: Event) {
    e.preventDefault();
    try {
      await api.createBinding({
        principal_id: bindPID(),
        role_name: bindRole(),
      });
      await load();
    } catch (err: any) {
      props.onError(err.message);
    }
  }

  return (
    <div style={{ display: 'flex', 'flex-direction': 'column', gap: '16px' }}>
      <div class="panel">
        <h3 style={{ margin: '0 0 10px' }}>Virtual Assumed Roles (Write Capabilities)</h3>
        <table class="table">
          <thead>
            <tr>
              <th>Role</th>
              <th>Description</th>
              <th>Capabilities</th>
            </tr>
          </thead>
          <tbody>
            <For each={roles()}>
              {(r) => (
                <tr>
                  <td><strong>{r.name}</strong></td>
                  <td>{r.description}</td>
                  <td><For each={r.capabilities}>{(c) => <span class="pill" style={{ margin: '2px' }}>{c}</span>}</For></td>
                </tr>
              )}
            </For>
          </tbody>
        </table>
      </div>

      <div class="panel">
        <h3 style={{ margin: '0 0 10px' }}>Registered Principals & Role Bindings</h3>
        <table class="table">
          <thead>
            <tr>
              <th>Display</th>
              <th>Trust</th>
              <th>Issuer / Subject / azp</th>
              <th>Discord ID</th>
              <th>Allowed Roles</th>
            </tr>
          </thead>
          <tbody>
            <For each={principals()}>
              {(p) => {
                const rolesFor = () => bindings().filter((b) => b.principal_id === p.id).map((b) => b.role_name);
                return (
                  <tr>
                    <td><strong>{p.display_name}</strong></td>
                    <td><span class={`pill ${p.trust_tier === 'foreign' ? 'foreign' : 'ok'}`}>{p.trust_tier}</span></td>
                    <td style={{ 'font-size': '12px' }}><code>{p.issuer}</code><br />sub={p.subject} {p.azp ? `azp=${p.azp}` : ''}</td>
                    <td class="card-key">{p.discord_actor_id || '-'}</td>
                    <td><For each={rolesFor()}>{(rn) => <span class="pill ok">{rn}</span>}</For></td>
                  </tr>
                );
              }}
            </For>
          </tbody>
        </table>
      </div>

      <div class="grid-2">
        <form class="panel" onSubmit={addPrincipal} style={{ display: 'flex', 'flex-direction': 'column', gap: '8px' }}>
          <h4 style={{ margin: 0 }}>Register Workload / Foreign Swarm Principal</h4>
          <input placeholder="Display Name (e.g. Partner Swarm A)" value={displayName()} onInput={(e) => setDisplayName(e.currentTarget.value)} required />
          <input placeholder="OIDC Issuer" value={issuer()} onInput={(e) => setIssuer(e.currentTarget.value)} required />
          <input placeholder="Subject or azp tag" value={subject()} onInput={(e) => setSubject(e.currentTarget.value)} required />
          <div class="row">
            <input placeholder="azp (optional)" value={azp()} onInput={(e) => setAzp(e.currentTarget.value)} />
            <input placeholder="Discord Bot/User ID (optional)" value={discordID()} onInput={(e) => setDiscordID(e.currentTarget.value)} />
            <select value={trustTier()} onChange={(e) => setTrustTier(e.currentTarget.value as 'internal' | 'foreign')}>
              <option value="foreign">foreign</option>
              <option value="internal">internal</option>
            </select>
          </div>
          <button type="submit" class="btn primary">Create Principal</button>
        </form>

        <form class="panel" onSubmit={addBinding} style={{ display: 'flex', 'flex-direction': 'column', gap: '8px' }}>
          <h4 style={{ margin: 0 }}>Bind Virtual Role to Principal</h4>
          <select value={bindPID()} onChange={(e) => setBindPID(e.currentTarget.value)} required>
            <option value="">Select principal...</option>
            <For each={principals()}>{(p) => <option value={p.id}>{p.display_name} ({p.trust_tier})</option>}</For>
          </select>
          <select value={bindRole()} onChange={(e) => setBindRole(e.currentTarget.value)}>
            <For each={roles()}>{(r) => <option value={r.name}>{r.name}</option>}</For>
          </select>
          <button type="submit" class="btn primary">Bind Role</button>
        </form>
      </div>
    </div>
  );
}

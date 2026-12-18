// Model budget: the Nix catalog defaults beside the live overrides the
// dispatcher lays over them on every call. Policy knobs and each model's
// tier, max_concurrent and enabled state are editable with budget:manage;
// quota, label and backend stay Nix-only. Saving writes the whole override
// document and refreshes capacity, because the next dispatch, capacity
// check and runner claim see it immediately. A disabled model stays listed
// but automatic selection skips it and explicit requests are refused.
import { For, Show, createMemo, createSignal, onMount } from 'solid-js';
import { CatalogModel, CatalogOverrides, CatalogResponse, ModelOverride, PolicyOverride, api } from '../api';
import { fullDate } from '../lib/format';
import { A } from '../lib/router';
import { toast, toastError } from '../lib/toast';
import { Ago, Badge, Button, SkeletonList, action, confirmAction } from '../lib/ui';
import { refreshCapacity } from '../models';

interface Field<T> {
  value: T;
  overridden: boolean;
}

interface PolicyDraft {
  reserve_5h_pct: Field<string>;
  pace_slack_pct: Field<string>;
  reviewer_min_tier: Field<number>;
  trivial_max_tier: Field<number>;
  orchestrator: Field<string>;
}

interface ModelDraft {
  tier: Field<number>;
  max_concurrent: Field<string>;
  disabled: Field<boolean>;
}

interface Draft {
  policy: PolicyDraft;
  models: Record<string, ModelDraft>;
}

const parseNum = (s: string): number | null => {
  if (s.trim() === '') return null;
  const n = Number(s);
  return Number.isFinite(n) ? n : null;
};

function emptyDraft(): Draft {
  return {
    policy: {
      reserve_5h_pct: { value: '', overridden: false },
      pace_slack_pct: { value: '', overridden: false },
      reviewer_min_tier: { value: 1, overridden: false },
      trivial_max_tier: { value: 1, overridden: false },
      orchestrator: { value: '', overridden: false },
    },
    models: {},
  };
}

// draftFrom seeds the editable values from the effective catalog and marks
// which fields the saved override document sets. Orphaned model overrides
// (no longer in Nix) are left out, so a later save drops them.
function draftFrom(c: CatalogResponse): Draft {
  const dp = c.defaults.policy;
  const op = c.overrides?.policy || {};
  const models: Record<string, ModelDraft> = {};
  for (const m of c.defaults.models) {
    const om = c.overrides?.models?.[m.id];
    models[m.id] = {
      tier: { value: om?.tier ?? m.tier, overridden: om?.tier != null },
      max_concurrent: {
        value: om?.max_concurrent != null ? String(om.max_concurrent) : m.max_concurrent ? String(m.max_concurrent) : '',
        overridden: om?.max_concurrent != null,
      },
      disabled: { value: om?.disabled ?? m.disabled ?? false, overridden: om?.disabled != null },
    };
  }
  return {
    policy: {
      reserve_5h_pct: {
        value: String(op.reserve_5h_pct ?? dp.reserve_5h_pct),
        overridden: op.reserve_5h_pct != null,
      },
      pace_slack_pct: {
        value: String(op.pace_slack_pct ?? dp.pace_slack_pct),
        overridden: op.pace_slack_pct != null,
      },
      reviewer_min_tier: {
        value: op.reviewer_min_tier ?? dp.reviewer_min_tier,
        overridden: op.reviewer_min_tier != null,
      },
      trivial_max_tier: {
        value: op.trivial_max_tier ?? dp.trivial_max_tier,
        overridden: op.trivial_max_tier != null,
      },
      orchestrator: {
        value: op.orchestrator ?? dp.orchestrator,
        overridden: op.orchestrator != null,
      },
    },
    models,
  };
}

// buildOverrides turns the draft back into the whole override document:
// only overridden fields are sent, so clearing one is its absence (null is
// accepted by the API too and means the same Nix default).
function buildOverrides(d: Draft): CatalogOverrides {
  const policy: PolicyOverride = {};
  if (d.policy.reserve_5h_pct.overridden) {
    const n = parseNum(d.policy.reserve_5h_pct.value);
    if (n !== null) policy.reserve_5h_pct = n;
  }
  if (d.policy.pace_slack_pct.overridden) {
    const n = parseNum(d.policy.pace_slack_pct.value);
    if (n !== null) policy.pace_slack_pct = n;
  }
  if (d.policy.reviewer_min_tier.overridden) policy.reviewer_min_tier = d.policy.reviewer_min_tier.value;
  if (d.policy.trivial_max_tier.overridden) policy.trivial_max_tier = d.policy.trivial_max_tier.value;
  if (d.policy.orchestrator.overridden && d.policy.orchestrator.value.trim() !== '') {
    policy.orchestrator = d.policy.orchestrator.value;
  }
  const models: Record<string, ModelOverride> = {};
  for (const id of Object.keys(d.models).sort()) {
    const m = d.models[id];
    const mo: ModelOverride = {};
    if (m.tier.overridden) mo.tier = m.tier.value;
    if (m.max_concurrent.overridden) {
      const n = parseNum(m.max_concurrent.value);
      if (n !== null) mo.max_concurrent = n;
    }
    if (m.disabled.overridden) mo.disabled = m.disabled.value;
    if (mo.tier !== undefined || mo.max_concurrent !== undefined || mo.disabled !== undefined) models[id] = mo;
  }
  return Object.keys(models).length ? { policy, models } : { policy };
}

const metaTitle = (o?: { updated_at?: string; updated_by?: string }) => {
  if (!o?.updated_at) return undefined;
  const when = fullDate(o.updated_at);
  return o.updated_by ? `Last changed ${when} by ${o.updated_by}` : `Last changed ${when}`;
};

function OverrideTag(props: { overridden: boolean; editable: boolean; meta?: string; onReset: () => void }) {
  return (
    <Show when={props.overridden}>
      <>
        <Badge tone="accent" title={props.meta}>
          overridden
        </Badge>
        <Show when={props.editable}>
          <Button size="sm" variant="ghost" onClick={props.onReset}>
            Reset
          </Button>
        </Show>
      </>
    </Show>
  );
}

export function BudgetPage() {
  const [cat, setCat] = createSignal<CatalogResponse | null>(null);
  const [draft, setDraft] = createSignal<Draft>(emptyDraft());
  const [loading, setLoading] = createSignal(true);
  const [loadError, setLoadError] = createSignal('');

  const adopt = (c: CatalogResponse) => {
    setCat(c);
    setDraft(draftFrom(c));
  };

  onMount(async () => {
    try {
      adopt(await api.catalog());
    } catch (err) {
      setLoadError(err instanceof Error ? err.message : String(err));
      toastError(err, 'Could not load the model budget');
    } finally {
      setLoading(false);
    }
  });

  const editable = () => Boolean(cat()?.can_edit);
  const dirty = () => {
    const c = cat();
    return Boolean(c && JSON.stringify(buildOverrides(draft())) !== JSON.stringify(buildOverrides(draftFrom(c))));
  };
  const warnings = () => cat()?.warnings || [];
  const lastChange = createMemo(() => {
    const c = cat();
    if (!c) return null;
    let best: { at: string; by?: string } | null = null;
    let bestAt = 0;
    const entries = [c.overrides?.policy, ...Object.values(c.overrides?.models || {})];
    for (const m of entries) {
      if (!m?.updated_at) continue;
      const t = Date.parse(m.updated_at);
      if (!Number.isFinite(t) || t <= bestAt) continue;
      bestAt = t;
      best = { at: m.updated_at, by: m.updated_by };
    }
    return best;
  });

  const [saving, save] = action(async () => {
    const c = await api.putCatalogOverrides(buildOverrides(draft()));
    adopt(c);
    toast('Budget saved');
    await refreshCapacity();
  });
  const [resetting, resetAll] = action(async () => {
    const ok = await confirmAction({
      title: 'Reset all catalog overrides?',
      body: 'Every policy and model override is cleared from the database and the Nix catalog defaults take effect for the next dispatch, capacity check and runner claim.',
      confirm: 'Reset all to Nix defaults',
      danger: true,
    });
    if (!ok) return;
    const c = await api.resetCatalogOverrides();
    adopt(c);
    toast('Reset to Nix defaults');
    await refreshCapacity();
  });

  const updatePolicy = (patch: Partial<PolicyDraft>) => setDraft((d) => ({ ...d, policy: { ...d.policy, ...patch } }));
  const resetPolicy = (key: keyof PolicyDraft) => {
    const c = cat();
    if (!c) return;
    const def = c.defaults.policy;
    switch (key) {
      case 'reserve_5h_pct':
        updatePolicy({ reserve_5h_pct: { value: String(def.reserve_5h_pct), overridden: false } });
        break;
      case 'pace_slack_pct':
        updatePolicy({ pace_slack_pct: { value: String(def.pace_slack_pct), overridden: false } });
        break;
      case 'reviewer_min_tier':
        updatePolicy({ reviewer_min_tier: { value: def.reviewer_min_tier, overridden: false } });
        break;
      case 'trivial_max_tier':
        updatePolicy({ trivial_max_tier: { value: def.trivial_max_tier, overridden: false } });
        break;
      case 'orchestrator':
        updatePolicy({ orchestrator: { value: def.orchestrator, overridden: false } });
        break;
    }
  };

  const updateModel = (id: string, patch: Partial<ModelDraft>) =>
    setDraft((d) => ({ ...d, models: { ...d.models, [id]: { ...d.models[id], ...patch } } }));
  const resetModelTier = (m: CatalogModel) => updateModel(m.id, { tier: { value: m.tier, overridden: false } });
  const resetModelMax = (m: CatalogModel) =>
    updateModel(m.id, { max_concurrent: { value: m.max_concurrent ? String(m.max_concurrent) : '', overridden: false } });
  const resetModelDisabled = (m: CatalogModel) =>
    updateModel(m.id, { disabled: { value: m.disabled ?? false, overridden: false } });

  const tierOptions = createMemo(() => {
    const c = cat();
    if (!c) return [];
    return Object.entries(c.tiers || {})
      .map(([k, name]) => ({ value: Number(k), name }))
      .sort((a, b) => b.value - a.value);
  });
  const tierText = (n: number) => {
    const name = cat()?.tiers?.[String(n)];
    return name ? `tier ${n} (${name})` : `tier ${n}`;
  };
  const hasTier = (n: number) => tierOptions().some((t) => t.value === n);
  const modelName = (id: string) => {
    if (!id) return 'none';
    const c = cat();
    const m = c?.defaults.models.find((x) => x.id === id) || c?.effective.models.find((x) => x.id === id);
    return m ? `${m.label} (${m.id})` : `${id} (not in catalog)`;
  };
  const aboveMaxDefault = (m: CatalogModel) => {
    const md = draft().models[m.id];
    if (!md?.max_concurrent.overridden) return false;
    const def = m.max_concurrent || 0;
    const n = parseNum(md.max_concurrent.value);
    return def > 0 && n !== null && n > def;
  };

  return (
    <div class="page settings">
      <div class="toolbar">
        <h1 class="page-title">Model budget</h1>
        <Show when={cat()}>
          <div class="row">
            <Show when={dirty() && editable()}>
              <span class="muted small">Unsaved changes</span>
            </Show>
            <Show when={editable()}>
              <Button variant="danger" busy={resetting()} onClick={() => void resetAll()}>
                Reset all to Nix defaults
              </Button>
              <Button variant="primary" busy={saving()} disabled={!dirty()} onClick={() => void save()}>
                Save
              </Button>
            </Show>
          </div>
        </Show>
      </div>
      <p class="muted">
        Nix holds the catalog defaults; these overrides live in the database and beat them on every dispatch, capacity check and runner claim without a
        restart. Policy knobs and each model's tier, max concurrent runs and enabled state are editable; a model's quota, label and backend stay in Nix.
      </p>
      <Show when={cat() && !editable()}>
        <p class="muted small">
          Read-only: editing needs the <span class="mono">budget:manage</span> capability.
        </p>
      </Show>
      <Show when={lastChange()}>
        {(l) => (
          <p class="muted small">
            Last changed <Ago iso={l().at} />
            {l().by ? ` by ${l().by}` : ''}.
          </p>
        )}
      </Show>

      <Show when={warnings().length}>
        <div class="callout warn budget-warnings" role="status">
          <div class="row">
            <Badge tone="warn">Warning</Badge>
            <span>Some saved overrides no longer match the Nix catalog or need attention.</span>
          </div>
          <ul>
            <For each={warnings()}>{(w) => <li>{w}</li>}</For>
          </ul>
        </div>
      </Show>

      <Show
        when={cat()}
        fallback={
          <Show when={loading()} fallback={<div class="error-text">{loadError()}</div>}>
            <SkeletonList rows={6} label="Loading budget" />
          </Show>
        }
      >
        {(c) => (
          <>
            <section class="card-section">
              <h2>Policy</h2>
              <p class="muted small">
                These knobs drive selection's budget and tier rules. A project that sets its own <span class="mono">orchestrator_backend</span> still wins
                over <span class="mono">policy.orchestrator</span>.
              </p>
              <div class="table-wrap">
                <table class="table budget-table">
                  <thead>
                    <tr>
                      <th>Setting</th>
                      <th>Value</th>
                      <th>Nix default</th>
                      <th />
                    </tr>
                  </thead>
                  <tbody>
                    <tr>
                      <td>
                        <strong>5h reserve</strong>
                        <div class="muted small">A provider stops taking work once this share of its 5-hour window is used.</div>
                      </td>
                      <td>
                        <div class="row nowrap">
                          <input
                            type="number"
                            min="0"
                            max="100"
                            step="any"
                            aria-label="reserve_5h_pct"
                            value={draft().policy.reserve_5h_pct.value}
                            disabled={!editable()}
                            onInput={(e) => updatePolicy({ reserve_5h_pct: { value: e.currentTarget.value, overridden: true } })}
                          />
                          <span class="muted">%</span>
                        </div>
                      </td>
                      <td class="mono">{c().defaults.policy.reserve_5h_pct}%</td>
                      <td>
                        <div class="row">
                          <OverrideTag
                            overridden={draft().policy.reserve_5h_pct.overridden}
                            editable={editable()}
                            meta={metaTitle(c().overrides?.policy)}
                            onReset={() => resetPolicy('reserve_5h_pct')}
                          />
                        </div>
                      </td>
                    </tr>
                    <tr>
                      <td>
                        <strong>Pace slack</strong>
                        <div class="muted small">How far ahead of a longer window's elapsed share its usage may run, in percentage points.</div>
                      </td>
                      <td>
                        <div class="row nowrap">
                          <input
                            type="number"
                            min="0"
                            max="100"
                            step="any"
                            aria-label="pace_slack_pct"
                            value={draft().policy.pace_slack_pct.value}
                            disabled={!editable()}
                            onInput={(e) => updatePolicy({ pace_slack_pct: { value: e.currentTarget.value, overridden: true } })}
                          />
                          <span class="muted">%</span>
                        </div>
                      </td>
                      <td class="mono">{c().defaults.policy.pace_slack_pct}%</td>
                      <td>
                        <div class="row">
                          <OverrideTag
                            overridden={draft().policy.pace_slack_pct.overridden}
                            editable={editable()}
                            meta={metaTitle(c().overrides?.policy)}
                            onReset={() => resetPolicy('pace_slack_pct')}
                          />
                        </div>
                      </td>
                    </tr>
                    <tr>
                      <td>
                        <strong>Reviewer minimum tier</strong>
                        <div class="muted small">The least tier a review run may use.</div>
                      </td>
                      <td>
                        <select
                          aria-label="reviewer_min_tier"
                          value={String(draft().policy.reviewer_min_tier.value)}
                          disabled={!editable()}
                          onChange={(e) => updatePolicy({ reviewer_min_tier: { value: Number(e.currentTarget.value), overridden: true } })}
                        >
                          <For each={tierOptions()}>{(t) => <option value={String(t.value)}>{`${t.value} (${t.name})`}</option>}</For>
                          <Show when={!hasTier(draft().policy.reviewer_min_tier.value)}>
                            <option value={String(draft().policy.reviewer_min_tier.value)}>{`tier ${draft().policy.reviewer_min_tier.value} (not in catalog)`}</option>
                          </Show>
                        </select>
                      </td>
                      <td class="mono">{tierText(c().defaults.policy.reviewer_min_tier)}</td>
                      <td>
                        <div class="row">
                          <OverrideTag
                            overridden={draft().policy.reviewer_min_tier.overridden}
                            editable={editable()}
                            meta={metaTitle(c().overrides?.policy)}
                            onReset={() => resetPolicy('reviewer_min_tier')}
                          />
                        </div>
                      </td>
                    </tr>
                    <tr>
                      <td>
                        <strong>Trivial maximum tier</strong>
                        <div class="muted small">Caps the tier of work marked trivial so it stays on the cheap tiers.</div>
                      </td>
                      <td>
                        <select
                          aria-label="trivial_max_tier"
                          value={String(draft().policy.trivial_max_tier.value)}
                          disabled={!editable()}
                          onChange={(e) => updatePolicy({ trivial_max_tier: { value: Number(e.currentTarget.value), overridden: true } })}
                        >
                          <For each={tierOptions()}>{(t) => <option value={String(t.value)}>{`${t.value} (${t.name})`}</option>}</For>
                          <Show when={!hasTier(draft().policy.trivial_max_tier.value)}>
                            <option value={String(draft().policy.trivial_max_tier.value)}>{`tier ${draft().policy.trivial_max_tier.value} (not in catalog)`}</option>
                          </Show>
                        </select>
                      </td>
                      <td class="mono">{tierText(c().defaults.policy.trivial_max_tier)}</td>
                      <td>
                        <div class="row">
                          <OverrideTag
                            overridden={draft().policy.trivial_max_tier.overridden}
                            editable={editable()}
                            meta={metaTitle(c().overrides?.policy)}
                            onReset={() => resetPolicy('trivial_max_tier')}
                          />
                        </div>
                      </td>
                    </tr>
                    <tr>
                      <td>
                        <strong>Orchestrator</strong>
                        <div class="muted small">The model orchestrator passes default to when a project does not set one.</div>
                      </td>
                      <td>
                        <select
                          aria-label="orchestrator"
                          value={draft().policy.orchestrator.value}
                          disabled={!editable()}
                          onChange={(e) => updatePolicy({ orchestrator: { value: e.currentTarget.value, overridden: true } })}
                        >
                          <For each={c().defaults.models}>{(m) => <option value={m.id}>{`${m.label} (${m.id})`}</option>}</For>
                          <Show
                            when={
                              draft().policy.orchestrator.value &&
                              !c().defaults.models.some((m) => m.id === draft().policy.orchestrator.value)
                            }
                          >
                            <option value={draft().policy.orchestrator.value}>{`${draft().policy.orchestrator.value} (not in catalog)`}</option>
                          </Show>
                        </select>
                      </td>
                      <td class="mono">{modelName(c().defaults.policy.orchestrator)}</td>
                      <td>
                        <div class="row">
                          <OverrideTag
                            overridden={draft().policy.orchestrator.overridden}
                            editable={editable()}
                            meta={metaTitle(c().overrides?.policy)}
                            onReset={() => resetPolicy('orchestrator')}
                          />
                        </div>
                      </td>
                    </tr>
                  </tbody>
                </table>
              </div>
            </section>

            <section class="card-section">
              <h2>Models</h2>
              <p class="muted small">
                Model ids, labels, quotas and backends are read-only from Nix. Override a model's tier, concurrency limit or enabled state; leaving a field
                at its default uses Nix. A disabled model stays in the catalog but is never dispatched (automatically or by name).
              </p>
              <div class="table-wrap">
                <table class="table budget-table budget-models">
                  <thead>
                    <tr>
                      <th>Model</th>
                      <th>Enabled</th>
                      <th>Quota</th>
                      <th>Tier</th>
                      <th>Max concurrent</th>
                    </tr>
                  </thead>
                  <tbody>
                    <For each={c().defaults.models}>
                      {(m) => {
                        const md = () =>
                          draft().models[m.id] || {
                            tier: { value: m.tier, overridden: false },
                            max_concurrent: { value: '', overridden: false },
                            disabled: { value: m.disabled ?? false, overridden: false },
                          };
                        const defaultMax = m.max_concurrent || 0;
                        const tierOverridden = () => md().tier.overridden;
                        const maxOverridden = () => md().max_concurrent.overridden;
                        const disabledOverridden = () => md().disabled.overridden;
                        const disabledNow = () => md().disabled.value;
                        const meta = () => metaTitle(c().overrides?.models?.[m.id]);
                        return (
                          <tr classList={{ 'budget-disabled': disabledNow() }}>
                            <td>
                              <strong>{m.label}</strong>
                              <Show when={disabledNow()}>
                                <Badge tone="warn">disabled</Badge>
                              </Show>
                              <div class="muted small mono">{m.id}</div>
                              <Show when={m.notes}>
                                <div class="muted small">{m.notes}</div>
                              </Show>
                            </td>
                            <td>
                              <div class="budget-cell">
                                <label class="row" title={disabledNow() ? 'Disabled: allow dispatching again' : 'Enabled: stop automatic and explicit dispatch'}>
                                  <span class="switch">
                                    <input
                                      type="checkbox"
                                      aria-label={`Enabled for ${m.id}`}
                                      checked={!disabledNow()}
                                      disabled={!editable()}
                                      onChange={(e) =>
                                        updateModel(m.id, { disabled: { value: !e.currentTarget.checked, overridden: true } })
                                      }
                                    />
                                    <span />
                                  </span>
                                  <span>{disabledNow() ? 'Disabled' : 'Enabled'}</span>
                                </label>
                                <div class="row small">
                                  <span class="muted">Default: enabled</span>
                                  <OverrideTag
                                    overridden={disabledOverridden()}
                                    editable={editable()}
                                    meta={meta()}
                                    onReset={() => resetModelDisabled(m)}
                                  />
                                </div>
                                <Show when={disabledNow()}>
                                  <span class="warn-text small">Selection skips this model and explicit requests for it are refused.</span>
                                </Show>
                              </div>
                            </td>
                            <td>
                              <Show when={m.quota} fallback={<span class="muted">none</span>}>
                                <span class="mono small">{m.quota}</span>
                              </Show>
                            </td>
                            <td>
                              <div class="budget-cell">
                                <select
                                  aria-label={`Tier for ${m.id}`}
                                  value={String(md().tier.value)}
                                  disabled={!editable()}
                                  onChange={(e) => updateModel(m.id, { tier: { value: Number(e.currentTarget.value), overridden: true } })}
                                >
                                  <For each={tierOptions()}>{(t) => <option value={String(t.value)}>{`${t.value} (${t.name})`}</option>}</For>
                                  <Show when={!hasTier(md().tier.value)}>
                                    <option value={String(md().tier.value)}>{`tier ${md().tier.value} (not in catalog)`}</option>
                                  </Show>
                                </select>
                                <div class="row small">
                                  <span class="muted">Default: {tierText(m.tier)}</span>
                                  <OverrideTag
                                    overridden={tierOverridden()}
                                    editable={editable()}
                                    meta={meta()}
                                    onReset={() => resetModelTier(m)}
                                  />
                                </div>
                              </div>
                            </td>
                            <td>
                              <div class="budget-cell">
                                <input
                                  type="number"
                                  min="1"
                                  step="1"
                                  aria-label={`Max concurrent for ${m.id}`}
                                  value={md().max_concurrent.value}
                                  disabled={!editable()}
                                  onInput={(e) => updateModel(m.id, { max_concurrent: { value: e.currentTarget.value, overridden: true } })}
                                />
                                <div class="row small">
                                  <span class="muted">Default: {defaultMax > 0 ? defaultMax : 'unlimited'}</span>
                                  <OverrideTag
                                    overridden={maxOverridden()}
                                    editable={editable()}
                                    meta={meta()}
                                    onReset={() => resetModelMax(m)}
                                  />
                                </div>
                                <Show when={aboveMaxDefault(m)}>
                                  <span class="warn-text small">Above its Nix default of {defaultMax}; capacity reports will warn.</span>
                                </Show>
                              </div>
                            </td>
                          </tr>
                        );
                      }}
                    </For>
                  </tbody>
                </table>
              </div>
            </section>

            <Show when={editable()}>
              <section class="card-section danger-zone">
                <h2>Reset to Nix defaults</h2>
                <div class="row spread">
                  <span class="muted">Clears every override, including model overrides no longer in the catalog, back to the Nix catalog.</span>
                  <Button variant="danger" busy={resetting()} onClick={() => void resetAll()}>
                    Reset all to Nix defaults
                  </Button>
                </div>
              </section>
            </Show>

            <p class="muted small">
              Need to change a model's quota, label or backend? Those live in Nix.{' '}
              <A href="/">Back to the board</A>
            </p>
          </>
        )}
      </Show>
    </div>
  );
}

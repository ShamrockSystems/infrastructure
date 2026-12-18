// The providers' quota at a glance in the top bar, and the details (each
// window, reset times, which models have budget) in a popover.
import { For, Show } from 'solid-js';
import { QuotaWindow } from '../api';
import { ago, fullDate } from '../lib/format';
import { A } from '../lib/router';
import { Ago, Badge, Popover, Skeleton, SkeletonList, now } from '../lib/ui';
import { capacity, capacityError, capacityLoaded, providerName, refreshCapacity } from '../models';
import { can } from '../state';

const tone = (w: QuotaWindow) => {
  if (w.limited || w.used_pct >= 90) return 'bad';
  if (w.elapsed_pct !== undefined && w.used_pct > w.elapsed_pct + 10) return 'warn';
  if (w.used_pct >= 80) return 'warn';
  return 'ok';
};

// The window that binds first: the fullest relative to its pace.
const binding = (ws: QuotaWindow[]) =>
  ws.reduce<QuotaWindow | undefined>((best, w) => (!best || w.used_pct - (w.elapsed_pct ?? 0) > best.used_pct - (best.elapsed_pct ?? 0) ? w : best), undefined);

function Meter(props: { w: QuotaWindow }) {
  return (
    <span class={`meter ${tone(props.w)}`} role="meter" aria-valuenow={props.w.used_pct} aria-valuemin={0} aria-valuemax={100}>
      <span class="meter-fill" style={{ width: `${Math.min(100, props.w.used_pct)}%` }} />
      <Show when={props.w.elapsed_pct !== undefined}>
        <span class="meter-pace" style={{ left: `${Math.min(100, props.w.elapsed_pct || 0)}%` }} title="How much of the window has passed" />
      </Show>
    </span>
  );
}

export function CapacityWidget() {
  return (
    <Popover
      class="capacity"
      trigger={(open, toggle) => (
        <button class="capacity-trigger" aria-expanded={open()} onClick={toggle} title="Model quota">
          <Show
            when={capacity()}
            fallback={
              <Show when={capacityLoaded()} fallback={<span class="cap-chip"><Skeleton class="skeleton-chip" /></span>}>
                <span class="muted small">{capacityError() ? 'quota unavailable' : 'no quota data'}</span>
              </Show>
            }
          >
            {(c) => (
              <For each={c().providers}>
                {(p) => {
                  const w = () => binding(p.windows);
                  return (
                    <span class={`cap-chip ${p.budget_ok ? '' : 'over'}`}>
                      <span class="cap-name">{providerName(p.provider)}</span>
                      <Show when={w()} fallback={<span class="muted">?</span>}>
                        {(ww) => (
                          <>
                            <Meter w={ww()} />
                            <span class="cap-pct">{Math.round(ww().used_pct)}%</span>
                          </>
                        )}
                      </Show>
                    </span>
                  );
                }}
              </For>
            )}
          </Show>
        </button>
      )}
    >
      {(close) => (
        <div class="capacity-pop">
          <Show
            when={capacity()}
            fallback={
              <Show when={capacityLoaded()} fallback={<SkeletonList rows={4} label="Loading model quota" />}>
                <p class="muted">{capacityError() || 'No quota data yet.'}</p>
              </Show>
            }
          >
            {(c) => (
              <>
                <div class="row spread">
                  <strong>Model quota</strong>
                  <div class="row">
                    <Show when={can('budget:manage')}>
                      <A href="/budget" class="link" onClick={() => close()}>
                        Edit budget settings
                      </A>
                    </Show>
                    <button class="link" onClick={() => void refreshCapacity()}>
                      Refresh
                    </button>
                  </div>
                </div>
                <For each={c().providers}>
                  {(p) => (
                    <section class="cap-provider">
                      <div class="row spread">
                        <strong>{providerName(p.provider)}</strong>
                        <Show when={p.known} fallback={<Badge tone="muted">quota unknown</Badge>}>
                          <Badge tone={p.budget_ok ? 'ok' : 'warn'}>{p.budget_ok ? 'has budget' : 'saving budget'}</Badge>
                        </Show>
                      </div>
                      <For each={p.windows}>
                        {(w) => (
                          <div class="cap-window">
                            <span class="cap-wname">{w.name}</span>
                            <Meter w={w} />
                            <span class="cap-pct">{Math.round(w.used_pct)}%</span>
                            <span class="muted small" title={fullDate(w.resets_at)}>
                              {[w.resets_at ? `resets ${(now(), ago(w.resets_at))}` : '', w.elapsed_pct !== undefined ? `${Math.round(w.elapsed_pct)}% of window gone` : '']
                                .filter(Boolean)
                                .join(' · ')}
                            </span>
                          </div>
                        )}
                      </For>
                      <Show when={p.why}>
                        <p class="muted small">{p.why}</p>
                      </Show>
                      <Show when={p.error}>
                        <p class="error-text small">{p.error}</p>
                      </Show>
                      <p class="muted small">
                        Checked <Ago iso={new Date(Date.now() - p.age_minutes * 60_000).toISOString()} />
                      </p>
                    </section>
                  )}
                </For>
                <section>
                  <strong>Models, strongest first</strong>
                  <ul class="cap-models">
                    <For each={[...c().models].sort((a, b) => b.tier - a.tier)}>
                      {(m) => (
                        <li>
                          <span class={`dot ${m.available ? 'ok' : 'bad'}`} />
                          <span>
                            {m.label} <span class="muted">· tier {m.tier}</span>
                            <Show when={m.disabled}>
                              <Badge tone="warn"> disabled</Badge>
                            </Show>
                          </span>
                          <span class="muted small">
                            {m.active_runs ? `${m.active_runs}${m.max_concurrent ? `/${m.max_concurrent}` : ''} running` : ''}
                            {!m.available && m.why ? ` ${m.why}` : ''}
                          </span>
                        </li>
                      )}
                    </For>
                  </ul>
                  <p class="muted small">
                    {c().queued_runs} run{c().queued_runs === 1 ? '' : 's'} queued. A provider has budget while its 5-hour window is under the reserve and its
                    weekly or monthly use keeps pace with the time gone. The pace marker on each bar shows that.
                  </p>
                </section>
              </>
            )}
          </Show>
        </div>
      )}
    </Popover>
  );
}

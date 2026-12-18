// The model catalog with live availability and the providers' quota, kept
// fresh every minute. Pickers offer "auto" (the server picks the strongest
// model with budget) and the catalog's models; nothing here names a model.
import { batch, createSignal } from 'solid-js';
import { Capacity, ModelAvailability, api } from './api';
import { replaceStable, sameValue } from './lib/stable';

const [capacity, setCapacity] = createSignal<Capacity | null>(null);
const [modelsList, setModelsList] = createSignal<ModelAvailability[]>([]);
const [capacityError, setCapacityError] = createSignal('');
const [capacityLoaded, setCapacityLoaded] = createSignal(false);
let loading = false;
let started = false;

const capacityMeta = (c: Capacity) => {
  const { models: _models, providers: _providers, ...rest } = c;
  return rest;
};

// Keep model/provider item identity stable across the minute poll so
// pickers built with <For> do not tear down their options or radios.
function mergeCapacity(prev: Capacity | null, next: Capacity): Capacity {
  if (!prev) return next;
  const models = replaceStable(prev.models || [], next.models || [], (m) => m.id);
  const providers = replaceStable(prev.providers || [], next.providers || [], (p) => p.provider);
  if (models === prev.models && providers === prev.providers && sameValue(capacityMeta(prev), capacityMeta(next))) return prev;
  return { ...next, models, providers };
}

export async function refreshCapacity() {
  if (loading) return;
  loading = true;
  try {
    const c = await api.capacity();
    batch(() => {
      setCapacity((prev) => mergeCapacity(prev, c));
      setModelsList((prev) => replaceStable(prev, c.models || [], (m) => m.id));
      setCapacityError('');
    });
  } catch (err) {
    // Keep the last good value; pickers still offer "auto".
    setCapacityError(err instanceof Error ? err.message : String(err));
  } finally {
    loading = false;
    setCapacityLoaded(true);
  }
}

export function startCapacityPolling() {
  if (started) return;
  started = true;
  void refreshCapacity();
  setInterval(() => {
    if (document.visibilityState === 'visible') void refreshCapacity();
  }, 60_000);
}

export const models = (): ModelAvailability[] => modelsList();
export { capacity, capacityError, capacityLoaded };

// modelFor finds the catalog model behind a run's backend spec or a
// setting (a model id or a spec).
export const modelFor = (backendOrId?: string) => models().find((m) => m.backend === backendOrId || m.id === backendOrId);

export const modelLabel = (backendOrId?: string) => modelFor(backendOrId)?.label || backendOrId || '';

export const TIER_NAMES: Record<number, string> = {};
export const tierName = (n: number) => models().find((m) => m.tier === n)?.tier_name || `tier ${n}`;

// Quota provider keys from the catalog (internal/usage) -> labels shown in
// capacity and budget UI; unknown keys fall back to the raw key.
export const PROVIDER_NAMES: Record<string, string> = {
  claude: 'Claude',
  antigravity: 'Gemini',
  'opencode-go': 'OpenCode Go',
  commandcode: 'Command Code',
};
export const providerName = (p: string) => PROVIDER_NAMES[p] || p;

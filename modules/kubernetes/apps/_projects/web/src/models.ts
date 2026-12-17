// The model catalog with live availability and the providers' quota, kept
// fresh every minute. Pickers offer "auto" (the server picks the strongest
// model with budget) and the catalog's models; nothing here names a model.
import { createSignal } from 'solid-js';
import { Capacity, ModelAvailability, api } from './api';

const [capacity, setCapacity] = createSignal<Capacity | null>(null);
const [capacityError, setCapacityError] = createSignal('');
let loading = false;
let started = false;

export async function refreshCapacity() {
  if (loading) return;
  loading = true;
  try {
    setCapacity(await api.capacity());
    setCapacityError('');
  } catch (err) {
    // Keep the last good value; pickers still offer "auto".
    setCapacityError(err instanceof Error ? err.message : String(err));
  } finally {
    loading = false;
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

export const models = (): ModelAvailability[] => capacity()?.models || [];
export { capacity, capacityError };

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

import { createSignal } from 'solid-js';
import { Capacity, ModelAvailability, api } from './api';

// The model catalog with live availability, fetched once per page load and
// refreshed on demand. Pickers offer "auto" (the server picks the strongest
// model with budget) and the catalog's models; nothing here names a model.
const [capacity, setCapacity] = createSignal<Capacity | null>(null);
let loading = false;

export async function refreshCapacity() {
  if (loading) return;
  loading = true;
  try {
    setCapacity(await api.capacity());
  } catch {
    // Leave the last good value; pickers still offer "auto".
  } finally {
    loading = false;
  }
}

export function models(): ModelAvailability[] {
  if (!capacity() && !loading) void refreshCapacity();
  return capacity()?.models || [];
}

export { capacity };

export function modelOptionLabel(m: ModelAvailability): string {
  const state = m.available ? (m.quota_known ? 'available' : 'quota unknown') : `unavailable: ${m.why || ''}`;
  return `${m.id} · ${m.label} (tier ${m.tier}, ${m.tier_name}) · ${state}`;
}

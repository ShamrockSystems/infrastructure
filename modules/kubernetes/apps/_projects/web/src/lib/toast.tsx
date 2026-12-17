// Toasts: every outcome the user should know about, errors included,
// stacked in a corner, each dismissable, errors kept until dismissed.
import { For, Show, createSignal } from 'solid-js';
import { A } from './router';

interface Toast {
  id: number;
  kind: 'info' | 'success' | 'error';
  text: string;
  link?: { label: string; href: string };
}

const [toasts, setToasts] = createSignal<Toast[]>([]);
let seq = 0;

export function toast(text: string, kind: Toast['kind'] = 'success', link?: Toast['link']) {
  const id = ++seq;
  setToasts((ts) => [...ts.slice(-4), { id, kind, text, link }]);
  if (kind !== 'error') setTimeout(() => dismiss(id), link ? 9000 : 4500);
}

export function toastError(err: unknown, prefix = '') {
  const msg = err instanceof Error ? err.message : String(err);
  toast(prefix ? `${prefix}: ${msg}` : msg, 'error');
}

const dismiss = (id: number) => setToasts((ts) => ts.filter((t) => t.id !== id));

export function Toaster() {
  return (
    <div class="toaster" role="status" aria-live="polite">
      <For each={toasts()}>
        {(t) => (
          <div class={`toast ${t.kind}`}>
            <span class="toast-text">{t.text}</span>
            <Show when={t.link}>
              {(l) => (
                <A class="toast-link" href={l().href} onClick={() => dismiss(t.id)}>
                  {l().label}
                </A>
              )}
            </Show>
            <button class="icon-btn" aria-label="Dismiss" onClick={() => dismiss(t.id)}>
              ×
            </button>
          </div>
        )}
      </For>
    </div>
  );
}

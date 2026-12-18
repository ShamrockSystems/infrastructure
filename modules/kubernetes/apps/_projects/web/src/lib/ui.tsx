// Shared building blocks: buttons with a busy state, labelled fields,
// dialogs and drawers (Escape, focus kept inside, a guard against losing
// unsaved edits), confirmation, menus, badges.
import { JSX, Show, createEffect, createSignal, onCleanup, onMount, For, splitProps, createUniqueId } from 'solid-js';
import { Portal } from 'solid-js/web';
import { toastError } from './toast';
import { ago, fullDate } from './format';
import { renderMarkdown } from './markdown';
import { interceptLinks } from './router';

// ── Async actions ──────────────────────────────────────────────────────

// action wraps an async handler: one at a time, errors become toasts,
// and busy() drives the button's state.
export function action<A extends unknown[], T>(fn: (...args: A) => Promise<T>) {
  const [busy, setBusy] = createSignal(false);
  const run = async (...args: A): Promise<T | undefined> => {
    if (busy()) return undefined;
    setBusy(true);
    try {
      return await fn(...args);
    } catch (err) {
      toastError(err);
      return undefined;
    } finally {
      setBusy(false);
    }
  };
  return [busy, run] as const;
}

type BtnProps = JSX.ButtonHTMLAttributes<HTMLButtonElement> & {
  variant?: 'primary' | 'danger' | 'ghost' | 'default';
  size?: 'sm' | 'md';
  busy?: boolean;
};

export function Button(props: BtnProps) {
  const [local, rest] = splitProps(props, ['variant', 'size', 'busy', 'class', 'children', 'disabled', 'type']);
  return (
    <button
      {...rest}
      type={local.type || 'button'}
      class={`btn ${local.variant || 'default'} ${local.size === 'sm' ? 'sm' : ''} ${local.class || ''}`}
      disabled={local.disabled || local.busy}
      aria-busy={local.busy ? 'true' : undefined}
    >
      <Show when={local.busy}>
        <span class="spinner" aria-hidden="true" />
      </Show>
      {local.children}
    </button>
  );
}

// ── Fields ─────────────────────────────────────────────────────────────

// Field labels a control. group: the control holds buttons of its own
// (segmented, chips, editor tabs), so it's labelled as a group rather than
// wrapped in a <label>, whose click would press the first button.
export function Field(props: { label: string; hint?: JSX.Element; children: JSX.Element; class?: string; error?: string; group?: boolean }) {
  const id = createUniqueId();
  const inner = () => (
    <>
      <span class="field-label" id={id}>
        {props.label}
      </span>
      {props.children}
      <Show when={props.error}>
        <span class="field-error">{props.error}</span>
      </Show>
      <Show when={props.hint}>
        <span class="field-hint">{props.hint}</span>
      </Show>
    </>
  );
  return (
    <Show when={props.group} fallback={<label class={`field ${props.class || ''}`}>{inner()}</label>}>
      <div class={`field ${props.class || ''}`} role="group" aria-labelledby={id}>
        {inner()}
      </div>
    </Show>
  );
}

// Select is a controlled <select> whose value is re-applied whenever its
// reactive options change. Background refreshes can replace option items
// (or a selected item can arrive after the first render); without this,
// removing the selected <option> makes the browser fall back to the first
// option while Solid's value binding never re-runs because the signal did
// not change. Items are rendered with <For> so stable item references keep
// their DOM nodes across refreshes.
export interface SelectProps<T> {
  value: string;
  items: readonly T[];
  valueOf: (item: T) => string;
  labelOf: (item: T) => string;
  disabledOf?: (item: T) => boolean;
  onChange: (value: string) => void;
  class?: string;
  disabled?: boolean;
  title?: string;
  id?: string;
  autofocus?: boolean;
  'aria-label'?: string;
  children?: JSX.Element;
}

export function Select<T>(props: SelectProps<T>) {
  let el!: HTMLSelectElement;
  createEffect(() => {
    const value = props.value;
    // Touch every option value so adding/removing/replacing options also
    // re-runs this synchronisation.
    for (const item of props.items) props.valueOf(item);
    if (value !== undefined) {
      queueMicrotask(() => {
        if (!el) return;
        const latest = props.value;
        if (el.value !== latest) el.value = latest;
      });
    }
  });
  return (
    <select
      ref={el}
      value={props.value}
      class={props.class}
      disabled={props.disabled}
      title={props.title}
      id={props.id}
      autofocus={props.autofocus}
      aria-label={props['aria-label']}
      onChange={(e) => props.onChange(e.currentTarget.value)}
    >
      {props.children}
      <For each={props.items}>
        {(item) => (
          <option value={props.valueOf(item)} disabled={props.disabledOf?.(item)}>
            {props.labelOf(item)}
          </option>
        )}
      </For>
    </select>
  );
}

export function Segmented<T extends string>(props: {
  value: T;
  options: { value: T; label: string; disabled?: boolean; title?: string }[];
  onChange: (v: T) => void;
  label?: string;
}) {
  return (
    <div class="segmented" role="radiogroup" aria-label={props.label}>
      <For each={props.options}>
        {(o) => (
          <button
            type="button"
            role="radio"
            aria-checked={props.value === o.value}
            class={props.value === o.value ? 'on' : ''}
            disabled={o.disabled}
            title={o.title}
            onClick={() => props.onChange(o.value)}
          >
            {o.label}
          </button>
        )}
      </For>
    </div>
  );
}

// ── Dialogs ────────────────────────────────────────────────────────────

// Only the top dialog answers Escape.
const stack: number[] = [];
let dialogSeq = 0;

const FOCUSABLE = 'a[href], button:not([disabled]), input:not([disabled]), select:not([disabled]), textarea:not([disabled]), [tabindex]:not([tabindex="-1"])';

export function Dialog(props: {
  title: JSX.Element;
  onClose: () => void;
  // dirty: closing would lose edits; ask first.
  dirty?: () => boolean;
  variant?: 'modal' | 'drawer';
  size?: 'sm' | 'md' | 'lg';
  footer?: JSX.Element;
  headerExtra?: JSX.Element;
  children: JSX.Element;
}) {
  const id = ++dialogSeq;
  const titleId = createUniqueId();
  let panel!: HTMLDivElement;
  const opener = document.activeElement as HTMLElement | null;

  const requestClose = async () => {
    if (props.dirty?.() && !(await confirmAction({ title: 'Discard your changes?', body: 'What you typed here is not saved.', confirm: 'Discard', danger: true }))) return;
    props.onClose();
  };

  const onKey = (e: KeyboardEvent) => {
    if (stack[stack.length - 1] !== id) return;
    // A field that handles Escape itself (cancelling an inline edit) marks
    // the event handled; Solid delegates its handlers to document, which
    // runs them before this listener.
    if (e.key === 'Escape' && !e.defaultPrevented) {
      e.preventDefault();
      void requestClose();
    } else if (e.key === 'Tab') {
      const els = Array.from(panel.querySelectorAll<HTMLElement>(FOCUSABLE)).filter((el) => el.offsetParent !== null);
      if (!els.length) return;
      const first = els[0];
      const last = els[els.length - 1];
      if (e.shiftKey && document.activeElement === first) {
        e.preventDefault();
        last.focus();
      } else if (!e.shiftKey && document.activeElement === last) {
        e.preventDefault();
        first.focus();
      }
    }
  };

  onMount(() => {
    stack.push(id);
    document.addEventListener('keydown', onKey);
    document.body.classList.add('no-scroll');
    const auto = panel.querySelector<HTMLElement>('[autofocus]') || panel.querySelector<HTMLElement>('input, textarea, select') || panel;
    queueMicrotask(() => auto.focus());
  });
  onCleanup(() => {
    const i = stack.indexOf(id);
    if (i >= 0) stack.splice(i, 1);
    document.removeEventListener('keydown', onKey);
    if (!stack.length) document.body.classList.remove('no-scroll');
    if (opener && document.contains(opener)) opener.focus();
  });

  return (
    <Portal>
      <div
        class={`backdrop ${props.variant === 'drawer' ? 'drawer-backdrop' : ''}`}
        onMouseDown={(e) => {
          if (e.target === e.currentTarget) void requestClose();
        }}
      >
        <div
          ref={panel}
          class={`${props.variant === 'drawer' ? 'drawer' : 'dialog'} size-${props.size || 'md'}`}
          role="dialog"
          aria-modal="true"
          aria-labelledby={titleId}
          tabindex="-1"
        >
          <header class="dialog-head">
            <h2 id={titleId}>{props.title}</h2>
            <div class="row">
              {props.headerExtra}
              <button class="icon-btn" aria-label="Close" title="Close (Esc)" onClick={() => void requestClose()}>
                ×
              </button>
            </div>
          </header>
          <div class="dialog-body">{props.children}</div>
          <Show when={props.footer}>
            <footer class="dialog-foot">{props.footer}</footer>
          </Show>
        </div>
      </div>
    </Portal>
  );
}

// ── Confirmation ───────────────────────────────────────────────────────

interface ConfirmReq {
  title: string;
  body?: JSX.Element;
  confirm?: string;
  danger?: boolean;
  // typeToConfirm: the user must type this first (irreversible actions).
  typeToConfirm?: string;
  resolve: (ok: boolean) => void;
}
const [pending, setPending] = createSignal<ConfirmReq | null>(null);

export function confirmAction(o: Omit<ConfirmReq, 'resolve'>): Promise<boolean> {
  return new Promise((resolve) => setPending({ ...o, resolve }));
}

export function ConfirmHost() {
  const [typed, setTyped] = createSignal('');
  const close = (ok: boolean) => {
    pending()?.resolve(ok);
    setPending(null);
    setTyped('');
  };
  return (
    <Show when={pending()}>
      {(p) => (
        <Dialog
          title={p().title}
          size="sm"
          onClose={() => close(false)}
          footer={
            <>
              <Button onClick={() => close(false)}>Cancel</Button>
              <Button
                variant={p().danger ? 'danger' : 'primary'}
                disabled={Boolean(p().typeToConfirm) && typed() !== p().typeToConfirm}
                onClick={() => close(true)}
                autofocus={!p().typeToConfirm}
              >
                {p().confirm || 'Confirm'}
              </Button>
            </>
          }
        >
          <Show when={p().body}>
            <div class="confirm-body">{p().body}</div>
          </Show>
          <Show when={p().typeToConfirm}>
            <Field label={`Type ${p().typeToConfirm} to confirm`}>
              <input value={typed()} onInput={(e) => setTyped(e.currentTarget.value)} autofocus />
            </Field>
          </Show>
        </Dialog>
      )}
    </Show>
  );
}

// ── Menus and popovers ─────────────────────────────────────────────────

export function Popover(props: {
  trigger: (open: () => boolean, toggle: () => void) => JSX.Element;
  children: (close: () => void) => JSX.Element;
  align?: 'left' | 'right';
  class?: string;
}) {
  const [open, setOpen] = createSignal(false);
  let root!: HTMLDivElement;
  const onDoc = (e: MouseEvent) => {
    if (open() && !root.contains(e.target as Node)) setOpen(false);
  };
  const onKey = (e: KeyboardEvent) => {
    if (open() && e.key === 'Escape') {
      e.stopPropagation();
      setOpen(false);
    }
  };
  onMount(() => {
    document.addEventListener('mousedown', onDoc);
    document.addEventListener('keydown', onKey, true);
  });
  onCleanup(() => {
    document.removeEventListener('mousedown', onDoc);
    document.removeEventListener('keydown', onKey, true);
  });
  return (
    <div class={`popover-root ${props.class || ''}`} ref={root}>
      {props.trigger(open, () => setOpen(!open()))}
      <Show when={open()}>
        <div class={`popover ${props.align === 'left' ? 'left' : 'right'}`}>{props.children(() => setOpen(false))}</div>
      </Show>
    </div>
  );
}

export function Menu(props: {
  label: JSX.Element;
  items: ({ label: string; onSelect: () => void; danger?: boolean; hint?: string; disabled?: boolean } | false | null | undefined)[];
  variant?: BtnProps['variant'];
  size?: BtnProps['size'];
  align?: 'left' | 'right';
  ariaLabel?: string;
}) {
  return (
    <Popover
      align={props.align}
      trigger={(open, toggle) => (
        <Button variant={props.variant} size={props.size} aria-haspopup="menu" aria-expanded={open()} aria-label={props.ariaLabel} onClick={toggle}>
          {props.label}
        </Button>
      )}
    >
      {(close) => (
        <div class="menu" role="menu">
          <For each={props.items.filter(Boolean) as Exclude<(typeof props.items)[number], false | null | undefined>[]}>
            {(it) => (
              <button
                role="menuitem"
                class={`menu-item ${it.danger ? 'danger' : ''}`}
                disabled={it.disabled}
                onClick={() => {
                  close();
                  it.onSelect();
                }}
              >
                <span>{it.label}</span>
                <Show when={it.hint}>
                  <kbd>{it.hint}</kbd>
                </Show>
              </button>
            )}
          </For>
        </div>
      )}
    </Popover>
  );
}

// ── Small things ───────────────────────────────────────────────────────

export function Badge(props: { tone?: 'ok' | 'warn' | 'bad' | 'info' | 'muted' | 'accent'; children: JSX.Element; title?: string; class?: string }) {
  return (
    <span class={`badge ${props.tone || 'muted'} ${props.class || ''}`} title={props.title}>
      {props.children}
    </span>
  );
}

// Skeletons are cheap CSS shimmer placeholders shown while data loads;
// empty states are only for a finished load that genuinely has no data.
export function Skeleton(props: { class?: string; label?: string }) {
  return props.label
    ? <div class={`skeleton ${props.class || ''}`} role="status" aria-busy="true" aria-label={props.label} />
    : <div class={`skeleton ${props.class || ''}`} aria-hidden="true" />;
}

export function SkeletonList(props: { rows?: number; class?: string; rowClass?: string; label?: string }) {
  return (
    <div class={`skeleton-list ${props.class || ''}`} role={props.label ? 'status' : undefined} aria-busy={props.label ? 'true' : undefined} aria-label={props.label}>
      <For each={Array.from({ length: props.rows ?? 4 })}>
        {() => <div class={`skeleton ${props.rowClass || 'skeleton-row'}`} aria-hidden="true" />}
      </For>
    </div>
  );
}

export function Empty(props: { title: string; children?: JSX.Element }) {
  return (
    <div class="empty">
      <strong>{props.title}</strong>
      <Show when={props.children}>
        <div>{props.children}</div>
      </Show>
    </div>
  );
}

export function CopyButton(props: { text: string; label?: string }) {
  const [done, setDone] = createSignal(false);
  return (
    <Button
      size="sm"
      variant="ghost"
      onClick={async () => {
        try {
          await navigator.clipboard.writeText(props.text);
          setDone(true);
          setTimeout(() => setDone(false), 1500);
        } catch (err) {
          toastError(err, 'Copy failed');
        }
      }}
    >
      {done() ? 'Copied' : props.label || 'Copy'}
    </Button>
  );
}

// A ticking signal for relative times.
const [tick, setTick] = createSignal(Date.now());
setInterval(() => setTick(Date.now()), 30_000);
export const now = tick;

export function Ago(props: { iso?: string | null; prefix?: string }) {
  return (
    <Show when={props.iso}>
      <time dateTime={props.iso || undefined} title={fullDate(props.iso)}>
        {props.prefix}
        {(now(), ago(props.iso))}
      </time>
    </Show>
  );
}

// Markdown output, with in-app links routed.
export function Markdown(props: { source: string; breaks?: boolean; class?: string }) {
  return <div class={`md ${props.class || ''}`} innerHTML={renderMarkdown(props.source, { breaks: props.breaks })} onClick={interceptLinks} />;
}

// ── Asking for one value ───────────────────────────────────────────────

interface PromptReq {
  title: string;
  label: string;
  body?: JSX.Element;
  placeholder?: string;
  initial?: string;
  confirm?: string;
  validate?: (v: string) => string;
  resolve: (v: string | null) => void;
}
const [prompting, setPrompting] = createSignal<PromptReq | null>(null);

export function promptText(o: Omit<PromptReq, 'resolve'>): Promise<string | null> {
  return new Promise((resolve) => setPrompting({ ...o, resolve }));
}

export function PromptHost() {
  const [value, setValue] = createSignal('');
  const [err, setErr] = createSignal('');
  const close = (v: string | null) => {
    prompting()?.resolve(v);
    setPrompting(null);
    setValue('');
    setErr('');
  };
  const submit = () => {
    const p = prompting();
    if (!p) return;
    const e = p.validate?.(value().trim()) || '';
    if (e) return setErr(e);
    close(value().trim());
  };
  return (
    <Show when={prompting()}>
      {(p) => {
        setValue(p().initial || '');
        return (
          <Dialog
            title={p().title}
            size="sm"
            onClose={() => close(null)}
            footer={
              <>
                <Button onClick={() => close(null)}>Cancel</Button>
                <Button variant="primary" onClick={submit}>
                  {p().confirm || 'OK'}
                </Button>
              </>
            }
          >
            <form
              class="stack"
              onSubmit={(e) => {
                e.preventDefault();
                submit();
              }}
            >
              <Show when={p().body}>
                <div class="confirm-body">{p().body}</div>
              </Show>
              <Field label={p().label} error={err()}>
                <input value={value()} placeholder={p().placeholder} onInput={(e) => setValue(e.currentTarget.value)} autofocus />
              </Field>
            </form>
          </Dialog>
        );
      }}
    </Show>
  );
}

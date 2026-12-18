// Dialogs that create things: tickets, epics, projects. Opened from the
// "New" menu, the sidebar, or the keyboard (c: new ticket).
import { For, Match, Show, Switch, createMemo, createSignal } from 'solid-js';
import { Priority, PRIORITIES, STATUSES, TicketStatus, api } from '../api';
import { slugify } from '../lib/format';
import { navigate } from '../lib/router';
import { toast } from '../lib/toast';
import { Button, Dialog, Field, Markdown, Segmented, Select, Skeleton, action } from '../lib/ui';
import { boardError, boardLoaded, boardSlug, epics, loadBoard, loadProjects, projectBySlug, tickets } from '../state';
import { LabelsInput } from './bits';

type Kind = 'ticket' | 'epic' | 'project';
const [open, setOpen] = createSignal<{ kind: Kind; slug?: string; epicId?: string; parentKey?: string } | null>(null);

export const openCreate = (kind: Kind, opts: { slug?: string; epicId?: string; parentKey?: string } = {}) => setOpen({ kind, ...opts });

export function CreateDialogs() {
  return (
    <Show when={open()}>
      {(o) => (
        <Switch>
          <Match when={o().kind === 'ticket'}>
            <NewTicket slug={o().slug || boardSlug()} epicId={o().epicId} parentKey={o().parentKey} onClose={() => setOpen(null)} />
          </Match>
          <Match when={o().kind === 'epic'}>
            <NewEpic slug={o().slug || boardSlug()} onClose={() => setOpen(null)} />
          </Match>
          <Match when={o().kind === 'project'}>
            <NewProject onClose={() => setOpen(null)} />
          </Match>
        </Switch>
      )}
    </Show>
  );
}

// MarkdownEditor: a textarea with a preview tab.
export function MarkdownEditor(props: { value: string; onInput: (v: string) => void; rows?: number; placeholder?: string; onSubmit?: () => void; autofocus?: boolean }) {
  const [tab, setTab] = createSignal<'write' | 'preview'>('write');
  return (
    <div class="md-editor">
      <div class="md-tabs" role="tablist">
        <button type="button" role="tab" aria-selected={tab() === 'write'} class={tab() === 'write' ? 'on' : ''} onClick={() => setTab('write')}>
          Write
        </button>
        <button type="button" role="tab" aria-selected={tab() === 'preview'} class={tab() === 'preview' ? 'on' : ''} onClick={() => setTab('preview')}>
          Preview
        </button>
        <span class="md-tabs-hint">Markdown</span>
      </div>
      <Show
        when={tab() === 'write'}
        fallback={
          <div class="md-preview">
            <Show when={props.value.trim()} fallback={<p class="muted">Nothing to preview.</p>}>
              <Markdown source={props.value} />
            </Show>
          </div>
        }
      >
        <textarea
          rows={props.rows || 8}
          value={props.value}
          placeholder={props.placeholder}
          autofocus={props.autofocus}
          onInput={(e) => props.onInput(e.currentTarget.value)}
          onKeyDown={(e) => {
            if (e.key === 'Enter' && (e.metaKey || e.ctrlKey) && props.onSubmit) {
              e.preventDefault();
              props.onSubmit();
            }
          }}
        />
      </Show>
    </div>
  );
}

const PRIORITY_OPTS = [...PRIORITIES].reverse().map((p) => ({ value: p, label: p }));

function NewTicket(props: { slug: string; epicId?: string; parentKey?: string; onClose: () => void }) {
  const [title, setTitle] = createSignal('');
  const [body, setBody] = createSignal('');
  const [status, setStatus] = createSignal<TicketStatus>('triage');
  const [priority, setPriority] = createSignal<Priority>('medium');
  const [epicId, setEpicId] = createSignal(props.epicId || '');
  const [parentKey, setParentKey] = createSignal(props.parentKey || '');
  const [labels, setLabels] = createSignal<string[]>([]);
  const project = () => projectBySlug(props.slug);
  const parentTicket = () => (parentKey() ? tickets().find((t) => t.key === parentKey()) : undefined);
  const allLabels = createMemo(() => [...new Set(tickets().flatMap((t) => t.labels))].sort());
  const openEpics = createMemo(() => epics().filter((e) => e.status === 'open'));
  const epicOptions = createMemo(() => {
    const id = epicId();
    if (!id || openEpics().some((e) => e.id === id)) return openEpics();
    const selected = epics().find((e) => e.id === id);
    return selected ? [...openEpics(), selected] : [...openEpics(), { id, project_id: '', slug: '', title: 'Selected epic', description: '', status: 'closed' as const }];
  });

  const [busy, submit] = action(async () => {
    if (!title().trim()) throw new Error('Give the ticket a title');
    const t = await api.createTicket(props.slug, {
      title: title().trim(),
      body_md: body(),
      status: status(),
      priority: priority(),
      labels: labels(),
      epic_id: epicId() || null,
      parent_key: parentKey() || undefined,
    });
    props.onClose();
    toast(`Created ${t.key}`);
    await loadBoard(props.slug, true);
    navigate(`/p/${props.slug}/t/${t.key}`);
  });

  return (
    <Dialog
      title={`New ticket in ${project()?.name || props.slug}`}
      size="lg"
      onClose={props.onClose}
      dirty={() => Boolean(title().trim() || body().trim())}
      footer={
        <>
          <span class="muted small">Ctrl+Enter to create</span>
          <Button onClick={props.onClose}>Cancel</Button>
          <Button variant="primary" busy={busy()} onClick={() => void submit()}>
            Create ticket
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
        <Show when={parentKey()}>
          <div class="parent-preset">
            <span class="muted small">Subtask of</span>
            <span class="tag parent">
              {parentKey()}
              <Show when={parentTicket()}>{(p) => <span class="muted"> — {p().title}</span>}</Show>
            </span>
            <button type="button" class="link" onClick={() => setParentKey('')}>
              Not a subtask
            </button>
          </div>
        </Show>
        <Field label="Title">
          <input value={title()} onInput={(e) => setTitle(e.currentTarget.value)} placeholder="What should be true when this is done?" autofocus required />
        </Field>
        <Field group label="Description" hint="Context, acceptance criteria, constraints. Agents work from this, so say what done looks like.">
          <MarkdownEditor value={body()} onInput={setBody} rows={9} onSubmit={() => void submit()} />
        </Field>
        <div class="grid-2">
          <Field label="Status" hint={STATUSES.find((s) => s.id === status())?.hint}>
            <select value={status()} onChange={(e) => setStatus(e.currentTarget.value as TicketStatus)}>
              <For each={STATUSES.filter((s) => ['triage', 'backlog', 'ready'].includes(s.id))}>{(s) => <option value={s.id}>{s.label}</option>}</For>
            </select>
          </Field>
          <Field group label="Priority">
            <Segmented value={priority()} options={PRIORITY_OPTS} onChange={setPriority} label="Priority" />
          </Field>
          <Field label="Epic" hint={boardLoaded() && !boardError() && !openEpics().length && !epicId() ? 'This project has no open epics yet.' : undefined}>
            <Show when={boardSlug() === props.slug && (boardLoaded() || epics().length)} fallback={<Skeleton class="skeleton-control" label="Loading epics" />}>
              <Select value={epicId()} items={epicOptions()} valueOf={(e) => e.id} labelOf={(e) => e.title} onChange={setEpicId}>
                <option value="">None</option>
              </Select>
            </Show>
          </Field>
          <Field group label="Labels" hint="swarm-eligible lets foreign agents work on it">
            <LabelsInput value={labels()} onChange={setLabels} suggestions={allLabels()} />
          </Field>
        </div>
      </form>
    </Dialog>
  );
}

function NewEpic(props: { slug: string; onClose: () => void }) {
  const [title, setTitle] = createSignal('');
  const [slug, setSlug] = createSignal('');
  const [slugEdited, setSlugEdited] = createSignal(false);
  const [desc, setDesc] = createSignal('');
  const effSlug = () => (slugEdited() ? slug() : slugify(title()));

  const [busy, submit] = action(async () => {
    if (!title().trim() || !effSlug()) throw new Error('Give the epic a title');
    const ep = await api.createEpic(props.slug, { slug: effSlug(), title: title().trim(), description: desc() });
    props.onClose();
    toast(`Created epic ${ep.title}`);
    await loadBoard(props.slug, true);
    navigate(`/p/${props.slug}?epic=${ep.id}`);
  });

  return (
    <Dialog
      title="New epic"
      size="md"
      onClose={props.onClose}
      dirty={() => Boolean(title().trim() || desc().trim())}
      footer={
        <>
          <Button onClick={props.onClose}>Cancel</Button>
          <Button variant="primary" busy={busy()} onClick={() => void submit()}>
            Create epic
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
        <p class="muted">An epic groups tickets toward one larger goal.</p>
        <Field label="Title">
          <input value={title()} onInput={(e) => setTitle(e.currentTarget.value)} placeholder="Kubernetes v2" autofocus />
        </Field>
        <Field label="Slug" hint="Short id for the epic">
          <input
            value={effSlug()}
            onInput={(e) => {
              setSlugEdited(true);
              setSlug(e.currentTarget.value);
            }}
          />
        </Field>
        <Field label="Description">
          <textarea rows={4} value={desc()} onInput={(e) => setDesc(e.currentTarget.value)} />
        </Field>
      </form>
    </Dialog>
  );
}

function NewProject(props: { onClose: () => void }) {
  const [name, setName] = createSignal('');
  const [slug, setSlug] = createSignal('');
  const [prefix, setPrefix] = createSignal('');
  const [edited, setEdited] = createSignal({ slug: false, prefix: false });
  const [desc, setDesc] = createSignal('');
  const [repo, setRepo] = createSignal('');
  const [branch, setBranch] = createSignal('main');
  const effSlug = () => (edited().slug ? slug() : slugify(name()));
  const effPrefix = () =>
    edited().prefix
      ? prefix()
      : name()
          .split(/\s+/)
          .filter(Boolean)
          .map((w) => w[0])
          .join('')
          .toUpperCase()
          .replace(/[^A-Z0-9]/g, '')
          .slice(0, 6) || '';

  const [busy, submit] = action(async () => {
    if (!name().trim() || !effSlug() || !effPrefix()) throw new Error('Name, slug and key prefix are required');
    const p = await api.createProject({
      slug: effSlug(),
      key_prefix: effPrefix(),
      name: name().trim(),
      description: desc(),
    });
    if (repo().trim()) await api.updateProject(p.slug, { repo_url: repo().trim(), base_branch: branch().trim() || 'main' });
    props.onClose();
    toast(`Created ${p.name}`);
    await loadProjects();
    navigate(`/p/${p.slug}`);
  });

  return (
    <Dialog
      title="New project"
      size="md"
      onClose={props.onClose}
      dirty={() => Boolean(name().trim())}
      footer={
        <>
          <Button onClick={props.onClose}>Cancel</Button>
          <Button variant="primary" busy={busy()} onClick={() => void submit()}>
            Create project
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
        <Field label="Name">
          <input value={name()} onInput={(e) => setName(e.currentTarget.value)} placeholder="Transit Tracker" autofocus />
        </Field>
        <div class="grid-2">
          <Field label="Slug" hint="In URLs and channel names">
            <input value={effSlug()} onInput={(e) => (setEdited({ ...edited(), slug: true }), setSlug(e.currentTarget.value))} />
          </Field>
          <Field label="Ticket key prefix" hint={`Tickets are ${effPrefix() || 'KEY'}-1, ${effPrefix() || 'KEY'}-2, …`}>
            <input value={effPrefix()} onInput={(e) => (setEdited({ ...edited(), prefix: true }), setPrefix(e.currentTarget.value.toUpperCase()))} />
          </Field>
        </div>
        <Field label="Description">
          <textarea rows={3} value={desc()} onInput={(e) => setDesc(e.currentTarget.value)} />
        </Field>
        <div class="grid-2">
          <Field label="Repository" hint="Workers get a git worktree of it on herdr. Empty: runs get scratch directories.">
            <input value={repo()} onInput={(e) => setRepo(e.currentTarget.value)} placeholder="https://github.com/owner/repo.git" />
          </Field>
          <Field label="Base branch">
            <input value={branch()} onInput={(e) => setBranch(e.currentTarget.value)} />
          </Field>
        </div>
      </form>
    </Dialog>
  );
}

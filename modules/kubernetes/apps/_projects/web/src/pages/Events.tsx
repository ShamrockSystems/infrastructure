// Events (INFRA-37-I): the project's event log with filters and a live
// tail, and the event subscriptions (what runs wait on) with a cancel for
// the operator. Filters live in the URL like the board's:
//   view=subscriptions   the subscriptions table (default: the log)
//   scope=all            every project's events, not just this one's
//   type=<glob,...>      event types, e.g. github.pull_request.* or run.*
//   ticket=<KEY>         one ticket's events
//   live=0               don't tail
//   status=<s|all>       subscriptions: open (default), fired, cancelled, expired, all
import { For, Show, createSignal } from 'solid-js';
import { EventFilter } from '../api';
import { EVENT_TYPE_SUGGESTIONS, EventLog, SubscriptionsTable, useSubscriptions } from '../components/Events';
import { query, setQuery } from '../lib/router';
import { Empty, Segmented, SkeletonList } from '../lib/ui';

type View = 'log' | 'subscriptions';

export function EventsPage(props: { slug: string }) {
  const view = (): View => (query().get('view') === 'subscriptions' ? 'subscriptions' : 'log');
  return (
    <div class="page events-page">
      <div class="toolbar">
        <div class="row">
          <h1 class="page-title">Events</h1>
          <Segmented
            value={view()}
            label="View"
            onChange={(v) => setQuery({ view: v === 'log' ? '' : v })}
            options={[
              { value: 'log', label: 'Log', title: 'What happened: tickets, runs, messages, GitHub, timers' },
              { value: 'subscriptions', label: 'Subscriptions', title: 'What runs are waiting on' },
            ]}
          />
        </div>
      </div>
      <Show when={view() === 'log'} fallback={<SubscriptionsView slug={props.slug} />}>
        <LogView slug={props.slug} />
      </Show>
    </div>
  );
}

function LogView(props: { slug: string }) {
  const all = () => query().get('scope') === 'all';
  const live = () => query().get('live') !== '0';
  // Text filters apply on Enter or blur, not per keystroke: each change
  // reloads the page and restarts the tail.
  const [typeDraft, setTypeDraft] = createSignal(query().get('type') || '');
  const [ticketDraft, setTicketDraft] = createSignal(query().get('ticket') || '');
  // EventLog reloads only when the filter's values change.
  const filter = (): EventFilter => ({
    project: all() ? undefined : props.slug,
    types: query().get('type') || undefined,
    ticket: query().get('ticket') || undefined,
  });
  const applyText = () => setQuery({ type: typeDraft().trim(), ticket: ticketDraft().trim().toUpperCase() });
  const filtersOn = () => ['scope', 'type', 'ticket'].some((k) => query().get(k));

  return (
    <>
      <form
        class="filters event-filters"
        onSubmit={(e) => {
          e.preventDefault();
          applyText();
        }}
      >
        <select value={all() ? 'all' : ''} onChange={(e) => setQuery({ scope: e.currentTarget.value })} aria-label="Project">
          <option value="">This project</option>
          <option value="all">All projects</option>
        </select>
        <input
          class="search mono"
          list="event-types"
          placeholder="Type, e.g. run.* or github.*"
          value={typeDraft()}
          onInput={(e) => setTypeDraft(e.currentTarget.value)}
          onBlur={applyText}
          aria-label="Event type (comma-separated, * globs)"
        />
        <datalist id="event-types">
          <For each={EVENT_TYPE_SUGGESTIONS}>{(t) => <option value={t} />}</For>
        </datalist>
        <input
          class="search mono"
          placeholder="Ticket, e.g. INFRA-37"
          value={ticketDraft()}
          onInput={(e) => setTicketDraft(e.currentTarget.value)}
          onBlur={applyText}
          aria-label="Ticket key"
        />
        <label class="check" title="Stream new events as they happen">
          <input type="checkbox" checked={live()} onChange={(e) => setQuery({ live: e.currentTarget.checked ? '' : '0' })} />
          Live
        </label>
        <Show when={filtersOn()}>
          <button
            type="button"
            class="link"
            onClick={() => {
              setTypeDraft('');
              setTicketDraft('');
              setQuery({ scope: '', type: '', ticket: '' });
            }}
          >
            Clear filters
          </button>
        </Show>
      </form>
      <EventLog filter={filter()} live={live()} slug={props.slug} showProject={all()} />
    </>
  );
}

const STATUS_OPTIONS = [
  { value: 'open', label: 'Open' },
  { value: 'fired', label: 'Fired' },
  { value: 'expired', label: 'Expired' },
  { value: 'cancelled', label: 'Cancelled' },
  { value: 'all', label: 'All' },
];

function SubscriptionsView(props: { slug: string }) {
  const status = () => query().get('status') || 'open';
  const { subs, error, reload } = useSubscriptions(() => ({ project: props.slug, status: status() === 'all' ? undefined : status() }));
  return (
    <>
      <div class="filters">
        <Segmented value={status()} label="Status" onChange={(v) => setQuery({ status: v === 'open' ? '' : v })} options={STATUS_OPTIONS} />
      </div>
      <Show when={subs()} fallback={<SkeletonList rows={4} label="Loading subscriptions" />}>
        {(list) => (
          <Show
            when={list().length}
            fallback={
              <Show when={error()} fallback={<Empty title={status() === 'open' ? 'Nothing is waiting' : 'No subscriptions'}>Runs wait on events with wait_for_event; orchestration triggers and server-side rules show up here too.</Empty>}>
                <Empty title="Couldn't load subscriptions">{error()}</Empty>
              </Show>
            }
          >
            <SubscriptionsTable subs={list()} slug={props.slug} onChanged={() => void reload()} />
          </Show>
        )}
      </Show>
    </>
  );
}

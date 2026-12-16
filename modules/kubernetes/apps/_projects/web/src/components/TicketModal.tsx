import { For, Show, createEffect, createSignal } from 'solid-js';
import { BOARD_COLUMNS, ChannelMessage, Ticket, TicketEvent, TicketStatus, api } from '../api';
import { modelOptionLabel, models } from '../models';

interface Props {
  ticketKey: string;
  onClose: () => void;
  onUpdated: () => Promise<void>;
  onError: (msg: string) => void;
  discordEnabled: boolean;
}

export function TicketModal(props: Props) {
  const [ticket, setTicket] = createSignal<Ticket | null>(null);
  const [events, setEvents] = createSignal<TicketEvent[]>([]);
  const [messages, setMessages] = createSignal<ChannelMessage[]>([]);

  const [body, setBody] = createSignal('');
  const [prUrl, setPrUrl] = createSignal('');
  const [labelsText, setLabelsText] = createSignal('');
  const [msgText, setMsgText] = createSignal('');

  const [runBackend, setRunBackend] = createSignal('auto');
  const [runTierMin, setRunTierMin] = createSignal(1);
  const [runTrivial, setRunTrivial] = createSignal(false);
  const [runRole, setRunRole] = createSignal('worker');
  const [runPrompt, setRunPrompt] = createSignal('');

  async function load() {
    try {
      const data = await api.getTicket(props.ticketKey);
      setTicket(data.ticket);
      setEvents(data.events || []);
      setMessages(data.messages || []);
      setBody(data.ticket.body_md || '');
      setPrUrl(data.ticket.pr_url || '');
      setLabelsText((data.ticket.labels || []).join(', '));
      if (!runPrompt()) {
        setRunPrompt(
          `Implement ${data.ticket.key} ("${data.ticket.title}") as the ticket describes.\n\n` +
            `- Read get_ticket ${data.ticket.key} and its thread first: the acceptance criteria and the operator's decisions are there.\n` +
            `- Follow the repository's AGENTS.md. No deploys, no switch/apply recipes, no grant requests, no secrets in output.\n` +
            `- Verify with the relevant build or tests, then open a PR from your run's branch and finish_run pr_opened with it.\n` +
            `- If the requirements are unclear, finish_run needs_info with numbered questions instead of guessing.`,
        );
      }
    } catch (err: any) {
      props.onError(err.message);
    }
  }

  createEffect(() => {
    if (props.ticketKey) load();
  });

  async function saveChanges() {
    try {
      await api.updateTicket(props.ticketKey, {
        body_md: body(),
        pr_url: prUrl(),
        labels: labelsText().split(',').map((s) => s.trim()).filter(Boolean),
        set_labels: true,
      });
      await load();
      await props.onUpdated();
    } catch (err: any) {
      props.onError(err.message);
    }
  }

  async function moveTo(st: TicketStatus) {
    try {
      await api.transitionTicket(props.ticketKey, st, prUrl());
      await load();
      await props.onUpdated();
    } catch (err: any) {
      props.onError(err.message);
    }
  }

  async function postMsg(e: Event) {
    e.preventDefault();
    const t = ticket();
    if (!t || !msgText().trim()) return;
    try {
      await api.postMessage('ticket', t.id, msgText().trim());
      setMsgText('');
      await load();
    } catch (err: any) {
      props.onError(err.message);
    }
  }

  async function dispatchHerdr(e: Event) {
    e.preventDefault();
    const t = ticket();
    if (!t) return;
    try {
      await api.createRun({
        project: t.project_slug,
        ticket_key: t.key,
        assumed_role: runRole(),
        backend: runBackend(),
        tier_min: runBackend() === 'auto' ? runTierMin() : undefined,
        trivial: runBackend() === 'auto' ? runTrivial() : undefined,
        prompt: runPrompt(),
      });
      await load();
      await props.onUpdated();
    } catch (err: any) {
      props.onError(err.message);
    }
  }

  async function createChan() {
    try {
      await api.createTicketChannel(props.ticketKey);
      await load();
      await props.onUpdated();
    } catch (err: any) {
      props.onError(err.message);
    }
  }

  return (
    <div class="modal-backdrop" onClick={props.onClose}>
      <div class="modal" onClick={(e) => e.stopPropagation()}>
        <Show when={ticket()} fallback={<div>Loading...</div>}>
          {(t) => (
            <>
              <div class="row" style={{ 'justify-content': 'space-between' }}>
                <div>
                  <span class="card-key">{t().key}</span>
                  <h2 style={{ margin: '4px 0' }}>{t().title}</h2>
                </div>
                <div class="row">
                  <Show when={props.discordEnabled && !t().discord_channel_id}>
                    <button class="btn" onClick={createChan}>Create Discord Channel</button>
                  </Show>
                  <Show when={t().discord_channel_id}>
                    <span class="pill ok">Discord channel linked</span>
                  </Show>
                  <button class="btn" onClick={props.onClose}>Close</button>
                </div>
              </div>

              <div class="row">
                <span>Move to:</span>
                <For each={BOARD_COLUMNS}>
                  {(c) => (
                    <button
                      class={`btn ${t().status === c.id ? 'primary' : ''}`}
                      onClick={() => moveTo(c.id)}
                    >
                      {c.label}
                    </button>
                  )}
                </For>
              </div>

              <div class="grid-2">
                <div style={{ display: 'flex', 'flex-direction': 'column', gap: '10px' }}>
                  <label>Description (Markdown)</label>
                  <textarea value={body()} onInput={(e) => setBody(e.currentTarget.value)} />
                  <input placeholder="PR URL" value={prUrl()} onInput={(e) => setPrUrl(e.currentTarget.value)} />
                  <input placeholder="Labels (comma-separated)" value={labelsText()} onInput={(e) => setLabelsText(e.currentTarget.value)} />
                  <button class="btn primary" onClick={saveChanges}>Save Ticket</button>

                  <form class="panel" onSubmit={dispatchHerdr}>
                    <h4 style={{ margin: '0 0 8px' }}>Assign to herdr Session</h4>
                    <div class="row" style={{ 'margin-bottom': '8px' }}>
                      <select value={runBackend()} onChange={(e) => setRunBackend(e.currentTarget.value)}>
                        <option value="auto">auto: strongest model with budget</option>
                        <For each={models()}>{(m) => <option value={m.id}>{modelOptionLabel(m)}</option>}</For>
                      </select>
                      <Show when={runBackend() === 'auto'}>
                        <select value={String(runTierMin())} onChange={(e) => setRunTierMin(Number(e.currentTarget.value))}>
                          <option value="1">at least tier 1</option>
                          <option value="2">at least tier 2</option>
                          <option value="3">at least tier 3</option>
                          <option value="4">tier 4 only</option>
                        </select>
                        <label class="row">
                          <input type="checkbox" checked={runTrivial()} onChange={(e) => setRunTrivial(e.currentTarget.checked)} />
                          trivial
                        </label>
                      </Show>
                      <select value={runRole()} onChange={(e) => setRunRole(e.currentTarget.value)}>
                        <option value="worker">role: worker</option>
                        <option value="reviewer">role: reviewer (needs the ticket's PR)</option>
                      </select>
                    </div>
                    <textarea value={runPrompt()} onInput={(e) => setRunPrompt(e.currentTarget.value)} />
                    <button type="submit" class="btn primary" style={{ 'margin-top': '8px' }}>Queue herdr Run</button>
                  </form>
                </div>

                <div style={{ display: 'flex', 'flex-direction': 'column', gap: '10px' }}>
                  <div class="panel">
                    <h4 style={{ margin: '0 0 8px' }}>Channel Transcript (Postgres)</h4>
                    <div style={{ 'max-height': '260px', 'overflow-y': 'auto' }}>
                      <For each={messages()}>
                        {(m) => (
                          <div class="msg">
                            <div class="row" style={{ 'justify-content': 'space-between' }}>
                              <strong>{m.author_display}</strong>
                              <span class={`pill ${m.trust_tier === 'foreign' ? 'foreign' : 'ok'}`}>{m.source} · {m.trust_tier}</span>
                            </div>
                            <div style={{ 'margin-top': '4px', 'white-space': 'pre-wrap' }}>{m.content}</div>
                          </div>
                        )}
                      </For>
                    </div>
                    <form class="row" onSubmit={postMsg} style={{ 'margin-top': '8px' }}>
                      <input style={{ flex: 1 }} placeholder="Post update (synced to Discord)..." value={msgText()} onInput={(e) => setMsgText(e.currentTarget.value)} />
                      <button type="submit" class="btn primary">Send</button>
                    </form>
                  </div>

                  <div class="panel">
                    <h4 style={{ margin: '0 0 8px' }}>Audit Events</h4>
                    <div style={{ 'max-height': '180px', 'overflow-y': 'auto' }}>
                      <For each={events()}>
                        {(ev) => (
                          <div style={{ 'font-size': '12px', color: 'var(--muted)', 'margin-bottom': '6px' }}>
                            <strong>{ev.kind}</strong> by {ev.actor_display || 'system'} ({ev.assumed_role || '-'}) — {new Date(ev.created_at).toLocaleString()}
                          </div>
                        )}
                      </For>
                    </div>
                  </div>
                </div>
              </div>
            </>
          )}
        </Show>
      </div>
    </div>
  );
}

// Interactive clarification answering flow (INFRA-61): shows the waiting
// agent's questions and option choices; picking an option or typing a custom
// answer submits every question to the API, which posts the answer to the
// ticket thread and wakes the run.
import { For, Show, createEffect, createSignal, on } from 'solid-js';
import { Clarification, ClarificationAnswer, api } from '../api';
import { toast } from '../lib/toast';
import { Badge, Button, Markdown, action } from '../lib/ui';

export function ClarificationCard(props: { clarification: Clarification; onAnswered: () => void }) {
  const c = () => props.clarification;
  const [choices, setChoices] = createSignal<Record<string, string>>({});
  const [custom, setCustom] = createSignal<Record<string, string>>({});

  // Reset the draft when a different clarification arrives.
  createEffect(
    on(
      () => c().id,
      () => {
        setChoices({});
        setCustom({});
      },
      { defer: true },
    ),
  );

  const answerFor = (qid: string) => (custom()[qid] || '').trim() || choices()[qid] || '';
  const complete = () => c().questions.length > 0 && c().questions.every((q) => answerFor(q.id).length > 0);
  const isChosen = (qid: string, opt: string) => choices()[qid] === opt && !(custom()[qid] || '').trim();

  const [busy, submit] = action(async () => {
    const answers: ClarificationAnswer[] = c().questions.map((q) => ({ question_id: q.id, answer: answerFor(q.id) }));
    await api.answerClarification(c().id, answers);
    toast('Answer sent');
    props.onAnswered();
  });

  return (
    <section class="section clarification-card" aria-label={`Questions for ${c().ticket_key || 'this ticket'}`}>
      <div class="section-head">
        <div>
          <h3>Agent questions</h3>
          <span class="muted small">
            The agent is waiting for your answer · {c().questions.length === 1 ? 'one question' : `${c().questions.length} questions`}
          </span>
        </div>
        <Badge tone="warn">waiting on you</Badge>
      </div>
      <ol class="clarification-questions">
        <For each={c().questions}>
          {(q, i) => (
            <li class="clarification-question">
              <div class="clarification-prompt">
                <span class="clarification-num">{i() + 1}</span>
                <Markdown source={q.question} breaks />
              </div>
              <Show
                when={q.options && q.options.length}
                fallback={
                  <textarea
                    rows={2}
                    placeholder="Type your answer…"
                    aria-label={`Answer for question ${i() + 1}`}
                    value={custom()[q.id] || ''}
                    onInput={(e) => setCustom((m) => ({ ...m, [q.id]: e.currentTarget.value }))}
                  />
                }
              >
                <div class="clarification-options" role="radiogroup" aria-label={`Options for question ${i() + 1}`}>
                  <For each={q.options || []}>
                    {(opt) => (
                      <button
                        type="button"
                        role="radio"
                        aria-checked={isChosen(q.id, opt)}
                        class={`clarification-option ${isChosen(q.id, opt) ? 'on' : ''}`}
                        onClick={() => {
                          setCustom((m) => ({ ...m, [q.id]: '' }));
                          setChoices((m) => ({ ...m, [q.id]: opt }));
                        }}
                      >
                        {opt}
                      </button>
                    )}
                  </For>
                </div>
                <input
                  type="text"
                  class="clarification-custom"
                  placeholder="Or type a different answer…"
                  aria-label={`Custom answer for question ${i() + 1}`}
                  value={custom()[q.id] || ''}
                  onInput={(e) => {
                    const v = e.currentTarget.value;
                    setCustom((m) => ({ ...m, [q.id]: v }));
                    if (v.trim()) setChoices((m) => ({ ...m, [q.id]: '' }));
                  }}
                />
              </Show>
            </li>
          )}
        </For>
      </ol>
      <div class="row end">
        <span class="muted small">Your answer goes to the ticket thread and wakes the waiting run.</span>
        <Button variant="primary" busy={busy()} disabled={!complete()} onClick={() => void submit()}>
          Send answer
        </Button>
      </div>
    </section>
  );
}

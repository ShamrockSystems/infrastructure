// Moving a ticket between statuses, from the board (drag and drop) or the
// ticket panel. In Review needs the PR, so it's asked for when missing.
import { Ticket, TicketStatus, api, statusLabel } from '../api';
import { toast, toastError } from '../lib/toast';
import { promptText } from '../lib/ui';
import { markBoardMutation, setTickets, tickets, upsertTicket } from '../state';

export async function moveTicket(t: Ticket, to: TicketStatus): Promise<Ticket | undefined> {
  if (t.status === to) return t;
  let pr = t.pr_url || '';
  if (to === 'in_review' && !pr) {
    const v = await promptText({
      title: `Move ${t.key} to In Review`,
      label: 'Pull request URL',
      body: 'In Review means a PR is waiting for review. Which one?',
      placeholder: 'https://github.com/owner/repo/pull/123',
      confirm: 'Move',
      validate: (v) => (/^https:\/\/\S+\/pull\/\d+/.test(v) ? '' : 'A GitHub pull request URL'),
    });
    if (!v) return undefined;
    pr = v;
  }
  // Optimistic: move the card now, put it back if the server says no.
  markBoardMutation();
  const before = tickets();
  setTickets(before.map((x) => (x.id === t.id ? { ...x, status: to } : x)));
  try {
    const updated = await api.transitionTicket(t.key, to, pr);
    upsertTicket(updated);
    toast(`${t.key} → ${statusLabel(to)}`);
    return updated;
  } catch (err) {
    setTickets(before);
    toastError(err, `Couldn't move ${t.key}`);
    return undefined;
  }
}

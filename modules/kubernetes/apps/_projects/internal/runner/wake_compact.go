package runner

// Compaction on wake (INFRA-37-D).
//
// A parked run's prompt cache expires while it waits: Anthropic's and
// Antigravity's after about 5 minutes, DeepSeek's after about 30, and
// Strata's llama.cpp slot is reused by the next request at once. The wake
// turn then re-reads the whole context uncached, which costs quota on the
// subscriptions and minutes of P40 prefill on Strata. pi-vcc (installed in
// herdr's pi with overrideDefaultCompaction) compacts without a model call,
// deterministically, to a few percent of the context, and the agent gets
// the details back with its vcc_recall tool.
//
// The rule (the operator's, 2026-12-17): compact only on wake, and only when
//   - the backend runs pi (qwen, local, go and pi specs; claude and agy runs
//     have no /pi-vcc and are skipped with a note in the log);
//   - the run waited longer than its model's catalog cache_ttl (sent by the
//     server with the run; a model without one is never compacted). A wait
//     that ends inside the TTL keeps its warm cache, which is why this is
//     done on wake rather than when parking;
//   - its context, from the pi observer's snapshot, is at least
//     WakeCompactMinTokens (default 20K): below that a re-read is cheap and
//     pi-vcc would answer "Nothing to compact yet" anyway.
//
// Cold parking (INFRA-37-J) is the other compaction point: it must compact
// before exiting pi so the session left on disk is small. That compaction
// sets cold_compacted, and the first wake after it skips this rule and only
// appends the vcc_recall note.
//
// Then the runner sends `/pi-vcc keep:1`, waits for pi to go idle (with a
// timeout), and sends the wake with a line pointing at vcc_recall. Two
// sends rather than `/pi-vcc keep:1 <wake>` so a long or multi-line wake
// can't break the slash command's argument parsing.
//
// Checked live on herdr with pi 1.6.0 and pi-vcc 0.13.1 (2026-12-18): an
// `hc send <t> "/pi-vcc keep:1"` from outside any hc terminal (as the
// runner's systemd unit is) runs the command; the compaction entry lands
// in the session within ~250 ms, before `hc send` returns, and the wake
// sent after `hc wait` follows it (a 242K-token context went to ~8K). Sent
// from inside an hc terminal, hc wraps the text in an <hc from=...> tag and
// pi passes it to the model as a plain message instead.

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/runner/observe"
)

// piVCCCommand compacts everything but the last user turn.
const piVCCCommand = "/pi-vcc keep:1"

// wakeRecallNote is appended to a wake delivered after compaction.
const wakeRecallNote = " (While you waited, the runner compacted your context with pi-vcc; use the vcc_recall tool to look up earlier details you need.)"

const (
	defaultWakeCompactMinTokens = 20000
	defaultWakeCompactTimeout   = 60 * time.Second
)

func (r *Runner) wakeCompactMinTokens() int64 {
	if r.cfg.WakeCompactMinTokens > 0 {
		return int64(r.cfg.WakeCompactMinTokens)
	}
	return defaultWakeCompactMinTokens
}

func (r *Runner) wakeCompactTimeout() time.Duration {
	if r.cfg.WakeCompactTimeout > 0 {
		return r.cfg.WakeCompactTimeout
	}
	return defaultWakeCompactTimeout
}

// noteWaitStart remembers when a run's current wait began, from the
// server's wait_started_at (heartbeats and claims). It is sticky: the
// server clears wait_started_at when the wake lands, possibly before the
// runner claims the wake, so the start is kept until the wake claim reads
// it (takeWaited). Callers hold r.mu.
func noteWaitStart(a *activeRun, started *time.Time) {
	if started != nil && !started.IsZero() {
		a.parkedAt = *started
	}
}

// takeWaited records, at a wake claim, how long the run's last wait lasted
// and clears the remembered start. Without a remembered start (a wait the
// runner never saw: shorter than a heartbeat), it falls back to the growth
// of the server's waited_seconds. Callers hold r.mu.
func takeWaited(a *activeRun, claimed model.AgentRun, now time.Time) {
	var waited time.Duration
	switch {
	case !a.parkedAt.IsZero():
		waited = now.Sub(a.parkedAt)
	case claimed.WaitedSeconds > a.run.WaitedSeconds:
		waited = time.Duration(claimed.WaitedSeconds-a.run.WaitedSeconds) * time.Second
	}
	if waited < 0 {
		waited = 0
	}
	a.parkedAt = time.Time{}
	a.wakeWaited = waited
	a.wakeClaimed = true
}

// wakeCompaction decides whether to compact a run before delivering its
// wake, and says why not when it doesn't.
func wakeCompaction(backend string, cacheTTLSeconds *int64, waited time.Duration, claimed bool, contextTokens, minTokens int64) (bool, string) {
	if cli := observe.CLIForBackend(backend); cli != "pi" {
		return false, fmt.Sprintf("backend %q does not run pi (no /pi-vcc)", backend)
	}
	if !claimed {
		return false, "the run was not parked (woken while it worked)"
	}
	if cacheTTLSeconds == nil {
		return false, fmt.Sprintf("no cache_ttl in the catalog for backend %q", backend)
	}
	ttl := time.Duration(*cacheTTLSeconds) * time.Second
	if waited <= ttl {
		return false, fmt.Sprintf("waited %s, within cache_ttl %s", waited.Round(time.Second), ttl)
	}
	if contextTokens <= 0 {
		return false, "context size unknown"
	}
	if contextTokens < minTokens {
		return false, fmt.Sprintf("context %d tokens, below %d", contextTokens, minTokens)
	}
	return true, fmt.Sprintf("waited %s (cache_ttl %s), context %d tokens", waited.Round(time.Second), ttl, contextTokens)
}

// deliverWake sends a wake steering message, compacting the context first
// when wakeCompaction says so. A failed compaction never holds the wake
// back: it is delivered either way, and the note about vcc_recall only when
// /pi-vcc was sent.
func (r *Runner) deliverWake(ctx context.Context, ar *activeRun, text string) error {
	r.mu.Lock()
	backend, ttl := ar.run.Backend, ar.run.CacheTTLSeconds
	waited, claimed := ar.wakeWaited, ar.wakeClaimed
	ar.wakeWaited, ar.wakeClaimed = 0, false
	tokens := ar.activity.Counters.ContextTokens
	addr := ar.hcAddr
	coldCompacted := ar.coldCompacted
	ar.coldCompacted = false
	r.mu.Unlock()

	// Cold parking already compacted the context before exiting pi
	// (INFRA-37-J): don't run /pi-vcc a second time on the first wake, just
	// carry the vcc_recall note.
	if coldCompacted {
		slog.Info("runner: wake after cold-park compaction", "run_id", ar.run.ID)
		return r.hc.Send(ctx, addr, text+wakeRecallNote)
	}

	compact, why := wakeCompaction(backend, ttl, waited, claimed, tokens, r.wakeCompactMinTokens())
	if !compact {
		slog.Info("runner: wake without compaction", "run_id", ar.run.ID, "reason", why)
		return r.hc.Send(ctx, addr, text)
	}
	slog.Info("runner: compacting before wake", "run_id", ar.run.ID, "reason", why)
	if err := r.hc.Send(ctx, addr, piVCCCommand); err != nil {
		slog.Warn("runner: /pi-vcc send failed; waking without compaction", "run_id", ar.run.ID, "err", err)
		return r.hc.Send(ctx, addr, text)
	}
	if err := r.hc.Wait(ctx, addr, int(r.wakeCompactTimeout()/time.Second)); err != nil {
		// Send the wake anyway: holding it back would strand the run.
		slog.Warn("runner: waiting for /pi-vcc timed out or failed", "run_id", ar.run.ID, "err", err)
	}
	return r.hc.Send(ctx, addr, text+wakeRecallNote)
}

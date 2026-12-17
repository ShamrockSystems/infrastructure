export interface WaitOptions {
	delayMs: number;
	signal?: AbortSignal;
	shouldStop?: () => boolean;
	onTick?: (remainingMs: number) => void;
	nowFn?: () => number;
}

const POLL_INTERVAL_MS = 500;
const COARSE_TICK_MS = 10_000;
const FINE_TICK_THRESHOLD_MS = 60_000;

/**
 * Interruptible countdown wait that checks `shouldStop()` and `signal` every
 * 500ms, avoiding Node's 32-bit timer limit and delivering periodic UI ticks.
 */
export function waitWithCountdown(options: WaitOptions): Promise<boolean> {
	const nowFn = options.nowFn ?? Date.now;
	const { delayMs, signal, shouldStop, onTick } = options;
	if (signal?.aborted || shouldStop?.()) return Promise.resolve(false);
	if (!Number.isFinite(delayMs) || delayMs <= 0) return Promise.resolve(true);

	return new Promise((resolve) => {
		const deadline = nowFn() + delayMs;
		let timer: ReturnType<typeof setTimeout> | undefined;
		let lastTickAt = -Infinity;
		let lastTickRemaining = Infinity;

		const finish = (completed: boolean) => {
			if (timer !== undefined) clearTimeout(timer);
			signal?.removeEventListener("abort", onAbort);
			resolve(completed);
		};

		const onAbort = () => finish(false);

		const maybeTick = (now: number, remaining: number) => {
			if (!onTick) return;
			const interval = remaining < FINE_TICK_THRESHOLD_MS ? 1_000 : COARSE_TICK_MS;
			if (now - lastTickAt >= interval || lastTickRemaining - remaining >= interval) {
				lastTickAt = now;
				lastTickRemaining = remaining;
				onTick(remaining);
			}
		};

		const tick = () => {
			if (signal?.aborted || shouldStop?.()) return finish(false);
			const now = nowFn();
			const remaining = deadline - now;
			if (remaining <= 0) return finish(true);
			maybeTick(now, remaining);
			timer = setTimeout(tick, Math.min(remaining, POLL_INTERVAL_MS));
		};

		signal?.addEventListener("abort", onAbort, { once: true });
		tick();
	});
}

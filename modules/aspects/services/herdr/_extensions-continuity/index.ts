import { isContextOverflow, isRetryableAssistantError, type AssistantMessage } from "@earendil-works/pi-ai";
import type {
	AgentBeforeSettleEvent,
	BoundaryResult,
	ExtensionAPI,
	ExtensionContext,
	SessionBoundaryDraft,
	TurnEndEvent,
} from "@earendil-works/pi-coding-agent";
import { classifyTurn, usesStreamBudget, type TurnClassification } from "./lib/classifier.ts";
import {
	DEFAULT_MAX_WAIT_MS,
	RESET_SAFETY_BUFFER_MS,
	formatClockTime,
	formatDurationMs,
	parseDurationFlag,
	parseResponseLimitHint,
	type ResponseLimitHint,
} from "./lib/reset-time.ts";
import {
	formatQuotaSummary,
	probeAllConfiguredQuotas,
	probeProviderQuota,
	supportsQuotaProbe,
	type ProbeDeps,
	type ProviderQuotaSnapshot,
	type QuotaProbeContext,
	type QuotaProbeModel,
} from "./lib/usage-probe.ts";
import { waitWithCountdown } from "./lib/wait.ts";

export interface ContinuityOptions {
	enabled: boolean;
	maxResumes: number;
	maxWaitMs: number;
	streamRetries: number;
	unknownRetries: number;
	toolTail: boolean;
}

const DEFAULT_MAX_RESUMES = 24;
const DEFAULT_STREAM_RETRIES = 12;
const DEFAULT_UNKNOWN_RETRIES = 2;
const MAX_CONSECUTIVE_COOLDOWNS = 4;
const MAX_CONSECUTIVE_TRUNCATIONS = 8;
const USAGE_POLL_WINDOW_MS = 5 * 60 * 60_000 + 20 * 60_000;
const USAGE_POLL_STEPS_MS = [120_000, 300_000, 600_000] as const;
const MAX_SKEW_RECHECK_MS = 120_000;

const LEGACY_CONTINUITY_TYPES = new Set(["pi-continuity", "pi-continuity-checkpoint"]);
const RECOVERY_META_TYPE = "continuity-recovery";
const LENGTH_CONTINUE_TYPE = "continuity-continue";
const STATUS_KEY = "continuity";

// Optional test overrides for deterministic fast in-memory AgentSession tests.
const PROBE_OVERRIDE_KEY = Symbol.for("pi-continuity:probeOverride");
const SAFETY_BUFFER_OVERRIDE_KEY = Symbol.for("pi-continuity:safetyBufferMs");
const CAPACITY_DELAY_OVERRIDE_KEY = Symbol.for("pi-continuity:capacityDelayMs");

type ProbeFn = (
	provider: string | undefined,
	model: QuotaProbeModel | undefined,
	ctx: QuotaProbeContext | undefined,
	signal?: AbortSignal,
	deps?: ProbeDeps,
) => Promise<ProviderQuotaSnapshot | undefined>;

type BoundaryEvent = TurnEndEvent | AgentBeforeSettleEvent;

interface ActiveTurn {
	message: AssistantMessage;
	entryId: string;
	toolResultIds: string[];
	classification: TurnClassification;
	hint?: ResponseLimitHint;
	resumed: boolean;
	readyToResume: boolean;
	recordedInTurnEnd?: boolean;
	isUsagePoll?: boolean;
	interruptedByInput: boolean;
}

interface PendingWait {
	controller: AbortController;
	targetAtMs: number;
	label: string;
}

class RecoveryBudget {
	total = 0;
	consecutiveStreams = 0;
	consecutiveUnknowns = 0;
	consecutiveCooldowns = 0;
	consecutiveTruncations = 0;
	counts = {
		cooldown: 0,
		"usage-limit": 0,
		"stream-error": 0,
		"rate-limit-transient": 0,
		"empty-response": 0,
		"unknown-error": 0,
		truncation: 0,
		"tool-tail": 0,
	};

	resetConsecutive(): void {
		this.consecutiveStreams = 0;
		this.consecutiveUnknowns = 0;
		this.consecutiveCooldowns = 0;
		this.consecutiveTruncations = 0;
	}

	canTotal(options: ContinuityOptions): boolean {
		return options.enabled && this.total < options.maxResumes;
	}

	canResumeStream(kind: TurnClassification["kind"], options: ContinuityOptions): boolean {
		if (!this.canTotal(options)) return false;
		if (kind === "unknown-error" && this.consecutiveUnknowns >= options.unknownRetries) return false;
		return !usesStreamBudget(kind) || this.consecutiveStreams < options.streamRetries;
	}

	canResumeCooldown(options: ContinuityOptions): boolean {
		return this.canTotal(options) && this.consecutiveCooldowns < MAX_CONSECUTIVE_COOLDOWNS;
	}

	canResumeTruncation(options: ContinuityOptions): boolean {
		return this.canTotal(options) && this.consecutiveTruncations < MAX_CONSECUTIVE_TRUNCATIONS;
	}

	record(kind: keyof RecoveryBudget["counts"]): void {
		this.total++;
		this.counts[kind]++;
		if (usesStreamBudget(kind)) {
			this.consecutiveStreams++;
			if (kind === "unknown-error") this.consecutiveUnknowns++;
		} else if (kind === "cooldown") {
			this.consecutiveCooldowns++;
		} else if (kind === "truncation") {
			this.consecutiveTruncations++;
		}
	}
}

function parseBooleanFlag(value: boolean | string | undefined, name: string, fallback: boolean): boolean {
	if (value === undefined) return fallback;
	if (typeof value === "boolean") return value;
	if (value === "true" || value === "false") return value === "true";
	throw new Error(`--${name} must be true or false.`);
}

function parseCountFlag(value: boolean | string | undefined, name: string, fallback: number, unlimited = false): number {
	if (value === undefined) return fallback;
	if (unlimited && value === "unlimited") return Infinity;
	if (typeof value !== "string" || !/^\d+$/.test(value) || !Number.isSafeInteger(Number(value))) {
		throw new Error(`--${name} must be a non-negative integer${unlimited ? " or unlimited" : ""}.`);
	}
	return Number(value);
}

function streamBackoffMs(consecutiveFailures: number): number {
	if (consecutiveFailures < 3) return 5_000;
	if (consecutiveFailures < 6) return 10_000;
	return 15_000;
}

export default function continuityExtension(pi: ExtensionAPI): void {
	let options: ContinuityOptions = {
		enabled: true,
		maxResumes: DEFAULT_MAX_RESUMES,
		maxWaitMs: DEFAULT_MAX_WAIT_MS,
		streamRetries: DEFAULT_STREAM_RETRIES,
		unknownRetries: DEFAULT_UNKNOWN_RETRIES,
		toolTail: true,
	};
	let configurationValid = false;
	let budget = new RecoveryBudget();
	let requestId = 0;
	let nativeRetriesConsumed = 0;
	let currentResponseHint: ResponseLimitHint | undefined;
	let activeTurn: ActiveTurn | undefined;
	let activeWait: PendingWait | undefined;
	let warnedBudgetExhausted = false;
	let warnedCooldownTooLong = false;

	pi.registerFlag("continuity", {
		type: "string",
		default: "true",
		description: "Enable automatic turn continuity and cooldown recovery (true|false)",
	});
	pi.registerFlag("continuity-max-resumes", {
		type: "string",
		default: String(DEFAULT_MAX_RESUMES),
		description: "Maximum extension continuations per user request (integer or unlimited)",
	});
	pi.registerFlag("continuity-max-wait", {
		type: "string",
		default: "8h",
		description: "Maximum provider rate-limit cooldown to wait automatically (e.g. 30m, 8h, 12h, or unlimited)",
	});
	pi.registerFlag("continuity-stream-retries", {
		type: "string",
		default: String(DEFAULT_STREAM_RETRIES),
		description: "Consecutive stream/empty/unknown fallback attempts after native retries (0 disables)",
	});
	pi.registerFlag("continuity-unknown-retries", {
		type: "string",
		default: String(DEFAULT_UNKNOWN_RETRIES),
		description: "Consecutive unknown-error fallback attempts (0 disables)",
	});
	pi.registerFlag("continuity-tool-tail", {
		type: "string",
		default: "true",
		description: "Continue settled tool-call endings when no user reply follows (true|false)",
	});

	function clearWaitUI(ctx: ExtensionContext): void {
		if (ctx.hasUI) {
			ctx.ui.setWorkingMessage(undefined);
			ctx.ui.setStatus(STATUS_KEY, undefined);
		}
	}

	function resetRequest(ctx: ExtensionContext, advanceRequestId = true): void {
		activeWait?.controller.abort();
		activeWait = undefined;
		if (advanceRequestId) requestId++;
		budget = new RecoveryBudget();
		nativeRetriesConsumed = 0;
		currentResponseHint = undefined;
		activeTurn = undefined;
		warnedBudgetExhausted = false;
		warnedCooldownTooLong = false;
		clearWaitUI(ctx);
	}

	function getProbeFn(): ProbeFn {
		const override = (globalThis as Record<symbol, unknown>)[PROBE_OVERRIDE_KEY];
		return typeof override === "function" ? (override as ProbeFn) : probeProviderQuota;
	}

	function getSafetyBufferMs(): number {
		const override = (globalThis as Record<symbol, unknown>)[SAFETY_BUFFER_OVERRIDE_KEY];
		return typeof override === "number" && Number.isFinite(override) && override >= 0
			? override
			: RESET_SAFETY_BUFFER_MS;
	}

	function getCapacityDelayMs(): number {
		const override = (globalThis as Record<symbol, unknown>)[CAPACITY_DELAY_OVERRIDE_KEY];
		return typeof override === "number" && Number.isFinite(override) && override > 0
			? override
			: 15_000;
	}

	function safeRetrySettings(): { enabled: boolean; maxRetries: number } {
		try {
			const retry = pi.getSettings().retry;
			return {
				enabled: retry?.enabled ?? true,
				maxRetries: retry?.maxRetries ?? 3,
			};
		} catch {
			return { enabled: true, maxRetries: 3 };
		}
	}

	function hasQueuedWork(event: BoundaryEvent, ctx: ExtensionContext): boolean {
		return event.context.pendingMessages.length > 0 || ctx.hasPendingMessages();
	}

	function hasOtherWork(event: BoundaryEvent, ctx: ExtensionContext): boolean {
		return event.continue || hasQueuedWork(event, ctx);
	}

	function projectedAssistant(event: BoundaryEvent, entryId: string): AssistantMessage | undefined {
		return event.context.contextEntries
			.find((entry) => entry.sourceEntry.id === entryId)
			?.messages.find((message): message is AssistantMessage => message.role === "assistant");
	}

	function omitTargets(entries: SessionBoundaryDraft[], event: BoundaryEvent, targetIds: string[]): SessionBoundaryDraft[] {
		const active = new Set(
			event.context.contextEntries.filter((entry) => entry.messages.length > 0).map((entry) => entry.sourceEntry.id),
		);
		const omissions = [...new Set(targetIds)]
			.filter((id) => active.has(id))
			.map((targetId): SessionBoundaryDraft => ({ type: "context_edit", targetId, replacement: null }));
		return [...entries, ...omissions];
	}

	function warnExhausted(reason: string, ctx: ExtensionContext): void {
		if (warnedBudgetExhausted) return;
		warnedBudgetExhausted = true;
		if (ctx.hasUI) ctx.ui.notify(`continuity: ${reason}. Inspect the session before continuing.`, "warning");
		if (ctx.mode === "tui") ctx.ui.setStatus(STATUS_KEY, `continuity: ${reason}`);
	}

	async function waitWithStatus(
		turn: ActiveTurn,
		delayMs: number,
		label: string,
		ctx: ExtensionContext,
	): Promise<boolean> {
		const controller = new AbortController();
		const targetAtMs = Date.now() + delayMs;
		const pending: PendingWait = { controller, targetAtMs, label };
		activeWait = pending;
		const targetClock = formatClockTime(targetAtMs);
		const signal = ctx.signal ? AbortSignal.any([controller.signal, ctx.signal]) : controller.signal;

		const renderWait = (remainingMs: number) => {
			if (activeWait !== pending) return;
			const remStr = formatDurationMs(remainingMs);
			if (ctx.hasUI) {
				if (delayMs >= 30_000) {
					ctx.ui.setWorkingMessage(`${label} — resets ~${targetClock} (${remStr} left, Esc or type to cancel)`);
				} else {
					ctx.ui.setWorkingMessage(`${label} (${remStr} left)`);
				}
				ctx.ui.setStatus(STATUS_KEY, `continuity: ${label} (${remStr})`);
			}
		};

		renderWait(delayMs);
		const completed = await waitWithCountdown({
			delayMs,
			signal,
			shouldStop: () => activeTurn !== turn || !options.enabled || ctx.hasPendingMessages() || turn.interruptedByInput,
			onTick: renderWait,
		});

		if (activeWait === pending) {
			activeWait = undefined;
			clearWaitUI(ctx);
		}
		return completed;
	}

	async function runCooldownWait(
		turn: ActiveTurn,
		delayMs: number,
		label: string,
		ctx: ExtensionContext,
	): Promise<boolean> {
		if (delayMs > options.maxWaitMs) {
			if (!warnedCooldownTooLong) {
				warnedCooldownTooLong = true;
				if (ctx.hasUI) {
					ctx.ui.notify(
						`continuity: ${label} resets in ${formatDurationMs(delayMs)}, exceeding max wait (${formatDurationMs(options.maxWaitMs)}).`,
						"warning",
					);
				}
			}
			return false;
		}

		if (delayMs >= 30_000 && ctx.hasUI) {
			ctx.ui.notify(
				`continuity: ${label} limit hit; waiting ${formatDurationMs(delayMs)} (until ~${formatClockTime(Date.now() + delayMs)}) before continuing.`,
				"warning",
			);
		}

		const completed = await waitWithStatus(turn, delayMs, `waiting for ${label}`, ctx);
		if (!completed || activeTurn !== turn || ctx.signal?.aborted || !options.enabled) return false;

		// If this was a long wait and the provider supports zero-token quota probing,
		// verify the window actually reset before firing a prompt (guards against minor clock skew).
		const probeFn = getProbeFn();
		if (delayMs >= 30_000 && supportsQuotaProbe(turn.message.provider)) {
			const skewDeadline = Date.now() + MAX_SKEW_RECHECK_MS;
			for (let check = 0; check < 3; check++) {
				const snap = await probeFn(turn.message.provider, ctx.model, ctx, ctx.signal).catch(() => undefined);
				if (!snap || snap.status !== "exhausted") break;
				const remainingSkew =
					snap.resetAtMs !== undefined ? Math.max(0, snap.resetAtMs - Date.now()) + 5_000 : 15_000;
				if (Date.now() + remainingSkew > skewDeadline) break;
				const skewOk = await waitWithStatus(turn, remainingSkew, `verifying ${label} reset`, ctx);
				if (!skewOk || activeTurn !== turn || ctx.signal?.aborted || !options.enabled) return false;
			}
		}

		return true;
	}

	async function runUsageLimitPoll(turn: ActiveTurn, ctx: ExtensionContext): Promise<boolean> {
		if (!budget.canTotal(options) || options.maxWaitMs === 0) return false;
		const windowMs = Math.min(USAGE_POLL_WINDOW_MS, options.maxWaitMs);
		const pollDeadline = Date.now() + windowMs;
		const provider = turn.message.provider;
		const probeFn = getProbeFn();
		const canProbe = supportsQuotaProbe(provider);

		let attempt = 0;
		while (Date.now() < pollDeadline) {
			const stepDelay = USAGE_POLL_STEPS_MS[Math.min(attempt, USAGE_POLL_STEPS_MS.length - 1)]!;
			const remainingWindow = pollDeadline - Date.now();
			const waitMs = Math.min(stepDelay, remainingWindow);
			if (waitMs <= 0) break;
			attempt++;

			if (attempt === 1 && ctx.hasUI) {
				ctx.ui.notify(
					canProbe
						? `continuity: ${provider} limit reached with no reset time; probing quota periodically for up to ${formatDurationMs(windowMs)}.`
						: `continuity: ${provider} limit reached with no reset time; polling periodically for up to ${formatDurationMs(windowMs)}.`,
					"warning",
				);
			}

			const ok = await waitWithStatus(
				turn,
				waitMs,
				canProbe ? `checking ${provider} quota (#${attempt})` : `polling ${provider} limit (#${attempt})`,
				ctx,
			);
			if (!ok || activeTurn !== turn || ctx.signal?.aborted || !options.enabled) return false;

			if (!canProbe) {
				// No credential-backed probe for this provider: let Pi make 1 real probe attempt.
				turn.isUsagePoll = true;
				return true;
			}

			const snap = await probeFn(provider, ctx.model, ctx, ctx.signal).catch(() => undefined);
			if (!snap || snap.status === "available") {
				turn.isUsagePoll = true;
				return true;
			}

			// Probe returned an exact reset timestamp! Switch to a targeted cooldown wait.
			if (snap.resetAtMs !== undefined) {
				const neededMs = Math.max(0, snap.resetAtMs - Date.now()) + getSafetyBufferMs();
				if (neededMs > options.maxWaitMs) {
					if (!warnedCooldownTooLong && ctx.hasUI) {
						warnedCooldownTooLong = true;
						ctx.ui.notify(
							`continuity: ${provider} ${snap.blockingWindow?.label ?? "limit"} resets in ${formatDurationMs(neededMs)}, exceeding max wait (${formatDurationMs(options.maxWaitMs)}).`,
							"warning",
						);
					}
					return false;
				}
				turn.isUsagePoll = true;
				return runCooldownWait(turn, neededMs, `${provider} ${snap.blockingWindow?.label ?? "limit"}`, ctx);
			}
		}

		if (ctx.hasUI) {
			ctx.ui.notify(`continuity: ${provider} usage limit did not reset within ${formatDurationMs(windowMs)}; giving up.`, "warning");
		}
		return false;
	}

	pi.on("session_start", (_event, ctx) => {
		resetRequest(ctx);
		configurationValid = false;
		try {
			options = {
				enabled: parseBooleanFlag(pi.getFlag("continuity"), "continuity", true),
				toolTail: parseBooleanFlag(pi.getFlag("continuity-tool-tail"), "continuity-tool-tail", true),
				maxResumes: parseCountFlag(pi.getFlag("continuity-max-resumes"), "continuity-max-resumes", DEFAULT_MAX_RESUMES, true),
				maxWaitMs: parseDurationFlag(pi.getFlag("continuity-max-wait"), "continuity-max-wait", DEFAULT_MAX_WAIT_MS),
				streamRetries: parseCountFlag(
					pi.getFlag("continuity-stream-retries"),
					"continuity-stream-retries",
					DEFAULT_STREAM_RETRIES,
				),
				unknownRetries: parseCountFlag(
					pi.getFlag("continuity-unknown-retries"),
					"continuity-unknown-retries",
					DEFAULT_UNKNOWN_RETRIES,
				),
			};
			configurationValid = true;
		} catch (error) {
			options.enabled = false;
			throw error;
		}
	});

	pi.on("before_agent_start", (_event, ctx) => resetRequest(ctx));
	pi.on("turn_start", () => {
		currentResponseHint = undefined;
	});

	pi.on("after_provider_response", (event) => {
		const parsed = parseResponseLimitHint(event.status, event.headers);
		if (parsed) currentResponseHint = parsed;
	});

	pi.on("input", () => {
		if (activeWait && activeTurn) activeTurn.interruptedByInput = true;
		activeWait?.controller.abort();
	});

	pi.on("message_start", (event, ctx) => {
		if (event.message.role === "user") {
			const queuedDuringRun = !ctx.isIdle() && activeTurn !== undefined;
			resetRequest(ctx, !queuedDuringRun);
		}
	});

	pi.on("context", (event) => {
		const droppedToolCallIds = new Set<string>();
		const dropFailed = options.enabled && options.maxResumes > 0;
		const filtered = event.messages.filter((message) => {
			if (message.role === "custom" && LEGACY_CONTINUITY_TYPES.has(message.customType)) {
				return false;
			}
			if (dropFailed && message.role === "assistant") {
				if (message.stopReason === "error" || message.stopReason === "aborted") {
					if (Array.isArray(message.content)) {
						for (const block of message.content) {
							if (block && typeof block === "object" && block.type === "toolCall" && typeof block.id === "string") {
								droppedToolCallIds.add(block.id);
							}
						}
					}
					return false;
				}
			}
			if (dropFailed && message.role === "toolResult" && droppedToolCallIds.has(message.toolCallId)) {
				return false;
			}
			return true;
		});
		return filtered.length !== event.messages.length ? { messages: filtered } : undefined;
	});

	pi.on("session_tree", (_event, ctx) => resetRequest(ctx));
	pi.on("session_shutdown", (_event, ctx) => resetRequest(ctx));
	pi.on("agent_settled", (_event, ctx) => {
		activeWait?.controller.abort();
		activeWait = undefined;
		activeTurn = undefined;
		clearWaitUI(ctx);
	});

	pi.on("turn_end", async (event, ctx) => {
		if (event.message.role !== "assistant") return;
		const projected = projectedAssistant(event, event.messageEntryId) ?? (event.message as AssistantMessage);
		const hint = currentResponseHint;
		currentResponseHint = undefined;

		const classification = classifyTurn(
			projected,
			ctx.model?.contextWindow ?? 0,
			{ isContextOverflow, isRetryableAssistantError },
			hint,
		);

		const turn: ActiveTurn = {
			message: projected,
			entryId: event.messageEntryId,
			toolResultIds: event.toolResultEntryIds,
			classification,
			hint,
			resumed: false,
			readyToResume: false,
			interruptedByInput: false,
		};
		activeTurn = turn;

		if (event.outcome === "aborted" || ctx.signal?.aborted || !options.enabled) return;

		if (classification.kind === "none") {
			budget.resetConsecutive();
			nativeRetriesConsumed = 0;
			warnedCooldownTooLong = false;
			return;
		}

		if (classification.kind === "tool-tail") {
			if (event.toolResults.length > 0) budget.resetConsecutive();
			nativeRetriesConsumed = 0;
			return;
		}

		if (classification.kind === "permanent" || classification.kind === "truncation") {
			nativeRetriesConsumed = 0;
			return;
		}

		if (classification.kind === "empty-response") {
			nativeRetriesConsumed = 0;
			if (hasOtherWork(event, ctx)) return;
			if (!budget.canResumeStream("empty-response", options)) {
				warnExhausted("empty-response recovery budget exhausted", ctx);
				return;
			}
			const delayMs = streamBackoffMs(budget.consecutiveStreams);
			turn.readyToResume = await waitWithStatus(turn, delayMs, "retrying empty response", ctx);
			return;
		}

		// Error turn handling
		const retryCfg = safeRetrySettings();
		const piWillRetry =
			retryCfg.enabled &&
			!ctx.signal?.aborted &&
			classification.retryableByPi &&
			nativeRetriesConsumed < retryCfg.maxRetries;

		if (classification.kind === "cooldown" || classification.kind === "usage-limit") {
			if (hasQueuedWork(event, ctx)) return;

			let delayMs = classification.kind === "cooldown" ? classification.delayMs : undefined;
			let label = `${projected.provider}${classification.claim ? ` (${classification.claim})` : ""}`;

			const probeFn = getProbeFn();
			if (supportsQuotaProbe(projected.provider)) {
				const snap = await probeFn(projected.provider, ctx.model, ctx, ctx.signal).catch(() => undefined);
				if (snap) {
					if (snap.status === "available") {
						// Account quota itself is NOT exhausted (e.g. transient RPM/capacity 429 on agy or already reset).
						if (delayMs === undefined || delayMs > 30_000) {
							delayMs = getCapacityDelayMs();
							label = `${projected.provider} capacity throttle`;
						}
					} else if (snap.status === "exhausted") {
						if (snap.blockingWindow) label = `${projected.provider} ${snap.blockingWindow.label}`;
						if (snap.resetAtMs !== undefined) {
							delayMs = Math.max(0, snap.resetAtMs - Date.now()) + getSafetyBufferMs();
						}
						if (snap.blockingWindow?.isMonthly && delayMs !== undefined && delayMs > options.maxWaitMs) {
							if (!warnedCooldownTooLong && ctx.hasUI) {
								warnedCooldownTooLong = true;
								ctx.ui.notify(
									`continuity: ${label} exhausted (resets in ${formatDurationMs(delayMs)}), exceeding max wait (${formatDurationMs(options.maxWaitMs)}).`,
									"warning",
								);
							}
							return;
						}
					}
				}
			}

			if (delayMs !== undefined) {
				if (!budget.canResumeCooldown(options)) {
					warnExhausted("cooldown recovery limit reached", ctx);
					return;
				}
				if (piWillRetry) nativeRetriesConsumed++;
				turn.readyToResume = await runCooldownWait(turn, delayMs, label, ctx);
				if (turn.readyToResume && piWillRetry) {
					budget.record("cooldown");
					turn.recordedInTurnEnd = true;
				}
				return;
			}

			if (piWillRetry) nativeRetriesConsumed++;
			turn.readyToResume = await runUsageLimitPoll(turn, ctx);
			if (turn.readyToResume && piWillRetry) {
				budget.record("usage-limit");
				turn.recordedInTurnEnd = true;
			}
			return;
		}

		// rate-limit-transient / stream-error / unknown-error
		if (piWillRetry) {
			nativeRetriesConsumed++;
			return;
		}
		nativeRetriesConsumed = 0;
		if (hasQueuedWork(event, ctx)) return;

		// If generic rate-limit exhausted Pi's native retries, probe credential quota before giving short backoff.
		if (classification.kind === "rate-limit-transient" && supportsQuotaProbe(projected.provider)) {
			const snap = await getProbeFn()(projected.provider, ctx.model, ctx, ctx.signal).catch(() => undefined);
			if (snap?.status === "exhausted") {
				if (!budget.canResumeCooldown(options)) {
					warnExhausted("cooldown recovery limit reached", ctx);
					return;
				}
				const label = `${projected.provider} ${snap.blockingWindow?.label ?? "limit"}`;
				if (snap.resetAtMs !== undefined) {
					const delayMs = Math.max(0, snap.resetAtMs - Date.now()) + getSafetyBufferMs();
					turn.readyToResume = await runCooldownWait(turn, delayMs, label, ctx);
				} else {
					turn.readyToResume = await runUsageLimitPoll(turn, ctx);
				}
				return;
			}
		}

		if (!budget.canResumeStream(classification.kind, options)) {
			warnExhausted(
				classification.kind === "unknown-error"
					? "unknown-error recovery budget exhausted"
					: "stream recovery budget exhausted",
				ctx,
			);
			return;
		}

		const delayMs = streamBackoffMs(budget.consecutiveStreams);
		turn.readyToResume = await waitWithStatus(turn, delayMs, `retrying ${classification.kind}`, ctx);
	});

	pi.on("agent_before_settle", (event, ctx): BoundaryResult | undefined => {
		clearWaitUI(ctx);
		const turn = activeTurn;
		if (
			!turn ||
			turn.resumed ||
			!options.enabled ||
			event.outcome === "aborted" ||
			ctx.signal?.aborted ||
			turn.interruptedByInput ||
			hasOtherWork(event, ctx)
		) {
			return;
		}

		const cls = turn.classification;
		if (cls.kind === "none" || cls.kind === "permanent") return;

		if (cls.kind === "truncation") {
			if (!budget.canResumeTruncation(options)) {
				warnExhausted("truncation recovery limit reached", ctx);
				return;
			}
			const projected = projectedAssistant(event, turn.entryId);
			if (!projected || projected.stopReason !== "length" || event.context.llmMessages.at(-1)?.role !== "assistant") {
				return;
			}
			budget.record("truncation");
			turn.resumed = true;
			const meta: SessionBoundaryDraft = {
				type: "custom",
				customType: RECOVERY_META_TYPE,
				data: { requestId, reason: "truncation", attempt: budget.total, sourceEntryId: turn.entryId },
			};
			if (!cls.hasText || cls.hasToolCall) {
				const entries = omitTargets(event.entries, event, [turn.entryId, ...turn.toolResultIds]);
				entries.push(meta);
				return { entries, continue: true };
			}
			const entries: SessionBoundaryDraft[] = [
				...event.entries,
				{
					type: "custom_message",
					customType: LENGTH_CONTINUE_TYPE,
					content:
						"Your previous response hit the output token limit. Continue directly from where you left off without repeating earlier text.",
					display: false,
				},
				meta,
			];
			return { entries, continue: true };
		}

		if (cls.kind === "tool-tail") {
			if (!options.toolTail || !budget.canTotal(options)) return;
			const projected = projectedAssistant(event, turn.entryId);
			const recheck = projected
				? classifyTurn(projected, ctx.model?.contextWindow ?? 0, { isContextOverflow, isRetryableAssistantError })
				: undefined;
			if (!recheck || recheck.kind !== "tool-tail" || event.context.llmMessages.at(-1)?.role === "user") return;
			if (!event.context.canContinue) return;
			budget.record("tool-tail");
			turn.resumed = true;
			const entries: SessionBoundaryDraft[] = [
				...event.entries,
				{
					type: "custom",
					customType: RECOVERY_META_TYPE,
					data: { requestId, reason: "tool-tail", attempt: budget.total, sourceEntryId: turn.entryId },
				},
			];
			return { entries, continue: true };
		}

		// Error or empty-response recovery
		if (!turn.readyToResume) return;

		if (!turn.recordedInTurnEnd) {
			if (cls.kind === "cooldown") {
				if (!budget.canResumeCooldown(options)) return;
				budget.record("cooldown");
			} else if (cls.kind === "usage-limit") {
				if (!budget.canTotal(options)) return;
				budget.record("usage-limit");
			} else {
				if (!budget.canResumeStream(cls.kind, options)) return;
				budget.record(cls.kind);
			}
		}

		turn.resumed = true;
		nativeRetriesConsumed = 0;
		const entries = omitTargets(event.entries, event, [turn.entryId, ...turn.toolResultIds]);
		entries.push({
			type: "custom",
			customType: RECOVERY_META_TYPE,
			data: {
				requestId,
				reason: cls.kind,
				attempt: budget.total,
				sourceEntryId: turn.entryId,
				originalStopReason: turn.message.stopReason,
			},
		});
		return { entries, continue: true };
	});

	pi.registerCommand("continuity", {
		description: "Inspect or control continuity recovery: /continuity [status|usage|on|off|cancel|max-wait <dur>]",
		handler: async (args, ctx) => {
			const trimmed = args.trim();
			const [sub = "status", rest = ""] = trimmed.split(/\s+/, 2);

			if (sub === "on" || sub === "off") {
				if (sub === "on" && !configurationValid) {
					ctx.ui.notify("continuity: invalid startup flags; fix flags and /reload.", "warning");
					return;
				}
				options.enabled = sub === "on";
				if (!options.enabled) {
					activeWait?.controller.abort();
					clearWaitUI(ctx);
				}
			} else if (sub === "cancel") {
				if (activeWait) {
					if (activeTurn) activeTurn.interruptedByInput = true;
					activeWait.controller.abort();
					clearWaitUI(ctx);
					ctx.ui.notify("continuity: cancelled active wait.", "info");
				} else {
					ctx.ui.notify("continuity: no active wait to cancel.", "info");
				}
				return;
			} else if (sub === "max-wait") {
				if (!rest) {
					ctx.ui.notify(`continuity: max-wait is ${formatDurationMs(options.maxWaitMs)}.`, "info");
					return;
				}
				try {
					options.maxWaitMs = parseDurationFlag(rest, "continuity-max-wait", DEFAULT_MAX_WAIT_MS);
					ctx.ui.notify(`continuity: max-wait set to ${formatDurationMs(options.maxWaitMs)}.`, "info");
				} catch (error) {
					ctx.ui.notify(error instanceof Error ? error.message : String(error), "warning");
				}
				return;
			} else if (sub === "usage") {
				if (ctx.hasUI) ctx.ui.notify("continuity: checking configured provider quotas...", "info");
				const snapshots = await probeAllConfiguredQuotas(ctx, ctx.signal);
				if (snapshots.length === 0) {
					ctx.ui.notify("continuity: no quota-probeable credentials found (Claude, Antigravity, OpenCode Go, Codex, Command Code).", "info");
				} else {
					ctx.ui.notify(snapshots.map((s) => formatQuotaSummary(s)).join("\n\n"), "info");
				}
				return;
			} else if (sub !== "status") {
				ctx.ui.notify("Usage: /continuity [status|usage|on|off|cancel|max-wait <30m|8h|unlimited>]", "warning");
				return;
			}

			const waitLine = activeWait
				? [`Active wait: ${activeWait.label} (${formatDurationMs(Math.max(0, activeWait.targetAtMs - Date.now()))} left, ~${formatClockTime(activeWait.targetAtMs)})`]
				: [];
			if (ctx.hasUI) {
				ctx.ui.notify(
					[
						`continuity: ${options.enabled ? "on" : "off"} | max-wait=${formatDurationMs(options.maxWaitMs)} | tool-tail=${options.toolTail ? "on" : "off"}`,
						`Request resumes: ${budget.total}/${options.maxResumes === Infinity ? "unlimited" : options.maxResumes} | consecutive streams=${budget.consecutiveStreams}/${options.streamRetries} | unknowns=${budget.consecutiveUnknowns}/${options.unknownRetries}`,
						`Counts: cooldown=${budget.counts.cooldown}, usage-limit=${budget.counts["usage-limit"]}, stream=${budget.counts["stream-error"]}, rate-limit=${budget.counts["rate-limit-transient"]}, truncation=${budget.counts.truncation}, empty=${budget.counts["empty-response"]}, unknown=${budget.counts["unknown-error"]}, tool-tail=${budget.counts["tool-tail"]}`,
						...waitLine,
					].join("\n"),
					"info",
				);
			}
		},
	});
}

import { execFile } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { promisify } from "node:util";
import { formatClockTime, formatDurationMs, parseEpochMs, parseWallClockResetEpochMs } from "./reset-time.ts";

const execFileAsync = promisify(execFile);

export interface QuotaWindow {
	id: string;
	label: string;
	usedPercent: number;
	exhausted: boolean;
	resetAtMs?: number;
	isMonthly?: boolean;
	note?: string;
}

export interface ProviderQuotaSnapshot {
	provider: string;
	status: "exhausted" | "available" | "unknown";
	source: string;
	resetAtMs?: number;
	blockingWindow?: QuotaWindow;
	windows: QuotaWindow[];
	extraUsageActive?: boolean;
}

export interface QuotaProbeModel {
	id?: string;
	name?: string;
	provider?: string;
}

export interface QuotaProbeContext {
	modelRegistry?: {
		getApiKeyForProvider?(provider: string): Promise<string | undefined>;
		isUsingOAuth?(model: any): boolean;
	};
}

export interface ProbeDeps {
	homeDir?: string;
	env?: NodeJS.ProcessEnv;
	now?: number;
	fetchFn?: typeof fetch;
	execFn?: (
		file: string,
		args: string[],
		options: { cwd?: string; env?: NodeJS.ProcessEnv; timeout?: number; maxBuffer?: number },
	) => Promise<{ stdout: string; stderr: string }>;
}

const HTTP_TIMEOUT_MS = 10_000;
const CLI_TIMEOUT_MS = 25_000;
const MAX_OUTPUT_BYTES = 1024 * 1024;

// Strip Claude Code parent markers so nested CLI invocations do not inherit a parent session.
const CLAUDE_PARENT_ENV_KEYS = [
	"CLAUDECODE",
	"CLAUDE_CODE_CHILD_SESSION",
	"CLAUDE_CODE_SESSION_ID",
	"CLAUDE_CODE_SESSION_ATTENDED",
	"CLAUDE_PID",
	"CLAUDE_EFFORT",
	"TRACEPARENT",
	"CLAUDE_CODE_INVOKED_SKILLS",
	"CLAUDE_ENV_FILE",
	"CLAUDE_CODE_ENTRYPOINT",
	"CLAUDE_AGENT_SDK_VERSION",
	"CLAUDE_CODE_EXECPATH",
	"CLAUDE_CODE_SSE_PORT",
	"CLAUDE_CODE_MESSAGING_SOCKET",
	"CLAUDE_CODE_MESSAGING_TOKEN",
];

function cleanClaudeEnv(base: NodeJS.ProcessEnv): NodeJS.ProcessEnv {
	const env: NodeJS.ProcessEnv = { ...base };
	if (base.CLAUDECODE) {
		for (const key of CLAUDE_PARENT_ENV_KEYS) delete env[key];
	}
	env.ENABLE_CLAUDEAI_MCP_SERVERS = "0";
	env.CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC = "1";
	return env;
}

async function defaultExec(
	file: string,
	args: string[],
	options: { cwd?: string; env?: NodeJS.ProcessEnv; timeout?: number; maxBuffer?: number },
): Promise<{ stdout: string; stderr: string }> {
	const result = await execFileAsync(file, args, {
		cwd: options.cwd,
		env: options.env,
		timeout: options.timeout,
		maxBuffer: options.maxBuffer ?? MAX_OUTPUT_BYTES,
		encoding: "utf8",
	});
	return { stdout: result.stdout ?? "", stderr: result.stderr ?? "" };
}

function combineSignal(signal: AbortSignal | undefined, timeoutMs: number): AbortSignal {
	const timeoutSignal = AbortSignal.timeout(timeoutMs);
	return signal ? AbortSignal.any([signal, timeoutSignal]) : timeoutSignal;
}

function readJsonFile(filePath: string): Record<string, unknown> | undefined {
	try {
		const raw = fs.readFileSync(filePath, "utf8");
		const parsed = JSON.parse(raw);
		return parsed && typeof parsed === "object" && !Array.isArray(parsed)
			? (parsed as Record<string, unknown>)
			: undefined;
	} catch {
		return undefined;
	}
}

function asObj(v: unknown): Record<string, unknown> | undefined {
	return v !== null && typeof v === "object" && !Array.isArray(v) ? (v as Record<string, unknown>) : undefined;
}

function parseIsoMs(raw: unknown): number | undefined {
	if (typeof raw !== "string" || !raw.trim()) return undefined;
	const ms = Date.parse(raw);
	return Number.isFinite(ms) ? ms : undefined;
}

function pickExhaustedWindow(windows: QuotaWindow[]): { blocking?: QuotaWindow; resetAtMs?: number } {
	const exhausted = windows.filter((w) => w.exhausted);
	if (exhausted.length === 0) return {};
	let latestReset: number | undefined;
	let blocking: QuotaWindow = exhausted[0]!;
	for (const win of exhausted) {
		if (win.resetAtMs !== undefined && (latestReset === undefined || win.resetAtMs > latestReset)) {
			latestReset = win.resetAtMs;
			blocking = win;
		}
	}
	return { blocking, resetAtMs: latestReset };
}

/** Parse Anthropic's GET /api/oauth/usage JSON payload. */
export function parseAnthropicOAuthUsagePayload(
	payload: unknown,
	provider: string,
	model?: QuotaProbeModel,
): ProviderQuotaSnapshot | undefined {
	const data = asObj(payload);
	if (!data) return undefined;

	const windows: QuotaWindow[] = [];
	const pushBucket = (id: string, label: string, raw: unknown) => {
		const bucket = asObj(raw);
		if (!bucket) return;
		const utilization = typeof bucket.utilization === "number" ? bucket.utilization : undefined;
		if (utilization === undefined) return;
		const resetAtMs = parseIsoMs(bucket.resets_at);
		windows.push({
			id,
			label,
			usedPercent: utilization,
			exhausted: utilization >= 100,
			resetAtMs,
		});
	};

	pushBucket("five_hour", "5h session", data.five_hour);
	pushBucket("seven_day", "Weekly (all)", data.seven_day);

	const modelHint = `${model?.id ?? ""} ${model?.name ?? ""}`.toLowerCase();
	if (data.seven_day_opus && (!modelHint || modelHint.includes("opus"))) {
		pushBucket("seven_day_opus", "Weekly (Opus)", data.seven_day_opus);
	}
	if (data.seven_day_sonnet && (!modelHint || modelHint.includes("sonnet"))) {
		pushBucket("seven_day_sonnet", "Weekly (Sonnet)", data.seven_day_sonnet);
	}

	if (Array.isArray(data.limits)) {
		for (const item of data.limits) {
			const lim = asObj(item);
			if (!lim) continue;
			const kind = typeof lim.kind === "string" ? lim.kind : undefined;
			const percent = typeof lim.percent === "number" ? lim.percent : undefined;
			if (!kind || percent === undefined) continue;
			if (windows.some((w) => w.id === kind || (kind === "session" && w.id === "five_hour") || (kind === "weekly_all" && w.id === "seven_day"))) {
				continue;
			}
			const exhausted = Boolean(lim.is_active && percent >= 100) || percent >= 100;
			windows.push({
				id: kind,
				label: kind,
				usedPercent: percent,
				exhausted,
				resetAtMs: parseIsoMs(lim.resets_at),
			});
		}
	}

	if (windows.length === 0) return undefined;

	const extra = asObj(data.extra_usage);
	const extraActive = Boolean(extra?.is_enabled === true && extra?.spend_limit_reached !== true);

	if (extraActive) {
		return {
			provider,
			status: "available",
			source: "anthropic-oauth-api",
			windows,
			extraUsageActive: true,
		};
	}

	const { blocking, resetAtMs } = pickExhaustedWindow(windows);
	return {
		provider,
		status: blocking ? "exhausted" : "available",
		source: "anthropic-oauth-api",
		resetAtMs,
		blockingWindow: blocking,
		windows,
		extraUsageActive: false,
	};
}

/** Parse `claude -p /usage --no-session-persistence [--output-format json]` output. */
export function parseClaudeCliUsageText(
	rawStdout: string,
	provider: string,
	model?: QuotaProbeModel,
	now = Date.now(),
): ProviderQuotaSnapshot | undefined {
	let text = rawStdout;
	try {
		const parsed = JSON.parse(rawStdout);
		if (parsed && typeof parsed === "object" && typeof parsed.result === "string") {
			text = parsed.result;
		}
	} catch {
		// Plain text stdout fallback.
	}

	const windows: QuotaWindow[] = [];
	const modelHint = `${model?.id ?? ""} ${model?.name ?? ""}`.toLowerCase();
	const lineRe = /^\s*Current (.+?):\s*(\d+(?:\.\d+)?)% used(?:\s*·\s*resets\s+(.*))?$/i;

	for (const line of text.split(/\r?\n/)) {
		const m = lineRe.exec(line);
		if (!m) continue;
		const rawLabel = m[1]!.trim();
		const usedPercent = Number(m[2]);
		if (!Number.isFinite(usedPercent)) continue;
		const resetPart = m[3]?.trim();
		const resetAtMs = resetPart ? parseWallClockResetEpochMs(`resets ${resetPart}`, now) : undefined;

		const lowerLabel = rawLabel.toLowerCase();
		const scopeMatch = /\(([^)]+)\)/.exec(lowerLabel)?.[1];
		const isModelSpecific = Boolean(scopeMatch && scopeMatch !== "all models");
		if (isModelSpecific && modelHint && scopeMatch && !modelHint.includes(scopeMatch)) {
			continue;
		}

		windows.push({
			id: lowerLabel.includes("session") ? "five_hour" : `week:${scopeMatch ?? "all"}`,
			label: rawLabel,
			usedPercent,
			exhausted: usedPercent >= 100,
			resetAtMs,
		});
	}

	if (windows.length === 0) return undefined;
	const { blocking, resetAtMs } = pickExhaustedWindow(windows);
	return {
		provider,
		status: blocking ? "exhausted" : "available",
		source: "claude-cli-usage",
		resetAtMs,
		blockingWindow: blocking,
		windows,
	};
}

/** Parse `agy --print /usage --output-format json` output. */
export function parseAgyUsageJson(rawStdout: string, model?: QuotaProbeModel): ProviderQuotaSnapshot | undefined {
	let payload: Record<string, unknown> | undefined;
	try {
		payload = asObj(JSON.parse(rawStdout));
	} catch {
		return undefined;
	}
	if (!payload) return undefined;
	const inner = payload.event !== undefined ? asObj(payload.result) : payload;
	if (!inner) return undefined;
	const command = asObj(inner.command);
	const data = asObj(command?.data) ?? asObj(inner.data);
	const groups = Array.isArray(data?.groups) ? data.groups : undefined;
	if (!groups || groups.length === 0) return undefined;

	const modelNeedle = (model?.name || model?.id || "").toLowerCase().replace(/^antigravity\//, "");
	const modelTokens = modelNeedle.split(/[\s/_-]+/).filter((t) => t.length >= 3);

	const parsedGroups = groups
		.map((g) => asObj(g))
		.filter((g): g is Record<string, unknown> => Boolean(g));

	const matchingGroups =
		parsedGroups.length > 1 && modelTokens.length > 0
			? parsedGroups.filter((g) => {
					const haystack = `${String(g.name ?? "")} ${String(g.description ?? "")}`.toLowerCase();
					return modelTokens.some((tok) => haystack.includes(tok));
				})
			: parsedGroups;
	const targetGroups = matchingGroups.length > 0 ? matchingGroups : parsedGroups;

	const windows: QuotaWindow[] = [];
	for (const group of targetGroups) {
		const groupName = typeof group.name === "string" ? group.name : "Antigravity";
		const buckets = Array.isArray(group.buckets) ? group.buckets : [];
		for (const rawBucket of buckets) {
			const b = asObj(rawBucket);
			if (!b) continue;
			const remaining =
				typeof b.remaining_fraction === "number"
					? b.remaining_fraction
					: typeof b.remainingFraction === "number"
						? b.remainingFraction
						: typeof b.remaining === "number"
							? b.remaining
							: undefined;
			if (remaining === undefined) continue;
			const clamped = Math.max(0, Math.min(1, remaining));
			const usedPercent = Math.round((1 - clamped) * 100);
			const winTag = typeof b.window === "string" ? b.window : "unknown";
			const name = typeof b.name === "string" ? b.name : winTag;
			windows.push({
				id: typeof b.id === "string" ? b.id : `${groupName}:${winTag}`,
				label: `${groupName} (${winTag})`,
				usedPercent,
				exhausted: clamped <= 0.005,
				resetAtMs: parseIsoMs(b.reset_time ?? b.resetTime),
				note: name,
			});
		}
	}

	if (windows.length === 0) return undefined;
	const { blocking, resetAtMs } = pickExhaustedWindow(windows);
	return {
		provider: "antigravity",
		status: blocking ? "exhausted" : "available",
		source: "agy-cli-usage",
		resetAtMs,
		blockingWindow: blocking,
		windows,
	};
}

/** Parse `GET https://opencode.ai/zen/go/v1/usage` JSON payload. */
export function parseOpenCodeGoUsagePayload(payload: unknown, provider = "opencode-go"): ProviderQuotaSnapshot | undefined {
	const root = asObj(payload);
	const usage = asObj(root?.usage);
	if (!usage) return undefined;

	const windows: QuotaWindow[] = [];
	for (const [key, label, isMonthly] of [
		["rolling", "5h rolling", false],
		["weekly", "Weekly", false],
		["monthly", "Monthly", true],
	] as const) {
		const w = asObj(usage[key]);
		if (!w || typeof w.percent !== "number") continue;
		const statusStr = typeof w.status === "string" ? w.status.toLowerCase() : "ok";
		const exhausted = w.percent >= 100 || (statusStr !== "ok" && statusStr !== "allowed" && statusStr !== "warning");
		windows.push({
			id: key,
			label,
			usedPercent: w.percent,
			exhausted,
			resetAtMs: parseIsoMs(w.resetsAt),
			isMonthly,
			note: statusStr !== "ok" ? statusStr : undefined,
		});
	}

	if (windows.length === 0) return undefined;
	const { blocking, resetAtMs } = pickExhaustedWindow(windows);
	return {
		provider,
		status: blocking ? "exhausted" : "available",
		source: "opencode-go-api",
		resetAtMs,
		blockingWindow: blocking,
		windows,
	};
}

/** Best-effort parser for OpenAI Codex `/wham/usage` JSON payload. */
export function parseCodexUsagePayload(payload: unknown): ProviderQuotaSnapshot | undefined {
	const root = asObj(payload);
	const rateLimit = asObj(root?.rate_limit);
	if (!rateLimit) return undefined;

	const windows: QuotaWindow[] = [];
	for (const [key, label] of [
		["primary_window", "Primary window"],
		["secondary_window", "Secondary window"],
	] as const) {
		const w = asObj(rateLimit[key]);
		if (!w) continue;
		const usedPercent = typeof w.used_percent === "number" ? w.used_percent : undefined;
		if (usedPercent === undefined) continue;
		const resetAtMs = parseEpochMs(w.reset_at !== undefined ? String(w.reset_at) : undefined);
		windows.push({
			id: key,
			label,
			usedPercent,
			exhausted: usedPercent >= 100,
			resetAtMs,
		});
	}

	if (windows.length === 0) return undefined;
	const { blocking, resetAtMs } = pickExhaustedWindow(windows);
	const limitReached = rateLimit.limit_reached === true;
	return {
		provider: "openai-codex",
		status: blocking || limitReached ? "exhausted" : "available",
		source: "codex-wham-api",
		resetAtMs,
		blockingWindow: blocking,
		windows,
	};
}

const COMMAND_CODE_API_BASE = "https://api.commandcode.ai";

// Literal env-var names hosts can pass as an unresolved credential instead of a key.
const COMMAND_CODE_PLACEHOLDER_KEYS = new Set([
	"$COMMAND_CODE_API_KEY",
	"COMMAND_CODE_API_KEY",
	"$COMMANDCODE_API_KEY",
	"COMMANDCODE_API_KEY",
]);

function usableCommandCodeKey(value: unknown): string | undefined {
	if (typeof value !== "string") return undefined;
	const trimmed = value.trim();
	if (!trimmed || COMMAND_CODE_PLACEHOLDER_KEYS.has(trimmed)) return undefined;
	return trimmed;
}

function commandCodeCredentialKey(value: unknown): string | undefined {
	if (typeof value === "string") return usableCommandCodeKey(value);
	const entry = asObj(value);
	if (!entry) return undefined;
	if (entry.type === "oauth") return usableCommandCodeKey(entry.access);
	if (entry.type === "api") return usableCommandCodeKey(entry.key);
	return usableCommandCodeKey(entry.access) ?? usableCommandCodeKey(entry.key);
}

function readCommandCodeAuthFileToken(filePath: string): string | undefined {
	const parsed = readJsonFile(filePath);
	if (!parsed) return undefined;
	return (
		usableCommandCodeKey(parsed.apiKey) ??
		commandCodeCredentialKey(parsed.commandcode) ??
		commandCodeCredentialKey(parsed["command-code"])
	);
}

async function resolveCommandCodeToken(
	ctx: QuotaProbeContext | undefined,
	deps: ProbeDeps,
): Promise<string | undefined> {
	const fromRegistry = usableCommandCodeKey(
		await ctx?.modelRegistry?.getApiKeyForProvider?.("commandcode").catch(() => undefined),
	);
	if (fromRegistry) return fromRegistry;

	const homeDir = deps.homeDir ?? os.homedir();
	return (
		readCommandCodeAuthFileToken(path.join(homeDir, ".commandcode", "auth.json")) ??
		readCommandCodeAuthFileToken(path.join(homeDir, ".pi", "agent", "auth.json"))
	);
}

function parseCommandCodeResetAtMs(raw: unknown): number | undefined {
	if (typeof raw === "number" && Number.isFinite(raw) && raw > 0) {
		return raw >= 1e11 ? Math.round(raw) : Math.round(raw * 1000);
	}
	if (typeof raw === "string" && raw.trim()) {
		const trimmed = raw.trim();
		if (/^\d+(?:\.\d+)?$/.test(trimmed)) return parseEpochMs(trimmed);
		const ms = Date.parse(trimmed);
		return Number.isFinite(ms) ? ms : undefined;
	}
	return undefined;
}

function nonNegativeNumber(value: unknown): number | undefined {
	return typeof value === "number" && Number.isFinite(value) && value >= 0 ? value : undefined;
}

type CommandCodeCreditPool = "monthly" | "purchased" | "free";

const COMMAND_CODE_DEFAULT_MODEL = "deepseek/deepseek-v4.1-flash";

// Explicit model -> credit-pool mapping for Command Code's monthly window.
// `/alpha/billing/credits` reports remaining balances per pool and
// `/alpha/usage/summary` reports billing-period spend per pool:
//   monthly   -> credits.monthlyCredits   + summary.totalMonthlyCredits
//   purchased -> credits.purchasedCredits + summary.totalPurchasedCredits (MOAT/top-ups)
//   free      -> credits.freeCredits      + summary.totalFreeCredits
// Current models:
//   - deepseek/deepseek-v4.1-flash on GOAT draws the plan monthly grant first
//     and MOAT/purchased or free credits for overflow, so all three pools
//     count toward its monthly window;
//   - free/unlimited `*:free` models cost $0 and leave every balance untouched,
//     so the account's monthly plan window still shows unchanged.
// Switching to a model funded only by a subset (for example a premium or
// MOAT-only model paid from purchased credits) only needs this mapping updated.
const COMMAND_CODE_CREDIT_POOLS_BY_MODEL: Readonly<Record<string, readonly CommandCodeCreditPool[]>> = {
	"deepseek/deepseek-v4.1-flash": ["monthly", "purchased", "free"],
	"*:free": ["monthly"],
};
const COMMAND_CODE_DEFAULT_POOLS = COMMAND_CODE_CREDIT_POOLS_BY_MODEL[COMMAND_CODE_DEFAULT_MODEL]!;

export function commandCodeCreditPools(model?: QuotaProbeModel): readonly CommandCodeCreditPool[] {
	const raw = `${model?.id ?? ""} ${model?.name ?? ""}`.trim().toLowerCase();
	if (!raw) return COMMAND_CODE_DEFAULT_POOLS;
	if (raw.includes(":free") || /(?:^|[\s/:-])free(?:\b|$)/.test(raw)) {
		return COMMAND_CODE_CREDIT_POOLS_BY_MODEL["*:free"]!;
	}
	for (const [id, pools] of Object.entries(COMMAND_CODE_CREDIT_POOLS_BY_MODEL)) {
		if (id === "*:free") continue;
		if (raw.includes(id)) return pools;
	}
	return COMMAND_CODE_DEFAULT_POOLS;
}

function buildCommandCodeUrl(path: string, params: Record<string, string | undefined>): string {
	const search = new URLSearchParams();
	for (const [key, value] of Object.entries(params)) {
		if (value) search.set(key, value);
	}
	const query = search.toString();
	return `${path}${query ? `?${query}` : ""}`;
}

export interface CommandCodeQuotaExtras {
	summary?: unknown;
	subscription?: unknown;
	model?: QuotaProbeModel;
}

/** Parse `GET /alpha/billing/credits` windowLimits and derive the monthly window when summary/subscription are given. */
export function parseCommandCodeCreditsPayload(
	payload: unknown,
	provider = "commandcode",
	extras?: CommandCodeQuotaExtras,
): ProviderQuotaSnapshot | undefined {
	const root = asObj(payload);
	const limits = asObj(root?.windowLimits);
	if (!limits && !extras) return undefined;

	const windows: QuotaWindow[] = [];
	if (limits) {
		for (const [key, id, label] of [
			["fiveHour", "fiveHour", "5h"],
			["weekly", "weekly", "Weekly"],
		] as const) {
			const w = asObj(limits[key]);
			if (!w) continue;
			const used = typeof w.used === "number" && Number.isFinite(w.used) && w.used >= 0 ? w.used : undefined;
			const cap = typeof w.cap === "number" && Number.isFinite(w.cap) && w.cap > 0 ? w.cap : undefined;
			if (used === undefined || cap === undefined) continue;
			windows.push({
				id,
				label,
				usedPercent: (used / cap) * 100,
				exhausted: used >= cap,
				resetAtMs: parseCommandCodeResetAtMs(w.resetAt),
			});
		}
	}

	if (extras?.summary !== undefined) {
		const credits = asObj(root?.credits);
		const summary = asObj(extras.summary);
		if (credits && summary) {
			const pools = commandCodeCreditPools(extras.model);
			let remaining = 0;
			let spent = 0;
			let have = false;
			const add = (remRaw: unknown, spentRaw: unknown) => {
				if (remRaw === undefined && spentRaw === undefined) return;
				const rem = nonNegativeNumber(remRaw);
				const use = nonNegativeNumber(spentRaw);
				if (rem === undefined && use === undefined) return;
				have = true;
				if (rem !== undefined) remaining += rem;
				if (use !== undefined) spent += use;
			};
			for (const pool of pools) {
				if (pool === "monthly") add(credits.monthlyCredits, summary.totalMonthlyCredits);
				else if (pool === "purchased") add(credits.purchasedCredits, summary.totalPurchasedCredits);
				else add(credits.freeCredits, summary.totalFreeCredits);
			}
			const capacity = remaining + spent;
			if (have && capacity > 0) {
				const usedPercent = (spent / capacity) * 100;
				const subData = asObj(asObj(extras.subscription)?.data);
				windows.push({
					id: "monthly",
					label: "Monthly",
					usedPercent,
					exhausted: usedPercent >= 100,
					resetAtMs: parseCommandCodeResetAtMs(subData?.currentPeriodEnd),
					isMonthly: true,
				});
			}
		}
	}

	if (windows.length === 0) return undefined;
	const { blocking, resetAtMs } = pickExhaustedWindow(windows);
	return {
		provider,
		status: blocking ? "exhausted" : "available",
		source: "commandcode-api",
		resetAtMs,
		blockingWindow: blocking,
		windows,
	};
}

function unknownCommandCodeSnapshot(provider = "commandcode"): ProviderQuotaSnapshot {
	return {
		provider,
		status: "unknown",
		source: "commandcode-api",
		windows: [],
	};
}

function parseCommandCodeOrgId(payload: unknown): string | undefined {
	const root = asObj(payload);
	const org = asObj(root?.org);
	return typeof org?.id === "string" && org.id.trim() ? org.id.trim() : undefined;
}

function parseCommandCodeSubscriptionPeriodStart(payload: unknown): string | undefined {
	const data = asObj(asObj(payload)?.data);
	const raw = data?.currentPeriodStart;
	if (typeof raw === "string" && raw.trim()) return raw.trim();
	if (typeof raw === "number" && Number.isFinite(raw) && raw > 0) return String(raw);
	return undefined;
}

async function probeCommandCodeQuota(
	ctx: QuotaProbeContext | undefined,
	model: QuotaProbeModel | undefined,
	signal: AbortSignal | undefined,
	deps: ProbeDeps,
): Promise<ProviderQuotaSnapshot | undefined> {
	const token = await resolveCommandCodeToken(ctx, deps);
	if (!token) return undefined;
	const fetchFn = deps.fetchFn ?? fetch;
	const headers = {
		Authorization: `Bearer ${token}`,
		Accept: "application/json",
	};

	try {
		const whoamiRes = await fetchFn(`${COMMAND_CODE_API_BASE}/alpha/whoami`, {
			method: "GET",
			headers,
			signal: combineSignal(signal, HTTP_TIMEOUT_MS),
		});
		if (!whoamiRes.ok) return unknownCommandCodeSnapshot();
		// A personal account has no org (org: null); query without orgId like the provider.
		const orgId = parseCommandCodeOrgId(await whoamiRes.json());

		const creditsUrl = buildCommandCodeUrl(`${COMMAND_CODE_API_BASE}/alpha/billing/credits`, { orgId });
		const creditsRes = await fetchFn(creditsUrl, {
			method: "GET",
			headers,
			signal: combineSignal(signal, HTTP_TIMEOUT_MS),
		});
		if (!creditsRes.ok) return unknownCommandCodeSnapshot();
		const creditsJson = await creditsRes.json();

		// Monthly enrichment is best-effort; failing subscription/summary calls
		// leave the 5h/weekly windows from credits intact.
		const optionalJson = async (url: string): Promise<unknown> => {
			try {
				const res = await fetchFn(url, {
					method: "GET",
					headers,
					signal: combineSignal(signal, HTTP_TIMEOUT_MS),
				});
				return res.ok ? await res.json() : undefined;
			} catch {
				if (signal?.aborted) throw new Error("aborted");
				return undefined;
			}
		};
		const subscriptionJson = await optionalJson(
			buildCommandCodeUrl(`${COMMAND_CODE_API_BASE}/alpha/billing/subscriptions`, { orgId }),
		);
		const summaryJson = await optionalJson(
			buildCommandCodeUrl(`${COMMAND_CODE_API_BASE}/alpha/usage/summary`, {
				orgId,
				since: parseCommandCodeSubscriptionPeriodStart(subscriptionJson),
			}),
		);
		return (
			parseCommandCodeCreditsPayload(creditsJson, "commandcode", {
				summary: summaryJson,
				subscription: subscriptionJson,
				model,
			}) ?? unknownCommandCodeSnapshot()
		);
	} catch {
		return signal?.aborted ? undefined : unknownCommandCodeSnapshot();
	}
}

function readClaudeCliOAuthToken(homeDir: string, now: number): string | undefined {
	const creds = readJsonFile(path.join(homeDir, ".claude", ".credentials.json"));
	const oauth = asObj(creds?.claudeAiOauth);
	const token = typeof oauth?.accessToken === "string" ? oauth.accessToken : undefined;
	const expiresAt = typeof oauth?.expiresAt === "number" ? oauth.expiresAt : undefined;
	if (!token) return undefined;
	if (expiresAt !== undefined && expiresAt <= now + 30_000) return undefined;
	return token;
}

async function fetchAnthropicOAuthUsage(
	token: string,
	provider: string,
	model: QuotaProbeModel | undefined,
	signal: AbortSignal | undefined,
	fetchFn: typeof fetch,
): Promise<ProviderQuotaSnapshot | undefined> {
	try {
		const res = await fetchFn("https://api.anthropic.com/api/oauth/usage", {
			headers: {
				Authorization: `Bearer ${token}`,
				"anthropic-beta": "oauth-2025-04-20",
				Accept: "application/json",
				"User-Agent": "claude-code/2.1.329",
			},
			signal: combineSignal(signal, HTTP_TIMEOUT_MS),
		});
		if (!res.ok) return undefined;
		const json = await res.json();
		return parseAnthropicOAuthUsagePayload(json, provider, model);
	} catch {
		return undefined;
	}
}

async function probeClaudeQuota(
	provider: "claude-bridge" | "anthropic",
	model: QuotaProbeModel | undefined,
	ctx: QuotaProbeContext | undefined,
	signal: AbortSignal | undefined,
	deps: ProbeDeps,
): Promise<ProviderQuotaSnapshot | undefined> {
	const homeDir = deps.homeDir ?? os.homedir();
	const now = deps.now ?? Date.now();
	const fetchFn = deps.fetchFn ?? fetch;
	const execFn = deps.execFn ?? defaultExec;
	const env = deps.env ?? process.env;

	if (provider === "anthropic") {
		const token = await ctx?.modelRegistry?.getApiKeyForProvider?.("anthropic").catch(() => undefined);
		if (!token || (!token.includes("sk-ant-oat") && !ctx?.modelRegistry?.isUsingOAuth?.(model))) {
			return undefined;
		}
		return fetchAnthropicOAuthUsage(token, "anthropic", model, signal, fetchFn);
	}

	// claude-bridge: try ~/.claude/.credentials.json first (200ms, exact ISO resets_at),
	// then fall back to `claude -p /usage` which refreshes tokens if needed.
	const cliToken = readClaudeCliOAuthToken(homeDir, now);
	if (cliToken) {
		const viaApi = await fetchAnthropicOAuthUsage(cliToken, "claude-bridge", model, signal, fetchFn);
		if (viaApi) return viaApi;
	}

	try {
		const { stdout } = await execFn(
			"claude",
			["-p", "/usage", "--no-session-persistence", "--output-format", "json"],
			{
				cwd: homeDir,
				env: cleanClaudeEnv(env),
				timeout: CLI_TIMEOUT_MS,
				maxBuffer: MAX_OUTPUT_BYTES,
			},
		);
		return parseClaudeCliUsageText(stdout, "claude-bridge", model, now);
	} catch {
		return undefined;
	}
}

async function probeAntigravityQuota(
	model: QuotaProbeModel | undefined,
	deps: ProbeDeps,
): Promise<ProviderQuotaSnapshot | undefined> {
	const homeDir = deps.homeDir ?? os.homedir();
	const execFn = deps.execFn ?? defaultExec;
	const env = deps.env ?? process.env;
	const cfg = readJsonFile(path.join(homeDir, ".pi", "agent", "antigravity-bridge", "config.json"));
	const agyBin = typeof cfg?.cliPath === "string" && cfg.cliPath.trim() ? cfg.cliPath.trim() : "agy";

	try {
		const { stdout } = await execFn(
			agyBin,
			["--print", "/usage", "--output-format", "json", "--print-timeout", "25s"],
			{
				cwd: homeDir,
				env,
				timeout: CLI_TIMEOUT_MS + 5_000,
				maxBuffer: MAX_OUTPUT_BYTES,
			},
		);
		return parseAgyUsageJson(stdout, model);
	} catch {
		return undefined;
	}
}

async function resolveOpenCodeToken(
	provider: string,
	ctx: QuotaProbeContext | undefined,
	deps: ProbeDeps,
): Promise<string | undefined> {
	const fromPi =
		(await ctx?.modelRegistry?.getApiKeyForProvider?.(provider).catch(() => undefined)) ??
		(await ctx?.modelRegistry?.getApiKeyForProvider?.("opencode-go").catch(() => undefined)) ??
		(await ctx?.modelRegistry?.getApiKeyForProvider?.("opencode").catch(() => undefined));
	if (fromPi) return fromPi;

	const homeDir = deps.homeDir ?? os.homedir();
	const piAuth = readJsonFile(path.join(homeDir, ".pi", "agent", "auth.json"));
	const goEntry = asObj(piAuth?.["opencode-go"]);
	if (typeof goEntry?.key === "string" && goEntry.key) return goEntry.key;

	const execFn = deps.execFn ?? defaultExec;
	try {
		const { stdout } = await execFn("opencode", ["auth", "export"], {
			cwd: homeDir,
			env: deps.env ?? process.env,
			timeout: 15_000,
			maxBuffer: MAX_OUTPUT_BYTES,
		});
		const parsed = JSON.parse(stdout);
		if (!Array.isArray(parsed)) return undefined;
		const active = parsed.filter((entry) => entry && typeof entry === "object" && entry.active !== false);
		const goCred = active.find((entry) => entry.integrationID === "opencode-go" && entry.value?.type === "key");
		if (typeof goCred?.value?.key === "string") return goCred.value.key;
		const ocCred = active.find((entry) => entry.integrationID === "opencode" && entry.value?.type === "oauth");
		if (typeof ocCred?.value?.access === "string") return ocCred.value.access;
	} catch {
		return undefined;
	}
	return undefined;
}

async function probeOpenCodeGoQuota(
	provider: string,
	ctx: QuotaProbeContext | undefined,
	signal: AbortSignal | undefined,
	deps: ProbeDeps,
): Promise<ProviderQuotaSnapshot | undefined> {
	const token = await resolveOpenCodeToken(provider, ctx, deps);
	if (!token) return undefined;
	const fetchFn = deps.fetchFn ?? fetch;
	try {
		const res = await fetchFn("https://opencode.ai/zen/go/v1/usage", {
			headers: {
				Authorization: `Bearer ${token}`,
				Accept: "application/json",
			},
			signal: combineSignal(signal, HTTP_TIMEOUT_MS),
		});
		if (!res.ok) return undefined;
		const json = await res.json();
		return parseOpenCodeGoUsagePayload(json, provider);
	} catch {
		return undefined;
	}
}

function extractChatGptAccountId(token: string): string | undefined {
	try {
		const parts = token.split(".");
		if (parts.length !== 3) return undefined;
		const payload = JSON.parse(atob(parts[1]!));
		const accountId = payload?.["https://api.openai.com/auth"]?.chatgpt_account_id;
		return typeof accountId === "string" && accountId ? accountId : undefined;
	} catch {
		return undefined;
	}
}

async function probeCodexQuota(
	ctx: QuotaProbeContext | undefined,
	signal: AbortSignal | undefined,
	deps: ProbeDeps,
): Promise<ProviderQuotaSnapshot | undefined> {
	const token = await ctx?.modelRegistry?.getApiKeyForProvider?.("openai-codex").catch(() => undefined);
	if (!token) return undefined;
	const accountId = extractChatGptAccountId(token);
	if (!accountId) return undefined;
	const fetchFn = deps.fetchFn ?? fetch;
	try {
		const res = await fetchFn("https://chatgpt.com/backend-api/wham/usage", {
			headers: {
				Authorization: `Bearer ${token}`,
				"chatgpt-account-id": accountId,
				Accept: "application/json",
			},
			signal: combineSignal(signal, HTTP_TIMEOUT_MS),
		});
		if (!res.ok) return undefined;
		const json = await res.json();
		return parseCodexUsagePayload(json);
	} catch {
		return undefined;
	}
}

export function supportsQuotaProbe(provider: string | undefined): boolean {
	return (
		provider === "claude-bridge" ||
		provider === "anthropic" ||
		provider === "antigravity" ||
		provider === "opencode-go" ||
		provider === "openai-codex" ||
		provider === "commandcode"
	);
}

export async function probeProviderQuota(
	provider: string | undefined,
	model: QuotaProbeModel | undefined,
	ctx: QuotaProbeContext | undefined,
	signal?: AbortSignal,
	deps: ProbeDeps = {},
): Promise<ProviderQuotaSnapshot | undefined> {
	if (!provider || signal?.aborted) return undefined;
	switch (provider) {
		case "claude-bridge":
		case "anthropic":
			return probeClaudeQuota(provider, model, ctx, signal, deps);
		case "antigravity":
			return probeAntigravityQuota(model, deps);
		case "opencode-go":
			return probeOpenCodeGoQuota(provider, ctx, signal, deps);
		case "openai-codex":
			return probeCodexQuota(ctx, signal, deps);
		case "commandcode":
			return probeCommandCodeQuota(ctx, model, signal, deps);
		default:
			return undefined;
	}
}

export async function probeAllConfiguredQuotas(
	ctx: QuotaProbeContext,
	signal?: AbortSignal,
	deps: ProbeDeps = {},
): Promise<ProviderQuotaSnapshot[]> {
	const homeDir = deps.homeDir ?? os.homedir();
	const checks: Array<Promise<ProviderQuotaSnapshot | undefined>> = [];

	if (fs.existsSync(path.join(homeDir, ".claude", ".credentials.json"))) {
		checks.push(probeClaudeQuota("claude-bridge", undefined, ctx, signal, deps));
	}
	const anthropicOAuth = await ctx.modelRegistry?.getApiKeyForProvider?.("anthropic").catch(() => undefined);
	if (anthropicOAuth && anthropicOAuth.includes("sk-ant-oat")) {
		checks.push(probeClaudeQuota("anthropic", undefined, ctx, signal, deps));
	}
	if (fs.existsSync(path.join(homeDir, ".pi", "agent", "antigravity-bridge"))) {
		checks.push(probeAntigravityQuota(undefined, deps));
	}
	if (await resolveOpenCodeToken("opencode-go", ctx, deps)) {
		checks.push(probeOpenCodeGoQuota("opencode-go", ctx, signal, deps));
	}
	if (await ctx.modelRegistry?.getApiKeyForProvider?.("openai-codex").catch(() => undefined)) {
		checks.push(probeCodexQuota(ctx, signal, deps));
	}
	if (await resolveCommandCodeToken(ctx, deps)) {
		checks.push(probeCommandCodeQuota(ctx, undefined, signal, deps));
	}

	const settled = await Promise.all(checks);
	return settled.filter((s): s is ProviderQuotaSnapshot => s !== undefined);
}

export function formatQuotaSummary(snapshot: ProviderQuotaSnapshot, now = Date.now()): string {
	const rows = snapshot.windows.map((w) => {
		const reset =
			w.resetAtMs !== undefined
				? ` (resets ${formatClockTime(w.resetAtMs)}, in ${formatDurationMs(Math.max(0, w.resetAtMs - now))})`
				: "";
		return `  ${w.label}: ${Math.round(w.usedPercent)}% used${reset}${w.note ? ` [${w.note}]` : ""}`;
	});
	const header = `${snapshot.provider} [${snapshot.status}] via ${snapshot.source}${snapshot.extraUsageActive ? " (extra usage active)" : ""}`;
	return [header, ...rows].join("\n");
}

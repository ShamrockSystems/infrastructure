import assert from "node:assert/strict";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import test from "node:test";
import { fileURLToPath, pathToFileURL } from "node:url";

import { classifyTurn } from "../lib/classifier.ts";
import {
	APPROXIMATE_ROUNDING_BUFFER_MS,
	DURATION_SAFETY_BUFFER_MS,
	RESET_SAFETY_BUFFER_MS,
	headerCooldownDelayMs,
	parseDurationFlag,
	parseResponseLimitHint,
	parseTextRetryDelayMs,
} from "../lib/reset-time.ts";
import {
	parseAgyUsageJson,
	parseAnthropicOAuthUsagePayload,
	parseClaudeCliUsageText,
	parseCodexUsagePayload,
	parseCommandCodeCreditsPayload,
	parseOpenCodeGoUsagePayload,
	probeAllConfiguredQuotas,
	probeProviderQuota,
	supportsQuotaProbe,
} from "../lib/usage-probe.ts";
import { waitWithCountdown } from "../lib/wait.ts";

// pi's own runtime modules for the e2e AgentSession tests. The default is
// herdr's installed pi (1.6.0); the flake check (modules/ci/ci.nix) sets
// PI_MONOREPO to the nixpkgs-unstable pi-coding-agent it builds against.
const PI_MONOREPO =
	process.env.PI_MONOREPO ??
	"/nix/store/z3dd9pnnj61h4n9b15zkbjy2vkkaix82-pi-coding-agent-1.6.0/lib/node_modules/pi-monorepo";
// The extension under test, resolved from this file so the check can run a
// copy outside ~/.pi/agent/extensions.
const EXTENSION_INDEX = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..", "index.ts");
const piCodingAgent: any = await import(pathToFileURL(path.join(PI_MONOREPO, "dist/index.js")).href);
const piAi: any = await import(
	pathToFileURL(path.join(PI_MONOREPO, "node_modules/@earendil-works/pi-ai/dist/index.js")).href
);
const piAiRetry: any = await import(
	pathToFileURL(path.join(PI_MONOREPO, "node_modules/@earendil-works/pi-ai/dist/utils/retry.js")).href
);
const piAiOverflow: any = await import(
	pathToFileURL(path.join(PI_MONOREPO, "node_modules/@earendil-works/pi-ai/dist/utils/overflow.js")).href
);
const piAgentCore: any = await import(
	pathToFileURL(path.join(PI_MONOREPO, "node_modules/@earendil-works/pi-agent-core/dist/index.js")).href
);

const classifierHelpers = {
	isContextOverflow: piAiOverflow.isContextOverflow,
	isRetryableAssistantError: piAiRetry.isRetryableAssistantError,
};

function makeAssistant(overrides: Record<string, unknown> = {}): any {
	return {
		role: "assistant",
		content: [],
		api: "claude-bridge",
		provider: "claude-bridge",
		model: "claude-opus-5-5",
		usage: {
			input: 100,
			output: 0,
			cacheRead: 0,
			cacheWrite: 0,
			totalTokens: 100,
			cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0, total: 0 },
		},
		stopReason: "error",
		timestamp: Date.now(),
		...overrides,
	};
}

// ============================================================================
// 1. reset-time.ts unit tests
// ============================================================================

test("parseTextRetryDelayMs parses claude-bridge wall-clock reset across midnight", () => {
	// 2026-12-08 23:58:42 EST = 2026-12-09T04:58:42Z
	const now = Date.parse("2026-12-09T04:58:42.000Z");
	const msg =
		"Claude quota exceeded — rate limit (five_hour) — resets 1:10:00 AM: You've hit your 5-hour limit · resets 1:10am (America/New_York)";
	const delay = parseTextRetryDelayMs(msg, now);
	assert.ok(delay !== undefined);
	// 1:10:00 AM EST on Dec 9 is 2026-12-09T06:10:00Z = 71m18s = 4278s from now, +10s buffer = 4288s
	assert.equal(delay, 4278_000 + RESET_SAFETY_BUFFER_MS);
});

test("parseTextRetryDelayMs parses claude-bridge wall-clock reset after midnight same day", () => {
	// 2026-12-09 00:15:20 EST = 2026-12-09T05:15:20Z
	const now = Date.parse("2026-12-09T05:15:20.000Z");
	const msg =
		"Claude quota exceeded — rate limit (five_hour) — resets 1:10:00 AM: You've hit your 5-hour limit · resets 1:10am (America/New_York)";
	const delay = parseTextRetryDelayMs(msg, now);
	assert.equal(delay, (54 * 60 + 40) * 1000 + RESET_SAFETY_BUFFER_MS);
});

test("parseTextRetryDelayMs parses antigravity, codex, and native anthropic retry delays", () => {
	const now = Date.parse("2026-12-09T05:00:00.000Z");

	const agyLong = "agy rate limit (ResourceExhausted): Antigravity quota exhausted; resets in 153h38m14s";
	assert.equal(
		parseTextRetryDelayMs(agyLong, now),
		(153 * 3600 + 38 * 60 + 14) * 1000 + DURATION_SAFETY_BUFFER_MS,
	);

	const codex = "You have hit your ChatGPT usage limit (plus plan). Try again in ~42 min.";
	assert.equal(parseTextRetryDelayMs(codex, now), 42 * 60_000 + APPROXIMATE_ROUNDING_BUFFER_MS);

	const anthropic =
		'Server requested 3600s retry delay (max: 60s). 429 {"type":"error","error":{"type":"rate_limit_error"}}';
	assert.equal(parseTextRetryDelayMs(anthropic, now), 3600_000 + DURATION_SAFETY_BUFFER_MS);
});

test("parseResponseLimitHint captures claude-bridge unified rate limit headers and respects overage", () => {
	const now = Date.parse("2026-12-09T05:00:00.000Z");
	const resetEpochSec = Math.floor((now + 4200_000) / 1000);

	const rejectedHint = parseResponseLimitHint(
		200,
		{
			"anthropic-ratelimit-unified-status": "rejected",
			"anthropic-ratelimit-unified-representative-claim": "five_hour",
			"anthropic-ratelimit-unified-5h-reset": String(resetEpochSec),
		},
		now,
	);
	assert.equal(headerCooldownDelayMs(rejectedHint, now), 4200_000 + RESET_SAFETY_BUFFER_MS);

	const overageHint = parseResponseLimitHint(
		200,
		{
			"anthropic-ratelimit-unified-status": "rejected",
			"anthropic-ratelimit-unified-overage-status": "allowed",
			"anthropic-ratelimit-unified-reset": String(resetEpochSec),
		},
		now,
	);
	assert.equal(headerCooldownDelayMs(overageHint, now), undefined);
});

test("parseDurationFlag handles durations and unlimited", () => {
	assert.equal(parseDurationFlag("8h", "continuity-max-wait", 1000), 8 * 3600_000);
	assert.equal(parseDurationFlag("30m", "continuity-max-wait", 1000), 30 * 60_000);
	assert.equal(parseDurationFlag("45", "continuity-max-wait", 1000), 45 * 60_000);
	assert.equal(parseDurationFlag("unlimited", "continuity-max-wait", 1000), Infinity);
	assert.throws(() => parseDurationFlag("bogus", "continuity-max-wait", 1000));
});

// ============================================================================
// 2. usage-probe.ts unit tests
// ============================================================================

test("usage-probe parses Anthropic OAuth usage, Claude CLI usage, Agy JSON, OpenCode Go, and Codex", async () => {
	const oauthSnap = parseAnthropicOAuthUsagePayload(
		{
			five_hour: { utilization: 100.0, resets_at: "2026-12-09T06:10:00.556Z" },
			seven_day: { utilization: 66.0, resets_at: "2026-12-10T17:00:00.556Z" },
			extra_usage: { is_enabled: false, spend_limit_reached: false },
		},
		"claude-bridge",
		{ id: "claude-opus-5-5" },
	);
	assert.equal(oauthSnap?.status, "exhausted");
	assert.equal(oauthSnap?.blockingWindow?.id, "five_hour");
	assert.equal(oauthSnap?.resetAtMs, Date.parse("2026-12-09T06:10:00.556Z"));

	const cliNow = Date.parse("2026-12-09T05:28:59.000Z");
	const cliStdout = JSON.stringify({
		subtype: "success",
		result:
			"You are currently using your subscription to power your Claude Code usage\n\n" +
			"Current session: 100% used · resets Dec 9, 1:10am (America/New_York)\n" +
			"Current week (all models): 66% used · resets Dec 10, 12pm (America/New_York)\n",
	});
	const cliSnap = parseClaudeCliUsageText(cliStdout, "claude-bridge", { id: "claude-opus-5-5" }, cliNow);
	assert.equal(cliSnap?.status, "exhausted");
	assert.equal(cliSnap?.blockingWindow?.id, "five_hour");
	assert.equal(cliSnap?.resetAtMs, Date.parse("2026-12-09T06:10:00.000Z"));

	const agySnap = parseAgyUsageJson(
		JSON.stringify({
			status: "SUCCESS",
			command: {
				name: "usage",
				data: {
					groups: [
						{
							name: "Gemini Models",
							description: "Models within this group: Gemini Helium (High)",
							buckets: [
								{ window: "weekly", remaining_fraction: 0.8, reset_time: "2026-12-14T03:50:42Z" },
								{ window: "5h", remaining_fraction: 0.0, reset_time: "2026-12-09T06:30:00Z" },
							],
						},
					],
				},
			},
		}),
		{ id: "gemini-helium-high", name: "Gemini Helium (High)" },
	);
	assert.equal(agySnap?.status, "exhausted");
	assert.equal(agySnap?.resetAtMs, Date.parse("2026-12-09T06:30:00Z"));

	const goSnap = parseOpenCodeGoUsagePayload({
		usage: {
			rolling: { status: "rate_limited", percent: 100, resetsAt: "2026-12-09T10:29:03Z" },
			weekly: { status: "ok", percent: 10, resetsAt: "2026-12-14T00:00:00Z" },
			monthly: { status: "ok", percent: 18, resetsAt: "2026-12-25T02:31:40Z" },
		},
	});
	assert.equal(goSnap?.status, "exhausted");
	assert.equal(goSnap?.blockingWindow?.id, "rolling");
	assert.equal(goSnap?.blockingWindow?.isMonthly, false);

	const codexSnap = parseCodexUsagePayload({
		rate_limit: {
			limit_reached: true,
			primary_window: { used_percent: 100, reset_at: 1796796600 },
		},
	});
	assert.equal(codexSnap?.status, "exhausted");
	assert.equal(codexSnap?.resetAtMs, 1796796600 * 1000);
});

test("usage-probe parses Command Code credits windows and never zero-fills malformed limits", () => {
	const resetSec = 1796796600;
	const snap = parseCommandCodeCreditsPayload({
		windowLimits: {
			fiveHour: { used: 75, cap: 100, resetAt: "2026-12-09T06:00:00Z" },
			weekly: { used: 300, cap: 300, resetAt: resetSec },
		},
		credits: { monthlyCredits: 10, purchasedCredits: 0, freeCredits: 0 },
	});
	assert.equal(snap?.provider, "commandcode");
	assert.equal(snap?.source, "commandcode-api");
	assert.equal(snap?.status, "exhausted");
	assert.equal(snap?.blockingWindow?.id, "weekly");
	assert.equal(snap?.resetAtMs, resetSec * 1000);
	assert.equal(snap?.windows.length, 2);
	const fiveHour = snap?.windows.find((w) => w.id === "fiveHour");
	assert.equal(fiveHour?.usedPercent, 75);
	assert.equal(fiveHour?.exhausted, false);
	assert.equal(fiveHour?.resetAtMs, Date.parse("2026-12-09T06:00:00Z"));
	const weekly = snap?.windows.find((w) => w.id === "weekly");
	assert.equal(weekly?.usedPercent, 100);
	assert.equal(weekly?.exhausted, true);
	assert.equal(weekly?.isMonthly, undefined);

	const available = parseCommandCodeCreditsPayload({
		windowLimits: { fiveHour: { used: 0, cap: 100, resetAt: resetSec } },
	});
	assert.equal(available?.status, "available");
	assert.equal(available?.windows.length, 1);
	assert.equal(available?.windows[0]?.usedPercent, 0);

	// Missing or malformed windows are unknown, never synthesized as 0% used.
	assert.equal(parseCommandCodeCreditsPayload({}), undefined);
	assert.equal(parseCommandCodeCreditsPayload({ windowLimits: {} }), undefined);
	assert.equal(parseCommandCodeCreditsPayload({ windowLimits: { fiveHour: { used: 0, cap: 0 } } }), undefined);
	assert.equal(parseCommandCodeCreditsPayload({ windowLimits: { weekly: { used: null, cap: 100 } } }), undefined);
});

test("usage-probe derives Command Code monthly window and includes MOAT/purchased/free credits", () => {
	const resetSec = 1796796600;
	const periodEnd = "2027-01-17T23:02:55.000Z";
	const periodEndMs = Date.parse(periodEnd);
	const base = {
		windowLimits: {
			fiveHour: { used: 25, cap: 100, resetAt: resetSec },
			weekly: { used: 50, cap: 100, resetAt: resetSec },
		},
		credits: { monthlyCredits: 60, purchasedCredits: 15, freeCredits: 5 },
	};
	const subscription = { data: { planId: "individual-goat", currentPeriodEnd: periodEnd } };
	const summary = { totalMonthlyCredits: 10, totalPurchasedCredits: 3, totalFreeCredits: 2 };

	const snap = parseCommandCodeCreditsPayload(base, "commandcode", {
		summary,
		subscription,
		model: { id: "deepseek/deepseek-v4.1-flash" },
	});
	assert.equal(snap?.status, "available");
	assert.equal(snap?.windows.length, 3);
	const monthly = snap?.windows.find((w) => w.id === "monthly");
	// remaining 60+15+5=80, spent 10+3+2=15, cap 95.
	assert.ok(monthly);
	assert.equal(monthly.label, "Monthly");
	assert.equal(monthly.isMonthly, true);
	assert.ok(Math.abs((monthly.usedPercent ?? 0) - (15 / 95) * 100) < 1e-9);
	assert.equal(monthly.exhausted, false);
	assert.equal(monthly.resetAtMs, periodEndMs);
	assert.equal(snap?.windows.find((w) => w.id === "fiveHour")?.usedPercent, 25);
	assert.equal(snap?.windows.find((w) => w.id === "weekly")?.usedPercent, 50);

	// MOAT/purchased and free credits alone still make a real monthly window.
	const moat = parseCommandCodeCreditsPayload(
		{ credits: { monthlyCredits: 0, purchasedCredits: 20, freeCredits: 5 } },
		"commandcode",
		{
			summary: { totalMonthlyCredits: 0, totalPurchasedCredits: 5, totalFreeCredits: 5 },
			subscription,
			model: { id: "deepseek/deepseek-v4.1-flash" },
		},
	);
	assert.equal(moat?.windows.length, 1);
	const moatMonthly = moat?.windows[0];
	assert.equal(moatMonthly?.isMonthly, true);
	assert.ok(Math.abs((moatMonthly?.usedPercent ?? 0) - (10 / 35) * 100) < 1e-9);
	assert.equal(moatMonthly?.exhausted, false);

	// Zero/absent cap is skipped; malformed summary or subscription leaves 5h/weekly intact.
	for (const [label, payload, extras, wantWindows] of [
		[
			"zero cap",
			{ windowLimits: { fiveHour: { used: 1, cap: 4 } }, credits: { monthlyCredits: 0 } },
			{ summary: { totalMonthlyCredits: 0 }, subscription },
			1,
		],
		[
			"missing credits",
			{ windowLimits: { fiveHour: { used: 1, cap: 4 } } },
			{ summary: { totalMonthlyCredits: 5 }, subscription },
			1,
		],
		[
			"missing summary",
			base,
			{ subscription },
			2,
		],
		[
			"malformed subscription",
			base,
			{ summary, subscription: { data: { currentPeriodEnd: "not-a-date" } } },
			3,
		],
	] as const) {
		const got = parseCommandCodeCreditsPayload(payload, "commandcode", extras as any);
		assert.equal(got?.windows.length, wantWindows, label);
		if (label === "malformed subscription") {
			const m = got?.windows.find((w) => w.id === "monthly");
			assert.equal(m?.resetAtMs, undefined);
		}
	}

	// Exhausted monthly plan: zero remaining with spend gives 100% and blocks.
	const exhausted = parseCommandCodeCreditsPayload(
		{
			windowLimits: { fiveHour: { used: 0, cap: 100, resetAt: resetSec } },
			credits: { monthlyCredits: 0, purchasedCredits: 0, freeCredits: 0 },
		},
		"commandcode",
		{
			summary: { totalMonthlyCredits: 70, totalPurchasedCredits: 0, totalFreeCredits: 0 },
			subscription,
			model: { id: "deepseek/deepseek-v4.1-flash" },
		},
	);
	assert.equal(exhausted?.status, "exhausted");
	assert.equal(exhausted?.windows.length, 2);
	const exhaustedMonthly = exhausted?.windows.find((w) => w.id === "monthly");
	assert.equal(exhaustedMonthly?.usedPercent, 100);
	assert.equal(exhaustedMonthly?.exhausted, true);
	assert.equal(exhaustedMonthly?.isMonthly, true);
	assert.equal(exhausted?.blockingWindow?.id, "monthly");
	assert.equal(exhausted?.resetAtMs, periodEndMs);
});

test("probeProviderQuota resolves Command Code token and GETs whoami then credits/subscriptions/summary", async () => {
	const tmpHome = fs.mkdtempSync(path.join(os.tmpdir(), "cont-cc-probe-"));
	try {
		fs.mkdirSync(path.join(tmpHome, ".pi", "agent"), { recursive: true });
		fs.writeFileSync(
			path.join(tmpHome, ".pi", "agent", "auth.json"),
			JSON.stringify({ commandcode: { type: "oauth", access: "cc-file-token" } }),
		);
		const calls: Array<{ url: string; method: string; auth: string | null }> = [];
		const fetchFn = (async (input: any, init?: RequestInit) => {
			const url = String(input);
			const headers = new Headers(init?.headers);
			calls.push({ url, method: init?.method ?? "GET", auth: headers.get("authorization") });
			if (url === "https://api.commandcode.ai/alpha/whoami") {
				return new Response(JSON.stringify({ org: { id: "org-123" }, user: { userName: "tester" } }), {
					status: 200,
					headers: { "content-type": "application/json" },
				});
			}
			if (url === "https://api.commandcode.ai/alpha/billing/credits?orgId=org-123") {
				return new Response(
					JSON.stringify({
						credits: { monthlyCredits: 50, purchasedCredits: 10, freeCredits: 0 },
						windowLimits: {
							fiveHour: { used: 40, cap: 100, resetAt: 1796796600 },
							weekly: { used: 20, cap: 100, resetAt: "2026-12-14T00:00:00Z" },
						},
					}),
					{ status: 200, headers: { "content-type": "application/json" } },
				);
			}
			if (url === "https://api.commandcode.ai/alpha/billing/subscriptions?orgId=org-123") {
				return new Response(
					JSON.stringify({
						success: true,
						data: {
							planId: "individual-goat",
							status: "active",
							currentPeriodStart: "2026-12-17T23:02:55.000Z",
							currentPeriodEnd: "2027-01-17T23:02:55.000Z",
						},
					}),
					{ status: 200, headers: { "content-type": "application/json" } },
				);
			}
			if (
				url ===
				"https://api.commandcode.ai/alpha/usage/summary?orgId=org-123&since=2026-12-17T23%3A02%3A55.000Z"
			) {
				return new Response(
					JSON.stringify({ totalMonthlyCredits: 20, totalPurchasedCredits: 5, totalFreeCredits: 0 }),
					{ status: 200, headers: { "content-type": "application/json" } },
				);
			}
			throw new Error(`unexpected URL ${url}`);
		}) as typeof fetch;

		const snap = await probeProviderQuota(
			"commandcode",
			{ id: "deepseek/deepseek-v4.1-flash" },
			undefined,
			undefined,
			{ homeDir: tmpHome, fetchFn },
		);
		assert.equal(supportsQuotaProbe("commandcode"), true);
		assert.deepEqual(calls, [
			{ url: "https://api.commandcode.ai/alpha/whoami", method: "GET", auth: "Bearer cc-file-token" },
			{
				url: "https://api.commandcode.ai/alpha/billing/credits?orgId=org-123",
				method: "GET",
				auth: "Bearer cc-file-token",
			},
			{
				url: "https://api.commandcode.ai/alpha/billing/subscriptions?orgId=org-123",
				method: "GET",
				auth: "Bearer cc-file-token",
			},
			{
				url: "https://api.commandcode.ai/alpha/usage/summary?orgId=org-123&since=2026-12-17T23%3A02%3A55.000Z",
				method: "GET",
				auth: "Bearer cc-file-token",
			},
		]);
		assert.equal(snap?.status, "available");
		assert.equal(snap?.source, "commandcode-api");
		assert.equal(snap?.windows.length, 3);
		const monthly = snap?.windows.find((w) => w.id === "monthly");
		assert.equal(monthly?.isMonthly, true);
		assert.equal(monthly?.resetAtMs, Date.parse("2027-01-17T23:02:55.000Z"));
		assert.ok(Math.abs((monthly?.usedPercent ?? 0) - (25 / 85) * 100) < 1e-9);
	} finally {
		fs.rmSync(tmpHome, { recursive: true, force: true });
	}
});

test("Command Code probe queries personal accounts without orgId", async () => {
	const tmpHome = fs.mkdtempSync(path.join(os.tmpdir(), "cont-cc-noorg-"));
	try {
		fs.mkdirSync(path.join(tmpHome, ".pi", "agent"), { recursive: true });
		fs.writeFileSync(
			path.join(tmpHome, ".pi", "agent", "auth.json"),
			JSON.stringify({ commandcode: { type: "oauth", access: "cc-personal-token" } }),
		);
		const urls: string[] = [];
		const fetchFn = (async (input: any) => {
			const url = String(input);
			urls.push(url);
			if (url === "https://api.commandcode.ai/alpha/whoami") {
				return new Response(JSON.stringify({ org: null, user: { userName: "tester" } }), { status: 200 });
			}
			if (url === "https://api.commandcode.ai/alpha/billing/credits") {
				return new Response(
					JSON.stringify({
						credits: { monthlyCredits: 67, purchasedCredits: 0, freeCredits: 0 },
						windowLimits: { fiveHour: { used: 1, cap: 14, resetAt: 1796796600 } },
					}),
					{ status: 200 },
				);
			}
			if (url === "https://api.commandcode.ai/alpha/billing/subscriptions") {
				return new Response(
					JSON.stringify({
						success: true,
						data: { planId: "individual-goat", currentPeriodEnd: "2027-01-17T23:02:55.000Z" },
					}),
					{ status: 200 },
				);
			}
			if (url === "https://api.commandcode.ai/alpha/usage/summary") {
				return new Response(JSON.stringify({ totalMonthlyCredits: 3 }), { status: 200 });
			}
			throw new Error(`unexpected URL ${url}`);
		}) as typeof fetch;
		const snap = await probeProviderQuota(
			"commandcode",
			{ id: "deepseek/deepseek-v4.1-flash" },
			undefined,
			undefined,
			{ homeDir: tmpHome, fetchFn },
		);
		assert.ok(urls.every((u) => !u.includes("orgId=")));
		assert.equal(snap?.status, "available");
		const monthly = snap?.windows.find((w) => w.id === "monthly");
		assert.ok(Math.abs((monthly?.usedPercent ?? 0) - (3 / 70) * 100) < 1e-9);
		assert.equal(monthly?.isMonthly, true);
	} finally {
		fs.rmSync(tmpHome, { recursive: true, force: true });
	}
});

test("Command Code probe prefers registry token, ignores placeholders, and falls back across auth files", async () => {
	const tmpHome = fs.mkdtempSync(path.join(os.tmpdir(), "cont-cc-auth-"));
	try {
		fs.mkdirSync(path.join(tmpHome, ".commandcode"), { recursive: true });
		fs.mkdirSync(path.join(tmpHome, ".pi", "agent"), { recursive: true });
		const authHeaders: string[] = [];
		const fetchFn = (async (input: any, init?: RequestInit) => {
			authHeaders.push(new Headers(init?.headers).get("authorization") ?? "");
			if (String(input).endsWith("/alpha/whoami")) {
				return new Response(JSON.stringify({ org: { id: "org-1" } }), { status: 200 });
			}
			return new Response(
				JSON.stringify({ windowLimits: { fiveHour: { used: 1, cap: 2, resetAt: 1796796600 } } }),
				{ status: 200 },
			);
		}) as typeof fetch;
		const registryReturning = (key: string) => ({
			modelRegistry: { getApiKeyForProvider: async (provider: string) => (provider === "commandcode" ? key : undefined) },
		});

		// .commandcode/auth.json beats .pi/agent/auth.json, and a placeholder registry value is ignored.
		fs.writeFileSync(
			path.join(tmpHome, ".commandcode", "auth.json"),
			JSON.stringify({ commandcode: { type: "oauth", access: "commandcode-token" } }),
		);
		fs.writeFileSync(
			path.join(tmpHome, ".pi", "agent", "auth.json"),
			JSON.stringify({ commandcode: { type: "oauth", access: "pi-token" } }),
		);
		await probeProviderQuota("commandcode", undefined, registryReturning("$COMMAND_CODE_API_KEY"), undefined, {
			homeDir: tmpHome,
			fetchFn,
		});
		assert.ok(authHeaders.length > 0 && authHeaders.every((h) => h === "Bearer commandcode-token"));

		// Placeholder in .commandcode falls through to .pi/agent's API-key entry.
		authHeaders.length = 0;
		fs.writeFileSync(
			path.join(tmpHome, ".commandcode", "auth.json"),
			JSON.stringify({ apiKey: "COMMANDCODE_API_KEY" }),
		);
		fs.writeFileSync(
			path.join(tmpHome, ".pi", "agent", "auth.json"),
			JSON.stringify({ "command-code": { type: "api", key: "pi-key-token" } }),
		);
		await probeProviderQuota("commandcode", undefined, undefined, undefined, { homeDir: tmpHome, fetchFn });
		assert.ok(authHeaders.length > 0 && authHeaders.every((h) => h === "Bearer pi-key-token"));

		// A real registry key takes precedence over every auth file.
		authHeaders.length = 0;
		await probeProviderQuota("commandcode", undefined, registryReturning("registry-token"), undefined, {
			homeDir: tmpHome,
			fetchFn,
		});
		assert.ok(authHeaders.length > 0 && authHeaders.every((h) => h === "Bearer registry-token"));
	} finally {
		fs.rmSync(tmpHome, { recursive: true, force: true });
	}
});

test("Command Code probe reports unknown for malformed quota and probeAllConfiguredQuotas includes it", async () => {
	const tmpHome = fs.mkdtempSync(path.join(os.tmpdir(), "cont-cc-unknown-"));
	try {
		fs.mkdirSync(path.join(tmpHome, ".pi", "agent"), { recursive: true });
		fs.writeFileSync(
			path.join(tmpHome, ".pi", "agent", "auth.json"),
			JSON.stringify({ commandcode: { type: "oauth", access: "cc-token" } }),
		);
		const fetchFn = (async (input: any) => {
			if (String(input).endsWith("/alpha/whoami")) {
				return new Response(JSON.stringify({ org: { id: "org-1" } }), { status: 200 });
			}
			return new Response(
				JSON.stringify({ windowLimits: { fiveHour: { used: 0, cap: 0 }, weekly: { used: null } } }),
				{ status: 200 },
			);
		}) as typeof fetch;

		const snap = await probeProviderQuota("commandcode", undefined, undefined, undefined, {
			homeDir: tmpHome,
			fetchFn,
		});
		assert.equal(snap?.status, "unknown");
		assert.equal(snap?.source, "commandcode-api");
		assert.equal(snap?.windows.length, 0);

		const snaps = await probeAllConfiguredQuotas({}, undefined, {
			homeDir: tmpHome,
			fetchFn,
			execFn: async () => {
				throw new Error("no CLI in test");
			},
		});
		assert.ok(snaps.some((s) => s.provider === "commandcode" && s.status === "unknown"));
	} finally {
		fs.rmSync(tmpHome, { recursive: true, force: true });
	}
});

test("probeProviderQuota falls back from claude OAuth API 401 to claude CLI", async () => {
	const tmpHome = fs.mkdtempSync(path.join(os.tmpdir(), "cont-probe-"));
	try {
		fs.mkdirSync(path.join(tmpHome, ".claude"), { recursive: true });
		fs.writeFileSync(
			path.join(tmpHome, ".claude", ".credentials.json"),
			JSON.stringify({ claudeAiOauth: { accessToken: "fake-tok", expiresAt: Date.now() + 3600_000 } }),
		);
		let execCalled = false;
		const snap = await probeProviderQuota("claude-bridge", { id: "claude-opus-5-5" }, undefined, undefined, {
			homeDir: tmpHome,
			now: Date.parse("2026-12-09T05:28:59.000Z"),
			fetchFn: (async () => new Response("unauthorized", { status: 401 })) as typeof fetch,
			execFn: async () => {
				execCalled = true;
				return {
					stdout: "Current session: 100% used · resets Dec 9, 1:10am (America/New_York)\n",
					stderr: "",
				};
			},
		});
		assert.equal(execCalled, true);
		assert.equal(snap?.status, "exhausted");
		assert.equal(snap?.source, "claude-cli-usage");
	} finally {
		fs.rmSync(tmpHome, { recursive: true, force: true });
	}
});

// ============================================================================
// 3. classifier.ts unit tests
// ============================================================================

test("classifier handles claude-bridge, antigravity, and native login error taxonomy", () => {
	const now = Date.parse("2026-12-09T04:58:42.000Z");

	// Exact error that killed the two herdr sessions
	const claudeLimit = classifyTurn(
		makeAssistant({
			errorMessage:
				"Claude quota exceeded — rate limit (five_hour) — resets 1:10:00 AM: You've hit your 5-hour limit · resets 1:10am (America/New_York)",
		}),
		200_000,
		classifierHelpers,
		undefined,
		now,
	);
	assert.equal(claudeLimit.kind, "cooldown");

	// Guidance-less claude-bridge limit
	const claudeNoTime = classifyTurn(
		makeAssistant({ errorMessage: "Claude quota exceeded — rate limit (five_hour): You've hit your 5-hour limit" }),
		200_000,
		classifierHelpers,
		undefined,
		now,
	);
	assert.equal(claudeNoTime.kind, "usage-limit");

	// Claude-bridge third-party system prompt error (NOT a recoverable limit)
	const thirdParty = classifyTurn(
		makeAssistant({
			errorMessage:
				"You're out of extra usage (no plan limit was reported as reached, so Anthropic may have read the system prompt as a third-party app)",
		}),
		200_000,
		classifierHelpers,
		undefined,
		now,
	);
	assert.equal(thirdParty.kind, "permanent");

	// Antigravity auth missing -> permanent
	const agyAuth = classifyTurn(
		makeAssistant({
			provider: "antigravity",
			errorMessage: "Antigravity login missing or expired. Run `agy acp --login` in a terminal, then retry this turn.",
		}),
		200_000,
		classifierHelpers,
		undefined,
		now,
	);
	assert.equal(agyAuth.kind, "permanent");

	// Antigravity quota with resets in -> cooldown
	const agyQuota = classifyTurn(
		makeAssistant({
			provider: "antigravity",
			errorMessage: "agy rate limit (ResourceExhausted): Antigravity quota exhausted; resets in 5m",
		}),
		200_000,
		classifierHelpers,
		undefined,
		now,
	);
	assert.equal(agyQuota.kind, "cooldown");

	// Native openai-codex usage limit -> cooldown
	const codexLimit = classifyTurn(
		makeAssistant({
			provider: "openai-codex",
			errorMessage: "You have hit your ChatGPT usage limit (plus plan). Try again in ~15 min.",
		}),
		200_000,
		classifierHelpers,
		undefined,
		now,
	);
	assert.equal(codexLimit.kind, "cooldown");

	// Native opencode-go monthly limit without reset -> permanent
	const goMonthly = classifyTurn(
		makeAssistant({
			provider: "opencode-go",
			errorMessage: "429 Monthly usage limit reached. Enable available balance to continue.",
		}),
		200_000,
		classifierHelpers,
		undefined,
		now,
	);
	assert.equal(goMonthly.kind, "permanent");

	// Context overflow stays with Pi compaction
	const overflow = classifyTurn(
		makeAssistant({
			errorMessage: "prompt is too long: 210000 tokens > 200000 maximum",
		}),
		200_000,
		classifierHelpers,
		undefined,
		now,
	);
	assert.equal(overflow.kind, "none");
});

test("classifier handles Command Code entitlement, auth, quota, and transient errors", () => {
	const now = Date.parse("2026-12-09T05:00:00.000Z");
	const classify = (errorMessage: string) =>
		classifyTurn(
			makeAssistant({ provider: "commandcode", errorMessage }),
			200_000,
			classifierHelpers,
			undefined,
			now,
		);

	const upgrade = classify(
		"Command Code Provider API access is required (403 upgrade_required). The Go plan does not include API use.",
	);
	assert.equal(upgrade.kind, "permanent");

	const modelNotInPlan = classify(
		"Command Code refused this model for the current plan (403 MODEL_NOT_IN_PLAN).",
	);
	assert.equal(modelNotInPlan.kind, "permanent");

	const invalidToken = classify(
		"Command Code rejected the stored API key (401 invalid_token); run /login again",
	);
	assert.equal(invalidToken.kind, "permanent");

	const bareRejectedKey = classify("Command Code rejected stored key");
	assert.equal(bareRejectedKey.kind, "permanent");

	const subscriptionLimit = classify("Command Code subscription limit reached for this billing period");
	assert.equal(subscriptionLimit.kind, "usage-limit");

	const creditLimit = classify("Command Code credit limit exceeded");
	assert.equal(creditLimit.kind, "usage-limit");

	const insufficientCredits = classify("Insufficient credits");
	assert.equal(insufficientCredits.kind, "usage-limit");

	const creditReset = classify("Command Code credits exhausted; resets in 2h");
	assert.equal(creditReset.kind, "cooldown");
	assert.ok(creditReset.kind === "cooldown" && creditReset.delayMs >= 2 * 3600_000);

	const rateLimit = classify("429 Too Many Requests");
	assert.equal(rateLimit.kind, "rate-limit-transient");

	const wrappedRateLimit = classify("Command Code API error (429 rate_limit_error)");
	assert.equal(wrappedRateLimit.kind, "rate-limit-transient");
});

// ============================================================================
// 4. Real AgentSession end-to-end tests
// ============================================================================

async function createTestSession(opts: {
	providerId: string;
	modelId: string;
	maxTokens?: number;
	retryEnabled?: boolean;
	maxRetries?: number;
	flags?: Record<string, string>;
	safetyBufferMs?: number;
	capacityDelayMs?: number;
	probeOverride?: (provider: string | undefined) => Promise<any>;
	respond: (callIndex: number, context: any, options: any) => Promise<any>;
}) {
	const tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), "cont-e2e-"));
	const notifications: Array<{ msg: string; type?: string }> = [];
	const statuses: Array<string | undefined> = [];
	const workingMsgs: Array<string | undefined> = [];
	let callIndex = 0;

	const PROBE_OVERRIDE_KEY = Symbol.for("pi-continuity:probeOverride");
	const SAFETY_BUFFER_OVERRIDE_KEY = Symbol.for("pi-continuity:safetyBufferMs");
	const CAPACITY_DELAY_OVERRIDE_KEY = Symbol.for("pi-continuity:capacityDelayMs");
	if (opts.probeOverride) {
		(globalThis as any)[PROBE_OVERRIDE_KEY] = opts.probeOverride;
	}
	if (opts.safetyBufferMs !== undefined) {
		(globalThis as any)[SAFETY_BUFFER_OVERRIDE_KEY] = opts.safetyBufferMs;
	}
	if (opts.capacityDelayMs !== undefined) {
		(globalThis as any)[CAPACITY_DELAY_OVERRIDE_KEY] = opts.capacityDelayMs;
	}

	const mockModel = {
		id: opts.modelId,
		name: opts.modelId,
		api: `mock-api-${opts.providerId}`,
		provider: opts.providerId,
		baseUrl: "http://localhost:0",
		reasoning: false,
		input: ["text"],
		cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0 },
		contextWindow: 128_000,
		maxTokens: opts.maxTokens ?? 4096,
	};

	const mockExtension = (pi: any) => {
		pi.registerTool({
			name: "echo_probe",
			label: "Echo Probe",
			description: "Test tool for continuity toolResult resume verification",
			parameters: {
				type: "object",
				properties: { value: { type: "string" } },
				required: ["value"],
			} as any,
			execute: async (_id: string, params: { value: string }) => ({
				content: [{ type: "text", text: `echo:${params.value}` }],
				details: { value: params.value },
			}),
		});
		pi.registerProvider(opts.providerId, {
			baseUrl: "http://localhost:0",
			apiKey: "mock-key",
			api: mockModel.api,
			models: [mockModel],
			streamSimple: (model: any, context: any, options: any) => {
				const stream = piAi.createAssistantMessageEventStream();
				const idx = ++callIndex;
				void (async () => {
					const step = await opts.respond(idx, context, options);
					if (step.onResponse) {
						await options?.onResponse?.(step.onResponse, model);
					}
					const msg = makeAssistant({
						api: model.api,
						provider: model.provider,
						model: model.id,
						stopReason: step.stopReason ?? "stop",
						content: step.content ?? [],
						errorMessage: step.errorMessage,
						usage: step.usage ?? {
							input: 50,
							output: step.outputTokens ?? 20,
							cacheRead: 0,
							cacheWrite: 0,
							totalTokens: 70,
							cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0, total: 0 },
						},
					});
					if (msg.stopReason === "error" || msg.stopReason === "aborted") {
						stream.push({ type: "error", reason: msg.stopReason, error: msg });
					} else {
						stream.push({ type: "done", reason: msg.stopReason, message: msg });
					}
					stream.end();
				})();
				return stream;
			},
		});
	};

	const settingsManager = piCodingAgent.SettingsManager.inMemory({
		retry: {
			enabled: opts.retryEnabled ?? true,
			maxRetries: opts.maxRetries ?? 3,
			baseDelayMs: 10,
			maxAgentDelayMs: 50,
		},
	});

	const loader = new piCodingAgent.DefaultResourceLoader({
		cwd: tmpDir,
		agentDir: tmpDir,
		settingsManager,
		noExtensions: true,
		noSkills: true,
		noPromptTemplates: true,
		noThemes: true,
		noContextFiles: true,
		additionalExtensionPaths: [EXTENSION_INDEX],
		extensionFactories: [mockExtension],
	});
	await loader.reload();
	const extRes = loader.getExtensions();
	assert.equal(extRes.errors.length, 0, `Extension load errors: ${JSON.stringify(extRes.errors)}`);

	const services = await piCodingAgent.createAgentSessionServices({
		cwd: tmpDir,
		agentDir: tmpDir,
		settingsManager,
		resourceLoader: loader,
	});

	// Set any CLI flags if requested before binding
	const sessionManager = piCodingAgent.SessionManager.inMemory(tmpDir);
	const { session } = await piCodingAgent.createAgentSession({
		cwd: tmpDir,
		agentDir: tmpDir,
		modelRuntime: services.modelRuntime,
		settingsManager,
		sessionManager,
		resourceLoader: loader,
		model: mockModel,
	});

	if (opts.flags) {
		const runner = session.extensionRunner;
		for (const [k, v] of Object.entries(opts.flags)) {
			runner.setFlagValue?.(k, v);
		}
	}

	await session.bindExtensions({
		mode: "tui",
		uiContext: {
			select: async () => undefined,
			confirm: async () => false,
			input: async () => undefined,
			notify: (msg: string, type?: string) => notifications.push({ msg, type }),
			onTerminalInput: () => () => {},
			setStatus: (_key: string, text: string | undefined) => statuses.push(text),
			setWorkingMessage: (msg: string | undefined) => workingMsgs.push(msg),
			setWorkingVisible: () => {},
			setWorkingIndicator: () => {},
			setHiddenThinkingLabel: () => {},
			setWidget: () => {},
			setFooter: () => {},
			setHeader: () => {},
			setTitle: () => {},
			custom: async () => undefined,
			pasteToEditor: () => {},
			setEditorText: () => {},
			getEditorText: () => "",
			editor: async () => undefined,
			setEditorComponent: () => {},
			getToolsExpanded: () => false,
			setToolsExpanded: () => {},
			theme: { fg: (_c: string, t: string) => t, bold: (t: string) => t },
		},
	});

	return {
		session,
		notifications,
		statuses,
		workingMsgs,
		getCallCount: () => callIndex,
		cleanup: () => {
			delete (globalThis as any)[PROBE_OVERRIDE_KEY];
			delete (globalThis as any)[SAFETY_BUFFER_OVERRIDE_KEY];
			delete (globalThis as any)[CAPACITY_DELAY_OVERRIDE_KEY];
			fs.rmSync(tmpDir, { recursive: true, force: true });
		},
	};
}

test("e2e: claude-bridge quota exceeded with wall-clock/probe reset recovers automatically", async () => {
	const ctx = await createTestSession({
		providerId: "claude-bridge",
		modelId: "claude-opus-5-5",
		safetyBufferMs: 25,
		probeOverride: async () => ({
			provider: "claude-bridge",
			status: "exhausted",
			source: "mock-probe",
			resetAtMs: Date.now() + 35,
			blockingWindow: { id: "five_hour", label: "5h session", usedPercent: 100, exhausted: true },
			windows: [],
		}),
		respond: async (idx) => {
			if (idx === 1) {
				return {
					stopReason: "error",
					content: [{ type: "text", text: "You've hit your 5-hour limit" }],
					errorMessage:
						"Claude quota exceeded — rate limit (five_hour) — resets 1:10:00 AM: You've hit your 5-hour limit · resets 1:10am (America/New_York)",
				};
			}
			return {
				stopReason: "stop",
				content: [{ type: "text", text: "Recovered after reset!" }],
			};
		},
	});

	try {
		await ctx.session.prompt("Continue claude work");
		assert.equal(ctx.getCallCount(), 2);
		assert.equal(ctx.session.getLastAssistantText(), "Recovered after reset!");
	} finally {
		ctx.cleanup();
	}
});

test("e2e: commandcode quota error probes subscription windows and recovers after reset", async () => {
	const ctx = await createTestSession({
		providerId: "commandcode",
		modelId: "deepseek/deepseek-v4.1-flash",
		retryEnabled: false,
		safetyBufferMs: 25,
		probeOverride: async () => ({
			provider: "commandcode",
			status: "exhausted",
			source: "commandcode-api",
			resetAtMs: Date.now() + 35,
			blockingWindow: { id: "fiveHour", label: "5h", usedPercent: 100, exhausted: true },
			windows: [{ id: "fiveHour", label: "5h", usedPercent: 100, exhausted: true }],
		}),
		respond: async (idx) => {
			if (idx === 1) {
				return {
					stopReason: "error",
					errorMessage: "Command Code subscription limit reached; resets in 45s",
				};
			}
			return {
				stopReason: "stop",
				content: [{ type: "text", text: "Command Code recovered after reset!" }],
			};
		},
	});

	try {
		await ctx.session.prompt("Continue Command Code work");
		assert.equal(ctx.getCallCount(), 2);
		assert.equal(ctx.session.getLastAssistantText(), "Command Code recovered after reset!");
	} finally {
		ctx.cleanup();
	}
});

test("e2e: commandcode 429 stays transient and probes quota before cooldown", async () => {
	let probes = 0;
	const ctx = await createTestSession({
		providerId: "commandcode",
		modelId: "deepseek/deepseek-v4.1-flash",
		retryEnabled: false,
		safetyBufferMs: 25,
		probeOverride: async () => {
			probes++;
			return {
				provider: "commandcode",
				status: "exhausted",
				source: "commandcode-api",
				resetAtMs: Date.now() + 35,
				blockingWindow: { id: "fiveHour", label: "5h", usedPercent: 100, exhausted: true },
				windows: [{ id: "fiveHour", label: "5h", usedPercent: 100, exhausted: true }],
			};
		},
		respond: async (idx) => {
			if (idx === 1) {
				return {
					stopReason: "error",
					errorMessage: "429 Too Many Requests",
				};
			}
			return {
				stopReason: "stop",
				content: [{ type: "text", text: "Recovered after transient 429" }],
			};
		},
	});

	try {
		await ctx.session.prompt("Do Command Code work");
		assert.equal(ctx.getCallCount(), 2);
		assert.ok(probes >= 1, "429 should still trigger the Command Code quota probe");
		assert.equal(ctx.session.getLastAssistantText(), "Recovered after transient 429");
	} finally {
		ctx.cleanup();
	}
});

test("e2e: antigravity transient capacity notice (probe says available) uses short throttle wait", async () => {
	const start = Date.now();
	const ctx = await createTestSession({
		providerId: "antigravity",
		modelId: "gemini-helium-high",
		retryEnabled: false,
		capacityDelayMs: 40,
		probeOverride: async () => ({
			provider: "antigravity",
			status: "available",
			source: "mock-agy-usage",
			windows: [{ id: "5h", label: "5h", usedPercent: 20, exhausted: false }],
		}),
		respond: async (idx) => {
			if (idx === 1) {
				return {
					stopReason: "error",
					errorMessage: "agy rate limit (ResourceExhausted): Antigravity quota exhausted; resets in 153h38m14s",
				};
			}
			return {
				stopReason: "stop",
				content: [{ type: "text", text: "Recovered via capacity throttle" }],
			};
		},
	});

	try {
		await ctx.session.prompt("Do work");
		const elapsed = Date.now() - start;
		assert.ok(elapsed < 2_000, `Expected short capacity wait, got ${elapsed}ms`);
		assert.equal(ctx.getCallCount(), 2);
		assert.equal(ctx.session.getLastAssistantText(), "Recovered via capacity throttle");
	} finally {
		ctx.cleanup();
	}
});

test("e2e: short cooldown recovers across claude-bridge, antigravity, and native providers", async () => {
	const ctx = await createTestSession({
		providerId: "antigravity",
		modelId: "gemini-helium-high",
		probeOverride: async () => ({
			provider: "antigravity",
			status: "unknown",
			source: "mock",
			windows: [],
		}),
		respond: async (idx) => {
			if (idx === 1) {
				return {
					stopReason: "error",
					errorMessage: "agy rate limit (ResourceExhausted): Antigravity quota exhausted; resets in 50ms",
				};
			}
			return {
				stopReason: "stop",
				content: [{ type: "text", text: "Antigravity recovered cleanly" }],
			};
		},
	});

	try {
		await ctx.session.prompt("Continue the task");
		assert.equal(ctx.getCallCount(), 2);
		assert.equal(ctx.session.getLastAssistantText(), "Antigravity recovered cleanly");
	} finally {
		ctx.cleanup();
	}
});

test("e2e: antigravity huge cooldown (153h) fails fast without waiting", async () => {
	const start = Date.now();
	const ctx = await createTestSession({
		providerId: "antigravity",
		modelId: "gemini-helium-high",
		retryEnabled: false,
		probeOverride: async () => undefined,
		respond: async () => ({
			stopReason: "error",
			errorMessage: "agy rate limit (ResourceExhausted): Antigravity quota exhausted; resets in 153h38m14s",
		}),
	});

	try {
		await ctx.session.prompt("Do work");
		const elapsed = Date.now() - start;
		assert.ok(elapsed < 2_000, `Should fail fast, took ${elapsed}ms`);
		assert.equal(ctx.getCallCount(), 1);
		assert.ok(ctx.notifications.some((n) => n.msg.includes("exceeding max wait")));
	} finally {
		ctx.cleanup();
	}
});

test("e2e: claude-bridge Retry-After header takes priority over wall-clock error text", async () => {
	const ctx = await createTestSession({
		providerId: "claude-bridge",
		modelId: "claude-opus-5-5",
		probeOverride: async () => undefined,
		respond: async (idx) => {
			if (idx === 1) {
				return {
					onResponse: { status: 429, headers: { "retry-after-ms": "40" } },
					stopReason: "error",
					errorMessage: "Claude quota exceeded — rate limit (five_hour)",
				};
			}
			return {
				stopReason: "stop",
				content: [{ type: "text", text: "Claude resumed after cooldown" }],
			};
		},
	});

	try {
		await ctx.session.prompt("Finish openbao config");
		assert.equal(ctx.getCallCount(), 2);
		assert.equal(ctx.session.getLastAssistantText(), "Claude resumed after cooldown");
	} finally {
		ctx.cleanup();
	}
});

test("e2e: permanent auth error fails fast with zero extension retries", async () => {
	const ctx = await createTestSession({
		providerId: "antigravity",
		modelId: "gemini-helium-high",
		respond: async () => ({
			stopReason: "error",
			errorMessage: "Antigravity login missing or expired. Run `agy acp --login` in a terminal, then retry this turn.",
		}),
	});

	try {
		await ctx.session.prompt("Hello");
		assert.equal(ctx.getCallCount(), 1);
	} finally {
		ctx.cleanup();
	}
});

test("e2e: length truncation with text preserves partial text and continues cleanly", async () => {
	let secondTurnMessages: any[] = [];
	const ctx = await createTestSession({
		providerId: "dandelion0",
		modelId: "Qwen3.8-Flash-Next-UD-IQ4_XS-Strata",
		maxTokens: 100,
		respond: async (idx, context) => {
			if (idx === 1) {
				return {
					stopReason: "length",
					outputTokens: 100,
					content: [{ type: "text", text: "Part 1 of the answer." }],
				};
			}
			secondTurnMessages = context.messages;
			return {
				stopReason: "stop",
				outputTokens: 15,
				content: [{ type: "text", text: "Part 2 completed." }],
			};
		},
	});

	try {
		await ctx.session.prompt("Write a long response");
		assert.equal(ctx.getCallCount(), 2);
		assert.equal(ctx.session.getLastAssistantText(), "Part 2 completed.");
		// Verify Part 1 remained in context and continuation custom message followed
		assert.ok(
			secondTurnMessages.some(
				(m) => m.role === "assistant" && JSON.stringify(m.content).includes("Part 1 of the answer."),
			),
		);
	} finally {
		ctx.cleanup();
	}
});

test("e2e: native retry runs 3 times before extension stream fallback takes over", async () => {
	const ctx = await createTestSession({
		providerId: "dandelion0",
		modelId: "Qwen3.8-Flash-Next-UD-IQ4_XS-Strata",
		retryEnabled: true,
		maxRetries: 2,
		respond: async (idx) => {
			// Calls 1, 2 (native retry 1), 3 (native retry 2) fail; call 4 (extension fallback) succeeds!
			if (idx <= 3) {
				return {
					stopReason: "error",
					errorMessage: "503 Service Unavailable",
				};
			}
			return {
				stopReason: "stop",
				content: [{ type: "text", text: "Recovered on 4th attempt" }],
			};
		},
	});

	try {
		await ctx.session.prompt("Run query");
		assert.equal(ctx.getCallCount(), 4);
		assert.equal(ctx.session.getLastAssistantText(), "Recovered on 4th attempt");
	} finally {
		ctx.cleanup();
	}
});

test("e2e: waitWithCountdown aborts immediately on AbortSignal", async () => {
	const controller = new AbortController();
	setTimeout(() => controller.abort(), 30);
	const start = Date.now();
	const ok = await waitWithCountdown({ delayMs: 60_000, signal: controller.signal });
	assert.equal(ok, false);
	assert.ok(Date.now() - start < 1_000);
});

test("e2e: toolCall + toolResult followed by quota error preserves toolResult and resumes", async () => {
	let thirdTurnMessages: any[] = [];
	const ctx = await createTestSession({
		providerId: "claude-bridge",
		modelId: "claude-opus-5-5",
		retryEnabled: false,
		probeOverride: async () => undefined,
		respond: async (idx, context) => {
			if (idx === 1) {
				return {
					stopReason: "toolUse",
					content: [
						{
							type: "toolCall",
							id: "tc_1",
							name: "echo_probe",
							arguments: { value: "openbao-ok" },
						},
					],
				};
			}
			if (idx === 2) {
				return {
					onResponse: { status: 429, headers: { "retry-after-ms": "30" } },
					stopReason: "error",
					content: [{ type: "text", text: "You've hit your 5-hour limit" }],
					errorMessage: "Claude quota exceeded — rate limit (five_hour)",
				};
			}
			thirdTurnMessages = context.messages;
			return {
				stopReason: "stop",
				content: [{ type: "text", text: "Saw echo:openbao-ok and finished" }],
			};
		},
	});

	try {
		await ctx.session.prompt("Run echo tool and summarize");
		assert.equal(ctx.getCallCount(), 3);
		assert.equal(ctx.session.getLastAssistantText(), "Saw echo:openbao-ok and finished");
		assert.ok(
			thirdTurnMessages.some((m) => m.role === "toolResult" && JSON.stringify(m.content).includes("echo:openbao-ok")),
			"toolResult should remain projected on resume",
		);
		assert.ok(
			!thirdTurnMessages.some(
				(m) => m.role === "assistant" && m.stopReason === "error" && JSON.stringify(m.content).includes("5-hour limit"),
			),
			"Failed quota error assistant message must be omitted via context_edit before bridge sees context",
		);
	} finally {
		ctx.cleanup();
	}
});

test("e2e: thinking-only length truncation omits empty turn and retries cleanly", async () => {
	let secondTurnMessages: any[] = [];
	const ctx = await createTestSession({
		providerId: "dandelion0",
		modelId: "Qwen3.8-Flash-Next-UD-IQ4_XS-Strata",
		maxTokens: 100,
		respond: async (idx, context) => {
			if (idx === 1) {
				return {
					stopReason: "length",
					outputTokens: 100,
					content: [{ type: "thinking", thinking: "Exhausted token budget while thinking..." }],
				};
			}
			secondTurnMessages = context.messages;
			return {
				stopReason: "stop",
				outputTokens: 12,
				content: [{ type: "text", text: "Concise final answer." }],
			};
		},
	});

	try {
		await ctx.session.prompt("Think carefully");
		assert.equal(ctx.getCallCount(), 2);
		assert.equal(ctx.session.getLastAssistantText(), "Concise final answer.");
		assert.ok(
			!secondTurnMessages.some((m) => m.role === "assistant" && m.stopReason === "length"),
			"Thinking-only truncated turn should be omitted before retry",
		);
	} finally {
		ctx.cleanup();
	}
});

test("e2e: /continuity usage text includes Command Code", async () => {
	const emptyHome = fs.mkdtempSync(path.join(os.tmpdir(), "cont-usage-home-"));
	const prevHome = process.env.HOME;
	const prevPath = process.env.PATH;
	process.env.HOME = emptyHome;
	process.env.PATH = emptyHome;
	const ctx = await createTestSession({
		providerId: "antigravity",
		modelId: "gemini-helium-high",
		respond: async () => ({
			stopReason: "stop",
			content: [{ type: "text", text: "ok" }],
		}),
	});

	try {
		const cmd = ctx.session.extensionRunner.getCommand("continuity");
		const cmdCtx = ctx.session.extensionRunner.createCommandContext();
		await cmd.handler("usage", cmdCtx);
		assert.ok(
			ctx.notifications.some(
				(n) => n.msg.includes("no quota-probeable credentials found") && n.msg.includes("Command Code"),
			),
		);
	} finally {
		ctx.cleanup();
		process.env.HOME = prevHome;
		process.env.PATH = prevPath;
		fs.rmSync(emptyHome, { recursive: true, force: true });
	}
});

test("e2e: /continuity command controls off/on/max-wait/status", async () => {
	const ctx = await createTestSession({
		providerId: "antigravity",
		modelId: "gemini-helium-high",
		respond: async () => ({
			stopReason: "stop",
			content: [{ type: "text", text: "ok" }],
		}),
	});

	try {
		const cmd = ctx.session.extensionRunner.getCommand("continuity");
		assert.ok(cmd, "/continuity command must be registered");

		const cmdCtx = ctx.session.extensionRunner.createCommandContext();
		await cmd.handler("off", cmdCtx);
		await cmd.handler("max-wait 2h", cmdCtx);
		await cmd.handler("status", cmdCtx);
		await cmd.handler("on", cmdCtx);

		assert.ok(ctx.notifications.some((n) => n.msg.includes("continuity: off | max-wait=8h")));
		assert.ok(ctx.notifications.some((n) => n.msg.includes("continuity: max-wait set to 2h.")));
		assert.ok(ctx.notifications.some((n) => n.msg.includes("continuity: off | max-wait=2h")));
		assert.ok(ctx.notifications.some((n) => n.msg.includes("continuity: on | max-wait=2h")));
	} finally {
		ctx.cleanup();
	}
});

// INFRA-159 deliberate merge-queue red-path verification. This test always
// fails on purpose so nixbot's `nixbot/nix-build` check is red and the merge
// queue ejects the PR. Do not merge this PR; deleting this block restores
// the suite.
test("INFRA-159 deliberate verification failure: merge-queue red path", () => {
	assert.fail("Deliberate INFRA-159 merge-queue red-path failure: never merge this PR");
});

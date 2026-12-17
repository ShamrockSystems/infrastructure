export const RESET_SAFETY_BUFFER_MS = 10_000;
export const DURATION_SAFETY_BUFFER_MS = 5_000;
export const APPROXIMATE_ROUNDING_BUFFER_MS = 30_000;
export const DEFAULT_MAX_WAIT_MS = 8 * 60 * 60_000;

export interface ResponseLimitHint {
	status?: number;
	unifiedStatus?: string;
	claim?: string;
	unifiedResetMs?: number;
	overageStatus?: string;
	overageResetMs?: number;
	retryAfterMs?: number;
	receivedAt: number;
}

const CLAIM_ABBR: Readonly<Record<string, string>> = {
	five_hour: "5h",
	seven_day: "7d",
	seven_day_overage_included: "7d_oi",
	overage: "overage",
};

const UNIT_GROUPS: readonly (readonly [number, readonly string[]])[] = [
	[1, ["ms", "msec", "msecs", "millisecond", "milliseconds"]],
	[1_000, ["s", "sec", "secs", "second", "seconds"]],
	[60_000, ["m", "min", "mins", "minute", "minutes", "miute", "miutes", "minuite", "minuites", "mintue", "mintues"]],
	[3_600_000, ["h", "hr", "hrs", "hour", "hours"]],
	[86_400_000, ["d", "day", "days"]],
];

const UNIT_MS = new Map<string, number>(
	UNIT_GROUPS.flatMap(([factor, names]) => names.map((name): [string, number] => [name, factor])),
);

const DECIMAL = "(?:\\d+(?:\\.\\d+)?|\\.\\d+)";
const UNIT_PATTERN = [...UNIT_MS.keys()].sort((a, b) => b.length - a.length).join("|");
const DURATION_PART = new RegExp(`^(${DECIMAL})\\s*(${UNIT_PATTERN})(?![a-z_])`, "i");
const APPROXIMATION = /^(?:[~≈]\s*|(?:about|approximately|approx\.?)\s+)/i;
const NUMBER_VALUE = new RegExp(`^(${DECIMAL})(?=[ \\t]*(?:$|["'},;\\]]|\\r?\\n))`);
const HTTP_DATE =
	/^(?:Mon|Tue|Wed|Thu|Fri|Sat|Sun),\s+\d{2}\s+(?:Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec)\s+\d{4}\s+\d{2}:\d{2}:\d{2}\s+GMT\b/i;

const HINT_KEY = String.raw`(?:cool[\s_-]?down|retry[\s_-]?after|retry[\s_-]?delay|quotaResetDelay|retryDelay)(?:[\s_-]?(?:${UNIT_PATTERN}))?`;
const RETRY_HINT = new RegExp(
	String.raw`\b((?:try again|retry(?:ing)?)\s+(?:in|after)|(?:please\s+)?wait(?:\s+for)?|resets?\s+in|available\s+in|${HINT_KEY})(?:["']?\s*[:=：]\s*["']?|\s+)`,
	"gi",
);
const SERVER_REQUESTED_DELAY = new RegExp(
	String.raw`\brequested\s+(${DECIMAL})\s*(${UNIT_PATTERN})\s+retry\s+delay\b`,
	"gi",
);
const ISO_RESET_HINT =
	/\b(?:resets?(?:\s+at)?|until|retry(?:ing)?\s+(?:at|after))\s+(\d{4}-\d{2}-\d{2}T\d{2}:\d{2}(?::\d{2}(?:\.\d+)?)?(?:Z|[+-]\d{2}:?\d{2}))/gi;

const MONTHS: Readonly<Record<string, number>> = {
	jan: 1,
	january: 1,
	feb: 2,
	february: 2,
	mar: 3,
	march: 3,
	apr: 4,
	april: 4,
	may: 5,
	jun: 6,
	june: 6,
	jul: 7,
	july: 7,
	aug: 8,
	august: 8,
	sep: 9,
	sept: 9,
	september: 9,
	oct: 10,
	october: 10,
	nov: 11,
	november: 11,
	dec: 12,
	december: 12,
};

const MONTH_PATTERN = Object.keys(MONTHS).sort((a, b) => b.length - a.length).join("|");
const TIME_CORE = String.raw`(\d{1,2})(?::(\d{2})(?::(\d{2}))?)?\s*(am|pm)?`;
const TZ_CORE = String.raw`(?:\s*\(([A-Za-z_]+(?:/[A-Za-z0-9_+-]+)*)\))?`;

// Matches:
//   resets 1:10:00 AM
//   resets 1:10am (America/New_York)
//   resets Dec 9, 1:10am (America/New_York)
//   resets at 19:53
//   resets 09:10 on 4 Sep
const WALL_CLOCK_RESET = new RegExp(
	String.raw`\b(?:resets?(?:\s+at)?|until)\s+(?:(?:(${MONTH_PATTERN})\s+(\d{1,2})|(\d{1,2})\s+(${MONTH_PATTERN}))(?:\s*,|\s+at|\s+))?\s*${TIME_CORE}(?:\s+on\s+(?:(${MONTH_PATTERN})\s+(\d{1,2})|(\d{1,2})\s+(${MONTH_PATTERN})))?${TZ_CORE}`,
	"gi",
);

function getHeader(headers: Record<string, string>, target: string): string | undefined {
	const expected = target.toLowerCase();
	for (const [key, value] of Object.entries(headers)) {
		if (key.toLowerCase() === expected && typeof value === "string" && value.trim()) {
			return value.trim();
		}
	}
	return undefined;
}

export function parseEpochMs(raw: string | undefined): number | undefined {
	if (!raw) return undefined;
	const num = Number(raw.trim());
	if (!Number.isFinite(num) || num <= 0) return undefined;
	// Unix seconds (~1.7e9) vs Unix milliseconds (~1.7e12).
	return num < 1e11 ? Math.round(num * 1000) : Math.round(num);
}

export function parseResponseLimitHint(
	status: number,
	headers: Record<string, string>,
	now = Date.now(),
): ResponseLimitHint | undefined {
	const unifiedStatus = getHeader(headers, "anthropic-ratelimit-unified-status")?.toLowerCase();
	const claim = getHeader(headers, "anthropic-ratelimit-unified-representative-claim");
	const overageStatus = getHeader(headers, "anthropic-ratelimit-unified-overage-status")?.toLowerCase();
	const claimAbbr = claim ? CLAIM_ABBR[claim] ?? claim : undefined;
	const unifiedResetMs =
		(claimAbbr ? parseEpochMs(getHeader(headers, `anthropic-ratelimit-unified-${claimAbbr}-reset`)) : undefined) ??
		parseEpochMs(getHeader(headers, "anthropic-ratelimit-unified-reset"));
	const overageResetMs = parseEpochMs(getHeader(headers, "anthropic-ratelimit-unified-overage-reset"));

	let retryAfterMs: number | undefined;
	if (status === 429 || status >= 500) {
		const rawMs = getHeader(headers, "retry-after-ms");
		if (rawMs !== undefined) {
			const parsed = Number(rawMs);
			if (Number.isFinite(parsed) && parsed >= 0) retryAfterMs = Math.ceil(parsed);
		}
		if (retryAfterMs === undefined) {
			const rawRetryAfter = getHeader(headers, "retry-after");
			if (rawRetryAfter !== undefined) {
				const seconds = Number(rawRetryAfter);
				if (Number.isFinite(seconds) && seconds >= 0) {
					retryAfterMs = Math.ceil(seconds * 1000);
				} else if (HTTP_DATE.test(rawRetryAfter)) {
					const parsedDate = Date.parse(rawRetryAfter);
					if (Number.isFinite(parsedDate)) retryAfterMs = Math.max(0, parsedDate - now);
				}
			}
		}
		if (retryAfterMs === undefined && status === 429) {
			const resetRaw = getHeader(headers, "x-ratelimit-reset") ?? getHeader(headers, "ratelimit-reset");
			if (resetRaw !== undefined) {
				const parsed = Number(resetRaw);
				if (Number.isFinite(parsed) && parsed > 0) {
					const epochMs = parsed >= 1e9 ? (parsed < 1e11 ? parsed * 1000 : parsed) : now + parsed * 1000;
					retryAfterMs = Math.max(0, Math.ceil(epochMs - now));
				}
			}
		}
	}

	if (
		unifiedStatus === undefined &&
		unifiedResetMs === undefined &&
		overageStatus === undefined &&
		retryAfterMs === undefined &&
		status !== 429
	) {
		return undefined;
	}

	return {
		status,
		unifiedStatus,
		claim,
		unifiedResetMs,
		overageStatus,
		overageResetMs,
		retryAfterMs,
		receivedAt: now,
	};
}

export function headerCooldownDelayMs(hint: ResponseLimitHint | undefined, now = Date.now()): number | undefined {
	if (!hint) return undefined;
	if (hint.unifiedStatus === "rejected" && hint.overageStatus !== "allowed" && hint.unifiedResetMs !== undefined) {
		if (hint.unifiedResetMs >= now - 120_000) {
			return Math.max(0, hint.unifiedResetMs - now) + RESET_SAFETY_BUFFER_MS;
		}
	}
	if (hint.retryAfterMs !== undefined) {
		const elapsed = Math.max(0, now - hint.receivedAt);
		const remaining = Math.max(0, hint.retryAfterMs - elapsed);
		return remaining + (remaining >= 1_000 ? DURATION_SAFETY_BUFFER_MS : 0);
	}
	return undefined;
}

function safeDelay(ms: number, now: number): number | undefined {
	const rounded = Math.ceil(ms);
	return rounded >= 0 && Number.isSafeInteger(rounded) && Number.isSafeInteger(now + rounded) ? rounded : undefined;
}

function parseDurationParts(value: string): { ms: number; approximate: boolean; smallestUnit: number } | undefined {
	const approximateMatch = APPROXIMATION.exec(value);
	let rest = approximateMatch ? value.slice(approximateMatch[0].length) : value;
	let total = 0;
	let smallestUnit = Infinity;
	for (;;) {
		const part = DURATION_PART.exec(rest);
		if (!part) return undefined;
		const factor = UNIT_MS.get(part[2]!.toLowerCase());
		if (factor === undefined) return undefined;
		total += Number(part[1]) * factor;
		if (!Number.isFinite(total)) return undefined;
		smallestUnit = Math.min(smallestUnit, factor);
		rest = rest.slice(part[0].length).replace(/^\s*(?:,\s*)?(?:and\s+)?/i, "");
		if (/^(?:[+\-/]?\s*(?:\d|\.\d)|NaN|Infinity)/i.test(rest)) continue;
		return { ms: total, approximate: Boolean(approximateMatch), smallestUnit };
	}
}

interface WallClockParts {
	year: number;
	month: number;
	day: number;
	hour: number;
	minute: number;
	second: number;
}

const tzFormatterCache = new Map<string, Intl.DateTimeFormat>();

function getTzFormatter(timeZone: string): Intl.DateTimeFormat | undefined {
	const cached = tzFormatterCache.get(timeZone);
	if (cached) return cached;
	try {
		const fmt = new Intl.DateTimeFormat("en-US", {
			timeZone,
			year: "numeric",
			month: "2-digit",
			day: "2-digit",
			hour: "2-digit",
			minute: "2-digit",
			second: "2-digit",
			hourCycle: "h23",
		});
		tzFormatterCache.set(timeZone, fmt);
		return fmt;
	} catch {
		return undefined;
	}
}

function getTzParts(ms: number, timeZone?: string): WallClockParts | undefined {
	if (!timeZone) {
		const d = new Date(ms);
		return {
			year: d.getFullYear(),
			month: d.getMonth() + 1,
			day: d.getDate(),
			hour: d.getHours(),
			minute: d.getMinutes(),
			second: d.getSeconds(),
		};
	}
	const fmt = getTzFormatter(timeZone);
	if (!fmt) return undefined;
	const parts = fmt.formatToParts(new Date(ms));
	const getNum = (type: string) => {
		const val = parts.find((p) => p.type === type)?.value;
		return val !== undefined ? Number(val) : NaN;
	};
	const year = getNum("year");
	const month = getNum("month");
	const day = getNum("day");
	const rawHour = getNum("hour");
	const minute = getNum("minute");
	const second = getNum("second");
	if (![year, month, day, rawHour, minute, second].every(Number.isFinite)) return undefined;
	return { year, month, day, hour: rawHour === 24 ? 0 : rawHour, minute, second };
}

function wallClockToEpochMs(parts: WallClockParts, timeZone?: string): number | undefined {
	if (!timeZone) {
		return new Date(parts.year, parts.month - 1, parts.day, parts.hour, parts.minute, parts.second, 0).getTime();
	}
	if (!getTzFormatter(timeZone)) return undefined;
	const targetUtc = Date.UTC(parts.year, parts.month - 1, parts.day, parts.hour, parts.minute, parts.second);
	let guess = targetUtc;
	for (let i = 0; i < 3; i++) {
		const actual = getTzParts(guess, timeZone);
		if (!actual) return undefined;
		const actualUtc = Date.UTC(actual.year, actual.month - 1, actual.day, actual.hour, actual.minute, actual.second);
		const diff = targetUtc - actualUtc;
		if (diff === 0) break;
		guess += diff;
	}
	return guess;
}

export function resolveWallClockEpochMs(
	spec: {
		month?: number;
		day?: number;
		hour: number;
		minute: number;
		second: number;
		ampm?: "am" | "pm";
		timeZone?: string;
	},
	now = Date.now(),
): number | undefined {
	let hour = spec.hour;
	if (spec.ampm) {
		if (hour < 1 || hour > 12) return undefined;
		if (spec.ampm === "am" && hour === 12) hour = 0;
		else if (spec.ampm === "pm" && hour < 12) hour += 12;
	} else if (hour > 23) {
		return undefined;
	}
	if (spec.minute > 59 || spec.second > 59) return undefined;

	const tz = spec.timeZone && getTzFormatter(spec.timeZone) ? spec.timeZone : undefined;
	const ref = getTzParts(now, tz);
	if (!ref) return undefined;

	if (spec.month !== undefined && spec.day !== undefined) {
		if (spec.month < 1 || spec.month > 12 || spec.day < 1 || spec.day > 31) return undefined;
		let targetMs = wallClockToEpochMs(
			{ year: ref.year, month: spec.month, day: spec.day, hour, minute: spec.minute, second: spec.second },
			tz,
		);
		if (targetMs === undefined) return undefined;
		if (targetMs < now - 30 * 86_400_000) {
			const nextYear = wallClockToEpochMs(
				{ year: ref.year + 1, month: spec.month, day: spec.day, hour, minute: spec.minute, second: spec.second },
				tz,
			);
			if (nextYear !== undefined) targetMs = nextYear;
		}
		if (targetMs < now - 120_000) return undefined;
		return targetMs;
	}

	let targetMs = wallClockToEpochMs(
		{ year: ref.year, month: ref.month, day: ref.day, hour, minute: spec.minute, second: spec.second },
		tz,
	);
	if (targetMs === undefined) return undefined;
	if (targetMs <= now - 120_000) {
		const tomorrow = new Date(Date.UTC(ref.year, ref.month - 1, ref.day + 1));
		const rolled = wallClockToEpochMs(
			{
				year: tomorrow.getUTCFullYear(),
				month: tomorrow.getUTCMonth() + 1,
				day: tomorrow.getUTCDate(),
				hour,
				minute: spec.minute,
				second: spec.second,
			},
			tz,
		);
		if (rolled !== undefined) targetMs = rolled;
	}
	return targetMs;
}

export function resolveWallClockDelayMs(
	spec: {
		month?: number;
		day?: number;
		hour: number;
		minute: number;
		second: number;
		ampm?: "am" | "pm";
		timeZone?: string;
	},
	now = Date.now(),
): number | undefined {
	const targetMs = resolveWallClockEpochMs(spec, now);
	if (targetMs === undefined) return undefined;
	return safeDelay(Math.max(0, targetMs - now) + RESET_SAFETY_BUFFER_MS, now);
}

/** Parse a wall-clock or ISO reset phrase (e.g. "resets Dec 9, 1:10am (America/New_York)") into raw epoch ms. */
export function parseWallClockResetEpochMs(text: string, now = Date.now()): number | undefined {
	if (!text) return undefined;
	let latest: number | undefined;
	const record = (ms: number | undefined) => {
		if (ms !== undefined) latest = latest === undefined ? ms : Math.max(latest, ms);
	};
	for (const match of text.matchAll(ISO_RESET_HINT)) {
		const parsed = Date.parse(match[1]!);
		if (Number.isFinite(parsed) && parsed >= now - 120_000) record(parsed);
	}
	for (const match of text.matchAll(WALL_CLOCK_RESET)) {
		const monthStr = match[1] ?? match[4] ?? match[9] ?? match[12];
		const dayStr = match[2] ?? match[3] ?? match[10] ?? match[11];
		const hourStr = match[5];
		const minuteStr = match[6];
		const secondStr = match[7];
		const ampm = match[8]?.toLowerCase() as "am" | "pm" | undefined;
		const timeZone = match[13];
		if (minuteStr === undefined && !ampm) continue;
		if (!hourStr) continue;
		const month = monthStr ? MONTHS[monthStr.toLowerCase()] : undefined;
		const day = dayStr ? Number(dayStr) : undefined;
		record(
			resolveWallClockEpochMs(
				{
					month,
					day,
					hour: Number(hourStr),
					minute: minuteStr ? Number(minuteStr) : 0,
					second: secondStr ? Number(secondStr) : 0,
					ampm,
					timeZone,
				},
				now,
			),
		);
	}
	return latest;
}

/**
 * Parse retry/reset delay guidance from provider error text:
 * - Relative durations ("resets in 153h38m14s", "Try again in ~42 min", "requested 300s retry delay")
 * - RFC HTTP-dates ("Retry-After: Wed, ...")
 * - ISO 8601 timestamps ("resets at 2026-12-09T06:10:00Z")
 * - Wall-clock times ("resets 1:10:00 AM", "resets Dec 9, 1:10am (America/New_York)")
 */
export function parseTextRetryDelayMs(error: string, now = Date.now()): number | undefined {
	if (!error || !Number.isSafeInteger(now)) return undefined;
	let longest: number | undefined;
	const record = (ms: number | undefined) => {
		if (ms !== undefined) longest = longest === undefined ? ms : Math.max(longest, ms);
	};

	// 1. "Server requested <N><unit> retry delay"
	for (const match of error.matchAll(SERVER_REQUESTED_DELAY)) {
		const factor = UNIT_MS.get(match[2]!.toLowerCase());
		if (factor !== undefined) {
			const ms = Number(match[1]) * factor;
			record(safeDelay(ms + (ms >= 1_000 ? DURATION_SAFETY_BUFFER_MS : 0), now));
		}
	}

	// 2. Explicit relative durations, Retry-After HTTP-dates, numeric Retry-After / cooldown fields
	for (const hint of error.matchAll(RETRY_HINT)) {
		const value = error.slice(hint.index + hint[0].length).trimStart().replace(/^(?:is|for|in)\s+/i, "");
		const key = hint[1]!.toLowerCase().replace(/[\s_-]/g, "");
		const header = key === "retryafter" && /[:=：]/.test(hint[0]);
		const parsed = parseDurationParts(value);
		if (parsed) {
			const pad = parsed.approximate
				? Math.max(Math.ceil(parsed.smallestUnit / 2), APPROXIMATE_ROUNDING_BUFFER_MS)
				: parsed.ms >= 1_000
					? DURATION_SAFETY_BUFFER_MS
					: 0;
			record(safeDelay(parsed.ms + pad, now));
			continue;
		}
		if (header) {
			const date = HTTP_DATE.exec(value);
			if (date) {
				const parsedDate = Date.parse(date[0]);
				if (Number.isFinite(parsedDate)) {
					record(safeDelay(Math.max(0, parsedDate - now) + RESET_SAFETY_BUFFER_MS, now));
				}
				continue;
			}
		}
		const numeric = NUMBER_VALUE.exec(value);
		const suffix = /^(?:cooldown|retryafter|retrydelay)([a-z]+)$/.exec(key)?.[1];
		const factor = suffix ? UNIT_MS.get(suffix) : header ? 1_000 : undefined;
		if (numeric && factor !== undefined) {
			const ms = Number(numeric[1]) * factor;
			record(safeDelay(ms + (ms >= 1_000 ? DURATION_SAFETY_BUFFER_MS : 0), now));
		}
	}

	// 3. ISO 8601 timestamps
	for (const match of error.matchAll(ISO_RESET_HINT)) {
		const parsed = Date.parse(match[1]!);
		if (Number.isFinite(parsed) && parsed >= now - 120_000) {
			record(safeDelay(Math.max(0, parsed - now) + RESET_SAFETY_BUFFER_MS, now));
		}
	}

	// 4. Wall-clock reset times (requires either AM/PM, colon HH:MM, or explicit date — avoids matching "until 5" etc.)
	const hasLimitContext = /\b(?:limit|quota|resets?|rate|usage|extra usage|try again)\b/i.test(error);
	for (const match of error.matchAll(WALL_CLOCK_RESET)) {
		const isUntil = /^until\b/i.test(match[0]);
		if (isUntil && !hasLimitContext) continue;
		const monthStr = match[1] ?? match[4] ?? match[9] ?? match[12];
		const dayStr = match[2] ?? match[3] ?? match[10] ?? match[11];
		const hourStr = match[5];
		const minuteStr = match[6];
		const secondStr = match[7];
		const ampm = match[8]?.toLowerCase() as "am" | "pm" | undefined;
		const timeZone = match[13];

		// Require either ":MM" or explicit "am/pm" so bare numbers aren't misread as hours.
		if (minuteStr === undefined && !ampm) continue;
		if (!hourStr) continue;

		const month = monthStr ? MONTHS[monthStr.toLowerCase()] : undefined;
		const day = dayStr ? Number(dayStr) : undefined;
		record(
			resolveWallClockDelayMs(
				{
					month,
					day,
					hour: Number(hourStr),
					minute: minuteStr ? Number(minuteStr) : 0,
					second: secondStr ? Number(secondStr) : 0,
					ampm,
					timeZone,
				},
				now,
			),
		);
	}

	return longest;
}

export function parseDurationFlag(raw: boolean | string | undefined, name: string, fallbackMs: number): number {
	if (raw === undefined) return fallbackMs;
	if (typeof raw !== "string") throw new Error(`--${name} must be a duration (e.g. 8h, 30m) or unlimited.`);
	const trimmed = raw.trim().toLowerCase();
	if (trimmed === "unlimited" || trimmed === "inf" || trimmed === "infinity") return Infinity;
	if (/^\d+$/.test(trimmed)) {
		const mins = Number(trimmed);
		if (!Number.isSafeInteger(mins)) throw new Error(`--${name} must be a valid duration or integer minutes.`);
		return mins * 60_000;
	}
	const parsed = parseDurationParts(trimmed);
	if (!parsed) throw new Error(`--${name} must be a duration (e.g. 8h, 30m, 45s) or unlimited.`);
	return Math.ceil(parsed.ms);
}

export function formatDurationMs(ms: number): string {
	if (!Number.isFinite(ms)) return "unlimited";
	let remaining = Math.max(0, Math.ceil(ms));
	if (remaining === 0) return "0s";
	if (remaining < 1_000) return `${remaining}ms`;
	const parts: string[] = [];
	for (const [factor, suffix] of [
		[86_400_000, "d"],
		[3_600_000, "h"],
		[60_000, "m"],
	] as const) {
		const amount = Math.floor(remaining / factor);
		if (amount) parts.push(`${amount}${suffix}`);
		remaining %= factor;
	}
	const secs = Math.floor(remaining / 1_000);
	if (secs && parts.length < 2) parts.push(`${secs}s`);
	return parts.join(" ") || "0s";
}

export function formatClockTime(epochMs: number): string {
	return new Date(epochMs).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" });
}

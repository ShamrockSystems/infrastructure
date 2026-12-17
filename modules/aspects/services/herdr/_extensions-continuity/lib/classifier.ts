import type { AssistantMessage } from "@earendil-works/pi-ai";
import { headerCooldownDelayMs, parseTextRetryDelayMs, type ResponseLimitHint } from "./reset-time.ts";

export type TurnClassification =
	| { kind: "none" }
	| { kind: "permanent"; reason: string }
	| { kind: "truncation"; hasText: boolean; hasToolCall: boolean }
	| { kind: "cooldown"; delayMs: number; claim?: string; isSubscriptionLimit: boolean; retryableByPi: boolean }
	| { kind: "usage-limit"; claim?: string; retryableByPi: boolean }
	| { kind: "rate-limit-transient"; retryableByPi: boolean }
	| { kind: "stream-error"; retryableByPi: boolean }
	| { kind: "empty-response" }
	| { kind: "unknown-error"; retryableByPi: boolean }
	| { kind: "tool-tail" };

export interface ClassifierHelpers {
	isContextOverflow: (message: AssistantMessage, contextWindow?: number) => boolean;
	isRetryableAssistantError: (message: AssistantMessage) => boolean;
}

const PERMANENT_HTTP_STATUS = new Set([401, 402, 403, 404, 405, 407, 410, 413, 415, 422, 451, 501, 505]);

const PERMANENT_PATTERNS: readonly RegExp[] = [
	// Explicit cancellation / user abort
	/\bAbortError\b/i,
	/^(?:(?:Error|TypeError):\s*)?(?:aborted|cancelled|canceled)[.!]?$/i,
	/\buser[\s_-]+(?:cancel(?:led|ed)|aborted)\b|\b(?:cancel(?:led|ed)|aborted) by (?:the )?user\b/i,
	/\b(?:request|operation) (?:was )?(?:aborted|cancel(?:led|ed))\b(?! by (?:the )?(?:server|upstream|peer))/i,
	// Local JS errors
	/\b(?:TypeError:.*(?:cannot read|cannot set|is not a function)|ReferenceError:)/i,
	// Deterministic TLS certificate failures
	/certificate[\s\S]{0,80}?\b(?:expired|not yet valid|revoked|untrusted|self.?signed|unknown authority|altname|hostname mismatch)/i,
	/(?:self.?signed|untrusted) certificate/i,
	/unable to verify (?:the )?(?:first|leaf|server) certificate/i,
	/certificate.?verify.?failed|hostname\/ip does not match certificate/i,
	/\b(?:CERT_HAS_EXPIRED|CERT_NOT_YET_VALID|CERT_REVOKED|CERT_UNTRUSTED|DEPTH_ZERO_SELF_SIGNED_CERT|SELF_SIGNED_CERT_IN_CHAIN|UNABLE_TO_VERIFY_LEAF_SIGNATURE|ERR_TLS_CERT_ALTNAME_INVALID)\b/,
	/\bx509:/i,
	// Auth / login missing or expired across native logins, claude-bridge, and antigravity-bridge
	/unauthori[sz]ed|forbidden|authentication(?:_error|\s+required)?|permission[\s_-]*denied/i,
	/not\s+logged\s+in|please\s+(?:run\s+)?\/?(?:log[ -]?in|sign[ -]?in)|(?:must|need to)\s+(?:log[ -]?in|sign[ -]?in)|login[\s_-]*required|login\s+missing\s+or\s+expired|agy\s+acp\s+--login/i,
	/(?:invalid|missing|no)[\s_-]*(?:api[\s_-]*)?key\b|No API key for provider/i,
	/(?:access|refresh|auth|oauth)[\s_-]*(?:token|session)[\s_-]*(?:has[\s_-]*)?(?:expired|invalid|revoked)|(?:expired|invalid|revoked)[\s_-]*(?:access|refresh|auth)[\s_-]*token|invalid_grant|\bunauthenticated\b/i,
	// Command Code entitlement and stored-key refusals (their status is parentheses-wrapped).
	/\b(?:upgrade_required|MODEL_NOT_IN_PLAN|invalid_token)\b/i,
	/Command Code (?:Provider API access is required|refused this model for the current plan)/i,
	/\brejected\s+(?:the\s+)?stored\s+(?:api\s+)?key\b/i,
	// Request / schema / model / safety / refusal / over-cap prompt errors
	/invalid[\s_-]*(?:request|argument|param|max_(?:output_|completion_)?tokens|temperature|top_p|model|schema|tool|role)\b/i,
	/missing[\s_-]+(?:required[\s_-]+)?(?:param(?:eter)?|field)|unsupported[\s_-]+(?:param(?:eter)?|model|media|value|role)/i,
	/\bnot[\s_-]+found\b|not_found|model[\s_-]*(?:unavailable|does not exist)/i,
	/unprocessable[\s_-]+(?:entity|content)|validation[\s_-]+(?:error|failed)|malformed[\s_-]+(?:request|payload)/i,
	/content[\s_-]*filter|safety|policy[\s_-]*violation|ACP:\s*the model refused the request/i,
	/agy returned success but produced no model output|discards prompts past/i,
	/no plan limit was reported as reached/i,
];

const SUBSCRIPTION_LIMIT_PATTERNS: readonly RegExp[] = [
	/Claude quota exceeded/i,
	/rate limit \((?:five_hour|seven_day|seven_day_overage_included|overage)\)/i,
	/You've hit your (?:\d+-hour )?limit/i,
	/You're out of extra usage/i,
	/Antigravity quota exhausted|agy rate limit|RESOURCE_EXHAUSTED|ResourceExhausted|MODEL_CAPACITY_EXHAUSTED/i,
	/ChatGPT usage limit|usage_limit_reached|subscription_sharing_usage_limit_exceeded|subscription_sharing_workplace_individual_usage_limit_exceeded/i,
	/\busage[\s_-]?limit\b|GoUsageLimitError|FreeUsageLimitError|"code"\s*:\s*"?1308(?![0-9])/i,
	// Command Code subscription and credit limits are recoverable quota limits.
	/\b(?:subscription|credits?)[\s_-]*(?:usage[\s_-]*)?(?:limit|quota|exceeded|exhausted|reached|depleted)\b/i,
	/\b(?:subscription|credits?)\b[^\n]{0,60}\b(?:limit|quota|exceeded|exhausted|reached|depleted)\b/i,
	/\b(?:insufficient|out of|no)\s+credits?\b/i,
];

const TERMINAL_BILLING_PATTERN =
	/insufficient_quota|out of budget|available balance|credit balance is too low|billing[\s_-]*(?:hard[\s_-]*limit|disabled|inactive|required)|payment required/i;
const MONTHLY_LIMIT_PATTERN = /monthly usage limit reached/i;

const TRANSIENT_PATTERNS: readonly RegExp[] = [
	/overloaded|at capacity|high demand|rate.?limit|too many requests|service.?unavailable|temporarily unavailable|server.?error|internal.?error/i,
	/bad gateway|gateway timeout|temporarily overloaded|engine overloaded|system is busy|model is busy|server is busy/i,
	/ECONNRESET|ECONNREFUSED|ECONNABORTED|ETIMEDOUT|EPIPE|ENOTFOUND|EAI_AGAIN|UND_ERR_|ERR_HTTP2_|ERR_STREAM_|ERR_NETWORK_CHANGED/i,
	/network.?error|connection.?error|connection.?refused|connection.?lost|fetch failed|failed to fetch|network request failed|upstream.?connect|provider.?returned.?error/i,
	/client network socket disconnected|peer connection was lost|connection reset by peer/i,
	/tls (?:handshake )?(?:timeout|error|failed)|ssl (?:handshake )?(?:timeout|error|failed)/i,
	/socket hang up|socket connection was closed|websocket.?closed|websocket.?error|reset before headers/i,
	/premature (?:close|end)|unexpected (?:EOF|end of (?:stream|input|JSON))/i,
	/incomplete (?:stream|chunk|response)|stream ended without|stream ended before|http2 request did not get a response/i,
	/no response body|empty response body|\bstream error\b|RST_STREAM|GOAWAY|PROTOCOL_ERROR|aborted by the (?:server|upstream)/i,
	/timed? out|timeout|terminated|please retry|try your request again/i,
	// Bridge-specific transient / recoverable drops
	/Conversation replaced|stopped responding on the resumed conversation|Claude Code process exited|Claude Code failed|ACP connection is not running|agy driver (?:recycled|shut down) mid-turn/i,
];

const OUTPUT_TRUNCATION_ERROR: readonly RegExp[] = [
	/ACP:\s*response hit the token cap/i,
	/(?:output|response|completion).*(?:truncated|cut (?:off|short))/i,
	/(?:hit|reached|exceeded).*(?:output token(?:s)? (?:limit|cap)|max_(?:output|completion)_tokens|max_tokens)/i,
	/(?:finish[_ -]?reason|stop[_ -]?reason)\s*[:=]\s*(?:length|max_tokens)\b/i,
];

function extractHttpStatus(error: string): number | undefined {
	const match =
		/^(?:(?:[a-z]*Error|HTTP(?:\/[\d.]+)?)[:\s]+)*([45]\d{2})(?=\s|[;:,)\]}]|$)/i.exec(error) ??
		/\b(?:HTTP(?:\/\d(?:\.\d)?)?(?:[\s_-]+(?:error|status))?|status(?:[\s_-]*code)?|httpStatusCode)["']?\s*[:=(]?\s*["']?([45]\d{2})\b/i.exec(
			error,
		) ??
		/\b(?:API|provider) error\s*(?:\(\s*|:\s*)([45]\d{2})\b/i.exec(error) ??
		/\(\s*(?:(?:HTTP|status)(?:\s+error)?\s+)?([45]\d{2})(?=\s|\))[^)]*\)/i.exec(error);
	return match ? Number(match[1]) : undefined;
}

function inspectContent(message: AssistantMessage): {
	hasText: boolean;
	hasToolCall: boolean;
	lastType?: "text" | "thinking" | "toolCall";
} {
	if (!Array.isArray(message.content)) return { hasText: false, hasToolCall: false };
	let hasText = false;
	let hasToolCall = false;
	let lastType: "text" | "thinking" | "toolCall" | undefined;
	for (const block of message.content) {
		if (!block || typeof block !== "object") continue;
		if (block.type === "text" && typeof block.text === "string" && block.text.trim()) {
			hasText = true;
			lastType = "text";
		} else if (block.type === "toolCall") {
			hasToolCall = true;
			lastType = "toolCall";
		} else if (
			block.type === "thinking" &&
			(block.redacted || (typeof block.thinking === "string" && block.thinking.trim()))
		) {
			lastType = "thinking";
		}
	}
	return { hasText, hasToolCall, lastType };
}

export function usesStreamBudget(kind: TurnClassification["kind"]): boolean {
	return (
		kind === "stream-error" ||
		kind === "rate-limit-transient" ||
		kind === "empty-response" ||
		kind === "unknown-error"
	);
}

export function classifyTurn(
	message: AssistantMessage,
	contextWindow: number,
	helpers: ClassifierHelpers,
	hint?: ResponseLimitHint,
	now = Date.now(),
): TurnClassification {
	if (!message || typeof message !== "object") return { kind: "none" };
	if (message.stopReason === "aborted") return { kind: "none" };

	const { hasText, hasToolCall, lastType } = inspectContent(message);

	if (message.stopReason === "length") {
		return { kind: "truncation", hasText, hasToolCall };
	}

	if (message.stopReason === "error") {
		if (helpers.isContextOverflow(message, contextWindow)) {
			return { kind: "none" };
		}

		const error = typeof message.errorMessage === "string" ? message.errorMessage.trim() : "";
		const status = extractHttpStatus(error) ?? hint?.status;

		if (
			(status !== undefined && PERMANENT_HTTP_STATUS.has(status)) ||
			PERMANENT_PATTERNS.some((p) => p.test(error))
		) {
			return { kind: "permanent", reason: error || `HTTP ${status}` };
		}

		const headerMs = headerCooldownDelayMs(hint, now);
		const textMs = parseTextRetryDelayMs(error, now);
		const delayMs =
			hint?.unifiedStatus === "rejected" &&
			hint.overageStatus !== "allowed" &&
			hint.unifiedResetMs !== undefined &&
			headerMs !== undefined
				? headerMs
				: headerMs !== undefined && textMs !== undefined
					? Math.max(headerMs, textMs)
					: headerMs ?? textMs;

		const isSubscriptionLimit =
			(hint?.unifiedStatus === "rejected" && hint.overageStatus !== "allowed") ||
			SUBSCRIPTION_LIMIT_PATTERNS.some((p) => p.test(error));

		if (
			(TERMINAL_BILLING_PATTERN.test(error) && !isSubscriptionLimit && delayMs === undefined) ||
			(MONTHLY_LIMIT_PATTERN.test(error) && delayMs === undefined)
		) {
			return { kind: "permanent", reason: "account/billing quota exhausted" };
		}

		const retryableByPi = helpers.isRetryableAssistantError(message);

		if (delayMs !== undefined && (isSubscriptionLimit || delayMs > 15_000 || !retryableByPi)) {
			return {
				kind: "cooldown",
				delayMs,
				claim: hint?.claim,
				isSubscriptionLimit,
				retryableByPi,
			};
		}

		if (isSubscriptionLimit) {
			return { kind: "usage-limit", claim: hint?.claim, retryableByPi };
		}

		if (OUTPUT_TRUNCATION_ERROR.some((p) => p.test(error))) {
			return { kind: "truncation", hasText, hasToolCall };
		}

		if (status === 429 || /\brate[\s_-]?limit|too many requests\b/i.test(error)) {
			return { kind: "rate-limit-transient", retryableByPi };
		}

		if (
			(status !== undefined && (status === 408 || status === 409 || status === 425 || status >= 500)) ||
			retryableByPi ||
			TRANSIENT_PATTERNS.some((p) => p.test(error))
		) {
			return { kind: "stream-error", retryableByPi };
		}

		return { kind: "unknown-error", retryableByPi };
	}

	if (message.stopReason === "stop" || message.stopReason === "toolUse") {
		if (lastType === "toolCall") return { kind: "tool-tail" };
		if (!hasText && !hasToolCall) return { kind: "empty-response" };
	}

	return { kind: "none" };
}

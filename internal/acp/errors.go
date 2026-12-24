package acp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"time"

	sdk "github.com/coder/acp-go-sdk"

	"github.com/stillpluto/swarx/internal/protocol"
)

var quotaIndicators = []string{
	"quota_exhausted",
	"quota exceeded",
	"individual quota reached",
	"exceeded your current quota",
	"insufficient_quota",
	"rate_limit",
	"rate limit",
	"too many requests",
	"resource_exhausted",
	"usage limit",
	"billing limit",
	"credit balance",
	"credits exhausted",
	"out of quota",
	"http 429",
	"status 429",
}

var contextOverflowIndicators = []string{
	"context_length_exceeded",
	"context length exceeded",
	"maximum context length",
	"context window exceeded",
	"too many tokens",
	"prompt is too long",
	"input is too long",
	"exceeds the context",
}

var modelUnavailableIndicators = []string{
	"model_not_found",
	"model not found",
	"unknown model",
	"unsupported model",
	"invalid model",
}

var authFailureIndicators = []string{
	"invalid_api_key",
	"invalid api key",
	"authentication failed",
	"401 unauthorized",
	"403 forbidden",
	"unauthorized",
}

var upstreamTransientIndicators = []string{
	"deadline exceeded",
	"timed out",
	"timeout",
	"econnreset",
	"econnrefused",
	"etimedout",
	"enotfound",
	"socket hang up",
	"fetch failed",
	"network error",
	"bad gateway",
	"service unavailable",
	"gateway timeout",
	"overloaded",
	"http 502",
	"http 503",
	"http 504",
	"status 502",
	"status 503",
	"status 504",
}

var regionIndicators = []string{
	"regionerror",
	"not available in your country",
	"not supported in your country",
	"unsupported region",
	"region_not_supported",
}

var http429Pattern = regexp.MustCompile(`\b429\b`)

var safeErrorHintPattern = regexp.MustCompile(`(?i)\b(50[0234]|40[0134]|429|ECONNRESET|ECONNREFUSED|ETIMEDOUT|ENOTFOUND|AbortError|TimeoutError|APIError|APIConnectionError|ContextLengthExceeded|InvalidRequestError|RateLimitError|OverloadedError)\b`)

// Antigravity can return an ordinary end_turn with only its quota banner,
// sometimes repeated across chunks. Never classify arbitrary assistant prose.
func antigravityQuota(text string) error {
	const banner = "Individual quota reached. Please upgrade your subscription to increase your limits."
	text = strings.TrimSpace(text)
	if !strings.HasPrefix(text, "⚠") {
		return nil
	}
	var reset time.Duration
	for notice := range strings.SplitSeq(strings.TrimPrefix(text, "⚠"), "⚠") {
		notice = strings.TrimSpace(strings.TrimPrefix(notice, "\ufe0f"))
		tail, ok := strings.CutPrefix(notice, banner)
		if !ok {
			return nil
		}
		if tail = strings.TrimSpace(tail); tail != "" {
			duration, ok := strings.CutPrefix(tail, "Resets in ")
			if !ok {
				return nil
			}
			d, err := time.ParseDuration(strings.ReplaceAll(strings.TrimSuffix(duration, "."), " ", ""))
			if err != nil || d < 0 {
				return nil
			}
			reset = d
		}
	}
	msg := "provider quota exhausted"
	if reset > 0 {
		msg += " until " + time.Now().UTC().Add(reset).Format(time.RFC3339)
	}
	return protocol.NewError(protocol.ErrQuotaExhausted, msg).WithRetryable(true)
}

// ClassifyError maps an underlying ACP JSON-RPC, process, or transport error
// into a structured *protocol.Error so schedulers can distinguish
// `quota_exhausted` (triggering profile fallback/switch) from driver runtime
// errors and timeouts.
func ClassifyError(driver string, err error, stderr string) *protocol.Error {
	if err == nil {
		return nil
	}
	var pe *protocol.Error
	if errors.As(err, &pe) {
		return pe
	}

	details := map[string]any{}
	if driver != "" {
		details["driver"] = driver
	}
	trimmedStderr := strings.TrimSpace(stderr)
	// OpenCode and Claude bridges can echo inline provider configuration or an injected MCP
	// environment in its own diagnostics. Classify those errors before exposing
	// only their status and category to the caller.
	exposeDriverOutput := driver != protocol.AgentOpenCode && driver != protocol.AgentClaude
	if exposeDriverOutput && trimmedStderr != "" {
		details["stderr"] = trimmedStderr
	}
	cause := err
	if !exposeDriverOutput {
		cause = nil
		if errors.Is(err, context.Canceled) {
			cause = context.Canceled
		} else if errors.Is(err, context.DeadlineExceeded) {
			cause = context.DeadlineExceeded
		}
	}
	wrap := func(code protocol.ErrorCode, msg string, retryable bool) *protocol.Error {
		return protocol.WrapError(code, msg, cause).WithRetryable(retryable).WithDetails(details)
	}

	if errors.Is(err, context.DeadlineExceeded) {
		return wrap(protocol.ErrTimeout, fmt.Sprintf("acp driver %q timed out", driver), true)
	}

	// Check ACP JSON-RPC RequestError first.
	var reqErr *sdk.RequestError
	if errors.As(err, &reqErr) {
		details["rpc_code"] = reqErr.Code
		if exposeDriverOutput && len(reqErr.Data) > 0 {
			details["rpc_data"] = string(reqErr.Data)
		}
		message := ""
		if exposeDriverOutput {
			message = ": " + reqErr.Message
		}
		combined := strings.ToLower(reqErr.Message + " " + string(reqErr.Data) + " " + trimmedStderr)
		if hint := extractSafeErrorHint(reqErr.Message, string(reqErr.Data), trimmedStderr); hint != "" {
			details["error_hint"] = hint
		}
		switch {
		case matchesAny(combined, regionIndicators):
			return wrap(protocol.ErrForbidden, fmt.Sprintf("driver %q model unavailable in current region (check proxy settings)%s", driver, message), false)
		case reqErr.Code == 429 || reqErr.Code == -32029 || matchesQuota(combined):
			return wrap(protocol.ErrQuotaExhausted, fmt.Sprintf("driver %q quota exhausted%s", driver, message), true)
		case reqErr.Code == -32000 || matchesAny(combined, authFailureIndicators): // ACP auth_required
			return wrap(protocol.ErrUnauthorized, fmt.Sprintf("driver %q authentication required%s", driver, message), false)
		case matchesAny(combined, contextOverflowIndicators):
			return wrap(protocol.ErrDriverUnavailable, fmt.Sprintf("driver %q context window exceeded%s", driver, message), false)
		case matchesAny(combined, modelUnavailableIndicators):
			return wrap(protocol.ErrInvalidArgument, fmt.Sprintf("driver %q model unavailable%s", driver, message), false)
		case matchesAny(combined, upstreamTransientIndicators):
			return wrap(protocol.ErrDriverUnavailable, fmt.Sprintf("driver %q upstream request failed or timed out%s", driver, message), true)
		default:
			if hint, _ := details["error_hint"].(string); !exposeDriverOutput && hint != "" {
				return wrap(protocol.ErrDriverUnavailable, fmt.Sprintf("driver %q rpc error (%d: %s)", driver, reqErr.Code, hint), reqErr.Code == -32603)
			}
			return wrap(protocol.ErrDriverUnavailable, fmt.Sprintf("driver %q rpc error (%d)%s", driver, reqErr.Code, message), reqErr.Code == -32603)
		}
	}

	combined := strings.ToLower(err.Error() + " " + trimmedStderr)
	if hint := extractSafeErrorHint(err.Error(), trimmedStderr); hint != "" {
		details["error_hint"] = hint
	}
	switch {
	case matchesAny(combined, regionIndicators):
		return wrap(protocol.ErrForbidden, fmt.Sprintf("driver %q model unavailable in current region (check proxy settings)", driver), false)
	case matchesQuota(combined):
		return wrap(protocol.ErrQuotaExhausted, fmt.Sprintf("driver %q quota exhausted", driver), true)
	case matchesAny(combined, contextOverflowIndicators):
		return wrap(protocol.ErrDriverUnavailable, fmt.Sprintf("driver %q context window exceeded", driver), false)
	case matchesAny(combined, upstreamTransientIndicators):
		return wrap(protocol.ErrDriverUnavailable, fmt.Sprintf("driver %q upstream request failed or timed out", driver), true)
	case errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist):
		return wrap(protocol.ErrDriverUnavailable, fmt.Sprintf("driver %q binary not found", driver), false)
	case errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || strings.Contains(combined, "broken pipe") || strings.Contains(combined, "connection closed"):
		return wrap(protocol.ErrDriverUnavailable, fmt.Sprintf("driver %q process exited unexpectedly", driver), true)
	default:
		if hint, _ := details["error_hint"].(string); !exposeDriverOutput && hint != "" {
			return wrap(protocol.ErrDriverUnavailable, fmt.Sprintf("driver %q runtime error (%s)", driver, hint), true)
		}
		return wrap(protocol.ErrDriverUnavailable, fmt.Sprintf("driver %q runtime error", driver), true)
	}
}

// IsQuotaExhausted reports whether err indicates model/provider quota or rate
// limit exhaustion.
func IsQuotaExhausted(err error) bool {
	if err == nil {
		return false
	}
	return protocol.IsCode(err, protocol.ErrQuotaExhausted) || ClassifyError("", err, "").Code == protocol.ErrQuotaExhausted
}

func matchesQuota(lower string) bool {
	return matchesAny(lower, quotaIndicators) || http429Pattern.MatchString(lower)
}

func matchesAny(lower string, indicators []string) bool {
	return slices.ContainsFunc(indicators, func(needle string) bool {
		return strings.Contains(lower, needle)
	})
}

func extractSafeErrorHint(sources ...string) string {
	for _, src := range sources {
		if m := safeErrorHintPattern.FindString(src); m != "" {
			return m
		}
	}
	return ""
}

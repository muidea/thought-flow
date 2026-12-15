package ai

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"math"
	"mime"
	"net/http"
	"strings"
	"time"

	"github.com/openai/openai-go"
	"github.com/openai/openai-go/option"
	"github.com/openai/openai-go/responses"
	"thoughtflow/internal/pkg/models"
)

// Retryable describes a possible later attempt, not permission to replay a
// generation whose completion is unknown. Only a policy with execution evidence
// may set AutoRetry. HTTP status, Retry-After and token estimates are insufficient.
func CanAutomaticallyRetry(err error) bool {
	var failure ProviderError
	return errors.As(err, &failure) && failure.Retryable && failure.AutoRetry
}

func generationTimeout(timeout time.Duration) time.Duration {
	if timeout <= 0 {
		return 2 * time.Minute
	}
	return timeout
}

func generationContext(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	deadline := time.Now().Add(generationTimeout(timeout))
	if existing, ok := ctx.Deadline(); ok && !existing.After(deadline) {
		return context.WithCancel(ctx)
	}
	return context.WithDeadline(ctx, deadline)
}

// WithGenerationBudget establishes the operation deadline before capability
// waiting, generation and explicit validation repairs. Nested calls only shorten it.
func WithGenerationBudget(ctx context.Context, provider any) (context.Context, context.CancelFunc) {
	return WithMultiStepGenerationBudget(ctx, provider, 1)
}

func scaleGenerationTimeout(timeout time.Duration, steps int) time.Duration {
	if steps < 1 {
		steps = 1
	}
	base := generationTimeout(timeout)
	multiplier := time.Duration(steps)
	if base > time.Duration(math.MaxInt64)/multiplier {
		return time.Duration(math.MaxInt64)
	}
	return base * multiplier
}

// WithMultiStepGenerationBudget establishes an overall deadline for a bounded
// sequence of distinct LLM steps (for example pre-classification plus initial
// generation and bounded validation repairs). Each individual request remains
// bounded by one request timeout; nested calls only shorten an existing deadline.
func WithMultiStepGenerationBudget(ctx context.Context, provider any, steps int) (context.Context, context.CancelFunc) {
	timeout := 2 * time.Minute
	if bounded, ok := provider.(interface{ GenerationTimeout() time.Duration }); ok {
		timeout = bounded.GenerationTimeout()
	}
	return generationContext(ctx, scaleGenerationTimeout(timeout, steps))
}

func contextCancelReason(ctx context.Context, err error) string {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err().Error()
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return context.DeadlineExceeded.Error()
	case errors.Is(err, context.Canceled):
		return context.Canceled.Error()
	default:
		return ""
	}
}

func (p *OpenAICompatibleProvider) GenerationTimeout() time.Duration { return p.requestTimeout }

type generationScopeKey struct{}

type requiredJSONKey struct{}

type cacheSessionKey struct{}

type generationUsageKey struct{}

// GenerationUsage captures safe request/cache metadata and token telemetry for a
// completed Responses call. When upstream omits cached token counts,
// CachedTokensKnown remains false and CacheState is "unknown".
type GenerationUsage struct {
	RequestID         string
	CacheSessionID    string
	ResponseWire      string
	InputTokens       int64
	OutputTokens      int64
	InputTokensKnown  bool
	OutputTokensKnown bool
	CachedInputTokens int64
	CachedTokensKnown bool
	CacheState        string // "unknown", "known_zero", "known_hit"
}

// WithCacheSession binds a logical cache namespace (e.g. capture/set identity)
// to child generation calls so compatible gateways can reuse prompt cache and
// account affinity without storing prompts or server-side conversation state.
func WithCacheSession(ctx context.Context, namespace string) context.Context {
	trimmed := strings.TrimSpace(namespace)
	if trimmed == "" {
		return ctx
	}
	return context.WithValue(ctx, cacheSessionKey{}, trimmed)
}

// WithGenerationUsageRecorder attaches a per-call usage callback for private
// ledger persistence.
func WithGenerationUsageRecorder(ctx context.Context, recorder func(GenerationUsage)) context.Context {
	if recorder == nil {
		return ctx
	}
	return context.WithValue(ctx, generationUsageKey{}, recorder)
}

func (p *OpenAICompatibleProvider) cacheSessionID(namespace string) string {
	trimmed := strings.TrimSpace(namespace)
	if trimmed == "" {
		return ""
	}
	sum := sha256.Sum256([]byte("thoughtflow-cache-v1\n" + strings.TrimSpace(p.baseURL) + "\n" + strings.TrimSpace(p.chatModel) + "\n" + trimmed))
	return "tf-sess-" + hex.EncodeToString(sum[:16])
}

// WithRequiredJSON requires native structured JSON output (json_schema first with
// capability fallback to json_object) for this operation and its child calls. It
// bypasses the ordinary conversation plain-text fallback cache and never omits
// text.format, nor does it mutate that conversation cache.
func WithRequiredJSON(ctx context.Context) context.Context {
	return context.WithValue(ctx, requiredJSONKey{}, true)
}

// WithGenerationScope associates safe job/operation/session identity with gateway
// request IDs. It never changes the deadline or places source content in headers.
func WithGenerationScope(ctx context.Context, id string) context.Context {
	if current, _ := ctx.Value(generationScopeKey{}).(string); current != "" {
		return ctx
	}
	return context.WithValue(ctx, generationScopeKey{}, safeDiagnostic(id))
}

func safeDiagnostic(value string) string {
	value = strings.TrimSpace(value)
	if len(value) > 160 {
		return ""
	}
	for _, r := range value {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("-_.:/", r)) {
			return ""
		}
	}
	return value
}

func hasJSONFormat(format responses.ResponseFormatTextConfigUnionParam) bool {
	return format.OfJSONObject != nil || format.OfJSONSchema != nil
}

func jsonFormatMode(format responses.ResponseFormatTextConfigUnionParam) string {
	switch {
	case format.OfJSONSchema != nil:
		return "json_schema"
	case format.OfJSONObject != nil:
		return "json_object"
	default:
		return "text"
	}
}

func (p *OpenAICompatibleProvider) executeGeneration(ctx context.Context, params responses.ResponseNewParams, opts ...option.RequestOption) (string, error) {
	startedAt := time.Now()
	ctx, cancel := generationContext(ctx, p.requestTimeout)
	defer cancel()
	requestID := models.NewEventID(time.Now())
	var response *http.Response
	var raw *http.Response
	scope, _ := ctx.Value(generationScopeKey{}).(string)
	requiredJSON, _ := ctx.Value(requiredJSONKey{}).(bool)
	cacheNamespace, _ := ctx.Value(cacheSessionKey{}).(string)
	cacheSessionID := p.cacheSessionID(cacheNamespace)
	if err := ctx.Err(); err != nil {
		attrs := []any{"model", p.chatModel, "scope_id", scope, "request_id", requestID, "endpoint", "/v1/responses", "json_format", hasJSONFormat(params.Text.Format), "json_format_mode", jsonFormatMode(params.Text.Format), "json_required", requiredJSON}
		if cacheSessionID != "" {
			attrs = append(attrs, "cache_session_id", cacheSessionID)
		}
		attrs = append(attrs, "elapsed_ms", time.Since(startedAt).Milliseconds(), "ctx_err", err.Error())
		slog.Warn("LLM generation request canceled", attrs...)
		return "", err
	}
	// Force zero SDK retries even if a caller supplies different request options.
	opts = append(opts, option.WithMaxRetries(0), option.WithHeader("X-Request-ID", requestID),
		option.WithHeader("Accept", "application/json"), option.WithJSONSet("stream", false),
		option.WithResponseInto(&response), option.WithResponseBodyInto(&raw))
	if cacheSessionID != "" {
		opts = append(opts, option.WithHeader("Session-Id", cacheSessionID))
		params.PromptCacheKey = openai.String(cacheSessionID)
	}
	_, err := p.client.Responses.New(ctx, params, opts...)
	var result *responses.Response
	var wire string
	if err == nil {
		result, wire, err = readResponsesHTTP(ctx, raw)
	}
	if response != nil {
		if upstreamID := safeDiagnostic(response.Header.Get("X-Request-ID")); upstreamID != "" {
			requestID = upstreamID
		}
	}
	attrs := []any{"model", p.chatModel, "scope_id", scope, "request_id", requestID, "endpoint", "/v1/responses", "json_format", hasJSONFormat(params.Text.Format), "json_format_mode", jsonFormatMode(params.Text.Format), "json_required", requiredJSON}
	if cacheSessionID != "" {
		attrs = append(attrs, "cache_session_id", cacheSessionID)
	}
	if response != nil {
		attrs = append(attrs, "status", response.StatusCode)
		if mediaType, _, err := mime.ParseMediaType(response.Header.Get("Content-Type")); err == nil {
			attrs = append(attrs, "response_content_type", safeDiagnostic(mediaType))
		}
	}
	if wire != "" {
		attrs = append(attrs, "response_wire", wire)
	}
	attrs = append(attrs, "elapsed_ms", time.Since(startedAt).Milliseconds())
	if err != nil {
		failure := err
		var providerErr ProviderError
		if !errors.As(failure, &providerErr) {
			failure = wrapSDKError(err)
		}
		if errors.As(failure, &providerErr) {
			if response != nil && response.StatusCode >= 400 && providerErr.StatusCode == 0 {
				providerErr.StatusCode = response.StatusCode
				providerErr.Code = "thoughtflow.ai.http_status"
				providerErr.Retryable = response.StatusCode == 429 || response.StatusCode >= 500
				if providerErr.Retryable {
					providerErr.Code = "thoughtflow.ai.transient_status"
				}
			}
			if response != nil && providerErr.StatusCode == 0 {
				providerErr.StatusCode = response.StatusCode
			}
			providerErr.RequestID = requestID
			providerErr.AutoRetry = false
			attrs = append(attrs, "code", providerErr.Code, "gateway_code", providerErr.GatewayCode, "failure_class", providerErr.FailureClass, "feature", providerErr.Feature, "unsupported_features", providerErr.UnsupportedFeatures)
			slog.Warn("LLM generation request failed", attrs...)
			return "", providerErr
		}
		if reason := contextCancelReason(ctx, failure); reason != "" {
			attrs = append(attrs, "ctx_err", reason)
		}
		slog.Warn("LLM generation request canceled", attrs...)
		return "", failure
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	content, failure := responseText(result)
	if failure.Code != "" {
		failure.RequestID = requestID
		if response != nil {
			failure.StatusCode = response.StatusCode
		}
		if result != nil {
			failure.Reason = safeDiagnostic(string(result.IncompleteDetails.Reason))
			failure.GatewayCode = safeDiagnostic(string(result.Error.Code))
		}
		slog.Warn("LLM generation returned incomplete output", append(attrs, "code", failure.Code)...)
		return "", failure
	}
	inputKnown := result.Usage.JSON.InputTokens.Valid()
	outputKnown := result.Usage.JSON.OutputTokens.Valid()
	cachedKnown := result.Usage.JSON.InputTokensDetails.Valid() && result.Usage.InputTokensDetails.JSON.CachedTokens.Valid()
	var cachedTokens int64
	cacheState := "unknown"
	if cachedKnown {
		cachedTokens = result.Usage.InputTokensDetails.CachedTokens
		if cachedTokens > 0 {
			cacheState = "known_hit"
		} else {
			cacheState = "known_zero"
		}
	}
	usage := GenerationUsage{
		RequestID:         requestID,
		CacheSessionID:    cacheSessionID,
		ResponseWire:      wire,
		InputTokens:       result.Usage.InputTokens,
		OutputTokens:      result.Usage.OutputTokens,
		InputTokensKnown:  inputKnown,
		OutputTokensKnown: outputKnown,
		CachedInputTokens: cachedTokens,
		CachedTokensKnown: cachedKnown,
		CacheState:        cacheState,
	}
	attrs = append(attrs,
		"input_tokens", usage.InputTokens,
		"input_tokens_known", usage.InputTokensKnown,
		"output_tokens", usage.OutputTokens,
		"output_tokens_known", usage.OutputTokensKnown,
		"cached_input_tokens", usage.CachedInputTokens,
		"cached_input_tokens_known", usage.CachedTokensKnown,
		"cache_state", usage.CacheState,
	)
	if trace, ok := ctx.Value(jsonResponseTraceKey{}).(*jsonResponseTrace); ok {
		status := 0
		if response != nil {
			status = response.StatusCode
		}
		trace.capture(requestID, status, content)
		trace.diagnostic.ResponseStatus = string(result.Status)
		trace.diagnostic.PromptTokens = result.Usage.InputTokens
		trace.diagnostic.CompletionTokens = result.Usage.OutputTokens
		trace.diagnostic.CachedPromptTokens = usage.CachedInputTokens
		trace.diagnostic.CachedTokensKnown = usage.CachedTokensKnown
	}
	if recorder, ok := ctx.Value(generationUsageKey{}).(func(GenerationUsage)); ok && recorder != nil {
		recorder(usage)
	}
	slog.Info("LLM generation request completed", attrs...)
	return content, nil
}

// Only completed assistant text is usable. Never accept a partial answer, a
// refusal, an unexecuted tool call or a legacy Chat Completions envelope as text.
func responseText(result *responses.Response) (string, ProviderError) {
	fail := func(code, message string) (string, ProviderError) {
		return "", ProviderError{Code: "thoughtflow.ai." + code, Message: message}
	}
	if result == nil || result.Object != "response" {
		return fail("invalid_response", "expected a Responses API response object")
	}
	if result.Error.Code != "" || result.Error.Message != "" || result.Status == "failed" {
		return fail("response_failed", "Responses generation failed; output was rejected")
	}
	if result.Status == "incomplete" && result.IncompleteDetails.Reason == "max_output_tokens" {
		return fail("output_truncated", "Responses generation exceeded max_output_tokens; partial output was rejected")
	}
	if result.Status != "completed" || result.IncompleteDetails.Reason != "" {
		return fail("output_incomplete", "Responses generation is not complete; output was rejected")
	}
	var text strings.Builder
	for _, item := range result.Output {
		if item.Type == "reasoning" {
			continue
		}
		if item.Type != "message" || item.Role != "assistant" || item.Status != "completed" {
			return fail("invalid_response", "Responses output contains an unsupported or incomplete item")
		}
		for _, part := range item.Content {
			if part.Type == "refusal" {
				return fail("refusal", "the model refused the request; output was rejected")
			}
			if part.Type != "output_text" {
				return fail("invalid_response", "Responses message contains unsupported content")
			}
			text.WriteString(part.Text)
		}
	}
	if strings.TrimSpace(text.String()) == "" {
		return fail("empty_completion", "Responses generation returned no assistant text")
	}
	return text.String(), ProviderError{}
}

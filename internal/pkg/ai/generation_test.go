package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openai/openai-go"
	"github.com/openai/openai-go/option"

	"thoughtflow/internal/pkg/appconfig"
	"thoughtflow/internal/pkg/documentstore"
)

func TestGenerationUnknownOutcomeNeverReplays(t *testing.T) {
	for _, formatted := range []bool{false, true} {
		for _, status := range []int{400, 401, 403, 429, 502, 503, -1} {
			t.Run(fmtTestName(formatted, status), func(t *testing.T) {
				var calls atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					calls.Add(1)
					var body map[string]any
					_ = json.NewDecoder(r.Body).Decode(&body)
					if status == -1 {
						conn, _, err := w.(http.Hijacker).Hijack()
						if err != nil {
							t.Error(err)
							return
						}
						_ = conn.Close()
						return
					}
					w.Header().Set("Content-Type", "application/json")
					w.Header().Set("X-Should-Retry", "true")
					w.Header().Set("Retry-After", "0")
					w.WriteHeader(status)
					_, _ = w.Write([]byte(`{"error":{"code":"upstream","message":"HTTP 403 (upstream)","retryable":true}}`))
				}))
				defer server.Close()
				p := NewOpenAICompatibleProvider(appconfig.LLMConfig{BaseURL: server.URL, Timeout: time.Second}, appconfig.EmbeddingConfig{})
				var err error
				if formatted {
					_, _, err = p.responseCompletionJSON(context.Background(), "system", "user", 0.2)
				} else {
					_, err = p.responseCompletion(context.Background(), "system", "user", 0.2)
				}
				if err == nil || calls.Load() != 1 || CanAutomaticallyRetry(err) {
					t.Fatalf("calls=%d err=%v", calls.Load(), err)
				}
			})
		}
	}
}

func fmtTestName(formatted bool, status int) string {
	return fmt.Sprintf("formatted=%v/status=%d", formatted, status)
}

func TestFallbackFailureNeverReplaysAndPreservesDiagnostics(t *testing.T) {
	for _, status := range []int{429, 502, 503} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			var formatted, plain atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request map[string]json.RawMessage
				_ = json.NewDecoder(r.Body).Decode(&request)
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("X-Request-ID", "gateway-attempt-123")
				if _, ok := request["text"]; ok {
					formatted.Add(1)
					w.WriteHeader(400)
					_, _ = w.Write([]byte(formatUnsupportedResponse))
					return
				}
				plain.Add(1)
				w.Header().Set("X-Should-Retry", "true")
				w.WriteHeader(status)
				_, _ = w.Write([]byte(`{"error":{"code":"upstream_unavailable","failure_class":"upstream_access_denied","retryable":false,"message":"bootstrap: HTTP 403 (upstream)"}}`))
			}))
			defer server.Close()
			p := NewOpenAICompatibleProvider(appconfig.LLMConfig{BaseURL: server.URL, Timeout: time.Second}, appconfig.EmbeddingConfig{})
			_, err := p.BuildCaptureContext(context.Background(), CaptureContextRequest{SessionID: "session-test", Content: "ISA-95"})
			var failure ProviderError
			if !errors.As(err, &failure) || failure.StatusCode != status || failure.GatewayCode != "upstream_unavailable" || failure.FailureClass != "upstream_access_denied" || failure.RequestID != "gateway-attempt-123" || failure.GatewayRetryable == nil || *failure.GatewayRetryable || failure.Retryable || failure.AutoRetry {
				t.Fatalf("failure=%#v err=%v", failure, err)
			}
			if formatted.Load() != 1 || plain.Load() != 1 {
				t.Fatalf("formatted=%d plain=%d", formatted.Load(), plain.Load())
			}
		})
	}
}

func TestGenerationSharesNegotiationDeadline(t *testing.T) {
	// Compare the actual transport deadlines instead of relying on millisecond
	// scheduling windows that fail under concurrent CI builds.
	var calls int
	var deadline time.Time
	p := NewOpenAICompatibleProvider(appconfig.LLMConfig{BaseURL: "http://" + documentstore.ID("deadline-") + ".invalid", Timeout: time.Minute}, appconfig.EmbeddingConfig{})
	opts := append([]option.RequestOption{}, p.client.Options...)
	opts = append(opts, option.WithMiddleware(func(r *http.Request, _ option.MiddlewareNext) (*http.Response, error) {
		calls++
		current, ok := r.Context().Deadline()
		if !ok {
			t.Fatal("generation transport has no deadline")
		}
		if calls == 1 {
			deadline = current
			return &http.Response{StatusCode: 400, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(formatUnsupportedResponse)), Request: r}, nil
		}
		if !current.Equal(deadline) {
			t.Errorf("fallback reset deadline: first=%s fallback=%s", deadline, current)
		}
		return nil, context.DeadlineExceeded
	}))
	client := openai.NewClient(opts...)
	p.client = &client
	_, _, err := p.responseCompletionJSON(context.Background(), "system", "user", 0.2)
	if !errors.Is(err, context.DeadlineExceeded) || calls != 2 {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
}

func TestGenerationRejectsTruncatedAndInvalidCompletions(t *testing.T) {
	for _, body := range []string{`{"choices":`, `{"object":"response","status":"completed","output":"bad"}`, `{"object":"response","status":"completed","output":[]}`, `{"object":"response","status":"incomplete","output":[{"type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"{\"type\":\"text\",\"confidence\":1}"}]}],"incomplete_details":{"reason":"max_output_tokens"}}`} {
		t.Run(body, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(body))
			}))
			defer server.Close()
			p := NewOpenAICompatibleProvider(appconfig.LLMConfig{BaseURL: server.URL, Timeout: time.Second}, appconfig.EmbeddingConfig{})
			result, err := p.Classify(context.Background(), ClassifyRequest{User: "input"})
			if err == nil || result.Raw != "" || calls.Load() != 1 || CanAutomaticallyRetry(err) {
				t.Fatalf("result=%#v calls=%d err=%v", result, calls.Load(), err)
			}
		})
	}
}

func TestGenerationLogsGatewayCorrelationWithoutRequestSecrets(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	defer slog.SetDefault(previous)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Request-ID") == "" {
			t.Error("missing client correlation")
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Request-ID", "gateway-success-123")
		_, _ = w.Write([]byte(`{"object":"response","status":"completed","output":[{"type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"{\"assistant_reply\":\"ok\"}"}]}]}`))
	}))
	defer server.Close()
	p := NewOpenAICompatibleProvider(appconfig.LLMConfig{BaseURL: server.URL, APIKey: "SECRET_API_KEY", Timeout: time.Second}, appconfig.EmbeddingConfig{})
	_, err := p.BuildCaptureContext(context.Background(), CaptureContextRequest{SessionID: "session-safe", Content: "PRIVATE_PROMPT_CONTENT"})
	if err != nil {
		t.Fatal(err)
	}
	log := logs.String()
	for _, want := range []string{"gateway-success-123", "session-safe"} {
		if !strings.Contains(log, want) {
			t.Fatalf("missing correlation: %s", log)
		}
	}
	if strings.Contains(log, "SECRET_API_KEY") || strings.Contains(log, "PRIVATE_PROMPT_CONTENT") {
		t.Fatal("request secrets logged")
	}
}

func TestReviewReusesCaptureFormatDecision(t *testing.T) {
	var formatted, plain atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request map[string]json.RawMessage
		_ = json.NewDecoder(r.Body).Decode(&request)
		w.Header().Set("Content-Type", "application/json")
		if _, ok := request["text"]; ok {
			formatted.Add(1)
			w.WriteHeader(400)
			_, _ = w.Write([]byte(formatUnsupportedResponse))
			return
		}
		plain.Add(1)
		_, _ = w.Write([]byte(`{"object":"response","status":"completed","output":[{"type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"{\"assistant_reply\":\"ok\",\"issues\":[]}"}]}]}`))
	}))
	defer server.Close()
	config := appconfig.LLMConfig{BaseURL: server.URL, Timeout: time.Second}
	p := NewOpenAICompatibleProvider(config, appconfig.EmbeddingConfig{})
	if _, err := p.BuildCaptureContext(context.Background(), CaptureContextRequest{Content: "source"}); err != nil {
		t.Fatal(err)
	}
	reviewer := NewOpenAICompatibleProvider(config, appconfig.EmbeddingConfig{})
	if _, _, err := reviewer.ReviewDocument(context.Background(), documentstore.RevisionData{}); err != nil {
		t.Fatal(err)
	}
	if formatted.Load() != 1 || plain.Load() != 2 {
		t.Fatalf("format negotiation repeated: %d/%d", formatted.Load(), plain.Load())
	}
}

func TestGenerationKeepsHTTPStatusForMalformedGatewayErrors(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("X-Request-ID", "broken-gateway-1")
		w.WriteHeader(502)
		_, _ = w.Write([]byte("<html>Bad gateway</html>"))
	}))
	defer server.Close()
	p := NewOpenAICompatibleProvider(appconfig.LLMConfig{BaseURL: server.URL, Timeout: time.Second}, appconfig.EmbeddingConfig{})
	_, err := p.responseCompletion(context.Background(), "system", "user", 0.2)
	var failure ProviderError
	if !errors.As(err, &failure) || failure.StatusCode != 502 || failure.Code != "thoughtflow.ai.transient_status" || failure.RequestID != "broken-gateway-1" || calls.Load() != 1 || CanAutomaticallyRetry(err) {
		t.Fatalf("failure=%#v err=%v calls=%d", failure, err, calls.Load())
	}
}

func TestWithMultiStepGenerationBudgetScalesAndRespectsTighterParent(t *testing.T) {
	p := NewOpenAICompatibleProvider(appconfig.LLMConfig{BaseURL: "http://127.0.0.1:1", Timeout: 45 * time.Second}, appconfig.EmbeddingConfig{})

	ctx, cancel := WithMultiStepGenerationBudget(context.Background(), p, 3)
	defer cancel()
	deadline, ok := ctx.Deadline()
	if !ok {
		t.Fatal("expected multi-step deadline")
	}
	remaining := time.Until(deadline)
	if remaining < 130*time.Second || remaining > 136*time.Second {
		t.Fatalf("expected ~135s multi-step budget, got %v", remaining)
	}

	tightParent, tightCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer tightCancel()
	tightDeadline, _ := tightParent.Deadline()
	child, childCancel := WithMultiStepGenerationBudget(tightParent, p, 3)
	defer childCancel()
	gotDeadline, ok := child.Deadline()
	if !ok || !gotDeadline.Equal(tightDeadline) {
		t.Fatalf("multi-step budget extended tighter parent deadline: got=%v want=%v", gotDeadline, tightDeadline)
	}

	huge := NewOpenAICompatibleProvider(appconfig.LLMConfig{BaseURL: "http://127.0.0.1:1", Timeout: 24 * time.Hour}, appconfig.EmbeddingConfig{})
	overflowCtx, overflowCancel := WithMultiStepGenerationBudget(context.Background(), huge, math.MaxInt)
	defer overflowCancel()
	overflowDeadline, ok := overflowCtx.Deadline()
	if !ok || !overflowDeadline.After(time.Now()) || overflowCtx.Err() != nil {
		t.Fatalf("multi-step budget overflowed into expired deadline: ok=%v deadline=%v err=%v", ok, overflowDeadline, overflowCtx.Err())
	}
}

func TestGenerationLogsElapsedAndContextErrorOnTimeout(t *testing.T) {
	t.Run("transport_error_with_live_ctx", func(t *testing.T) {
		var logs bytes.Buffer
		previous := slog.Default()
		slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
		defer slog.SetDefault(previous)

		p := NewOpenAICompatibleProvider(appconfig.LLMConfig{BaseURL: "http://127.0.0.1:1", APIKey: "SECRET_TIMEOUT_KEY", Timeout: time.Minute}, appconfig.EmbeddingConfig{})
		opts := append([]option.RequestOption{}, p.client.Options...)
		opts = append(opts, option.WithMiddleware(func(r *http.Request, _ option.MiddlewareNext) (*http.Response, error) {
			return nil, context.DeadlineExceeded
		}))
		client := openai.NewClient(opts...)
		p.client = &client

		_, err := p.responseCompletion(context.Background(), "system", "SECRET_PROMPT_TEXT", 0.2)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected context.DeadlineExceeded, got %v", err)
		}
		output := logs.String()
		for _, want := range []string{"LLM generation request canceled", `"elapsed_ms"`, `"ctx_err":"context deadline exceeded"`} {
			if !strings.Contains(output, want) {
				t.Fatalf("missing %s in logs: %s", want, output)
			}
		}
		if strings.Contains(output, "SECRET_TIMEOUT_KEY") || strings.Contains(output, "SECRET_PROMPT_TEXT") {
			t.Fatalf("secrets leaked in timeout log: %s", output)
		}
	})

	t.Run("pre_expired_ctx_logs_without_http", func(t *testing.T) {
		var logs bytes.Buffer
		previous := slog.Default()
		slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
		defer slog.SetDefault(previous)

		var calls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
		}))
		defer server.Close()

		p := NewOpenAICompatibleProvider(appconfig.LLMConfig{BaseURL: server.URL, APIKey: "SECRET_PREEXPIRED_KEY", Timeout: time.Minute}, appconfig.EmbeddingConfig{})
		expired, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()
		_, err := p.responseCompletion(expired, "system", "SECRET_PROMPT_TEXT", 0.2)
		if !errors.Is(err, context.DeadlineExceeded) || calls.Load() != 0 {
			t.Fatalf("expected pre-expired deadline without HTTP call, got calls=%d err=%v", calls.Load(), err)
		}
		output := logs.String()
		for _, want := range []string{"LLM generation request canceled", `"elapsed_ms"`, `"ctx_err":"context deadline exceeded"`} {
			if !strings.Contains(output, want) {
				t.Fatalf("missing %s in pre-expired log: %s", want, output)
			}
		}
		if strings.Contains(output, "SECRET_PREEXPIRED_KEY") || strings.Contains(output, "SECRET_PROMPT_TEXT") {
			t.Fatalf("secrets leaked in pre-expired log: %s", output)
		}
	})
}

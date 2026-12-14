package ai

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"thoughtflow/internal/pkg/appconfig"
	"thoughtflow/internal/pkg/documentprofile"
	ds "thoughtflow/internal/pkg/documentset"
)

func TestCacheSessionIdentityIsolationAndRequestIDUniqueness(t *testing.T) {
	type observedReq struct {
		sessionID      string
		requestID      string
		promptCacheKey string
		store          bool
	}
	var mu sync.Mutex
	var observed []observedReq
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Store          bool   `json:"store"`
			PromptCacheKey string `json:"prompt_cache_key"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		observed = append(observed, observedReq{
			sessionID:      r.Header.Get("Session-Id"),
			requestID:      r.Header.Get("X-Request-ID"),
			promptCacheKey: body.PromptCacheKey,
			store:          body.Store,
		})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"response","status":"completed","output":[{"type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":10,"output_tokens":2,"total_tokens":12}}`))
	}))
	defer server.Close()

	p1 := NewOpenAICompatibleProvider(appconfig.LLMConfig{BaseURL: server.URL, APIKey: "secret-key-1", ChatModel: "gpt-test", Timeout: time.Second}, appconfig.EmbeddingConfig{})
	p2 := NewOpenAICompatibleProvider(appconfig.LLMConfig{BaseURL: server.URL, APIKey: "secret-key-2", ChatModel: "gpt-test-other", Timeout: time.Second}, appconfig.EmbeddingConfig{})
	p3 := NewOpenAICompatibleProvider(appconfig.LLMConfig{BaseURL: server.URL + "/alt", APIKey: "secret-key-1", ChatModel: "gpt-test", Timeout: time.Second}, appconfig.EmbeddingConfig{})

	ctxA := WithCacheSession(context.Background(), "set:set-alpha:capture:raw-session-alpha")
	ctxB := WithCacheSession(context.Background(), "set:set-beta:capture:raw-session-beta")

	if _, err := p1.responseCompletion(ctxA, "sys", "u1", 0.2); err != nil {
		t.Fatal(err)
	}
	if _, err := p1.responseCompletion(ctxA, "sys", "u2", 0.2); err != nil {
		t.Fatal(err)
	}
	if _, err := p1.responseCompletion(ctxB, "sys", "u3", 0.2); err != nil {
		t.Fatal(err)
	}
	if _, err := p2.responseCompletion(ctxA, "sys", "u4", 0.2); err != nil {
		t.Fatal(err)
	}
	// p3 hits a different base path; use transport capture on server anyway
	if _, err := p3.responseCompletion(ctxA, "sys", "u5", 0.2); err != nil {
		t.Fatal(err)
	}
	if _, err := p1.responseCompletion(context.Background(), "sys", "u6", 0.2); err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(observed) != 6 {
		t.Fatalf("observed = %d, want 6", len(observed))
	}
	if observed[0].sessionID == "" || observed[0].sessionID != observed[1].sessionID || observed[0].sessionID != observed[0].promptCacheKey {
		t.Fatalf("same cache session did not produce stable Session-Id / prompt_cache_key: %#v", observed[:2])
	}
	if observed[0].requestID == "" || observed[1].requestID == "" || observed[0].requestID == observed[1].requestID {
		t.Fatalf("X-Request-ID was empty or reused across calls: %#v", observed[:2])
	}
	if observed[2].sessionID == observed[0].sessionID || observed[3].sessionID == observed[0].sessionID || observed[4].sessionID == observed[0].sessionID {
		t.Fatalf("different namespace/model/baseURL collided: %#v", observed)
	}
	if observed[5].sessionID != "" || observed[5].promptCacheKey != "" {
		t.Fatalf("uncached context unexpectedly emitted session identity: %#v", observed[5])
	}
	for i, item := range observed {
		if item.store {
			t.Fatalf("call %d set store=true", i)
		}
		if item.sessionID != "" {
			if !strings.HasPrefix(item.sessionID, "tf-sess-") || len(item.sessionID) != len("tf-sess-")+32 {
				t.Fatalf("call %d emitted malformed session ID: %q", i, item.sessionID)
			}
			digest := strings.TrimPrefix(item.sessionID, "tf-sess-")
			if strings.Contains(digest, "secret") || strings.Contains(item.sessionID, "secret-key") || strings.Contains(item.sessionID, "set-alpha") || strings.Contains(item.sessionID, "raw-session") {
				t.Fatalf("session ID leaked secret or raw namespace: %q", item.sessionID)
			}
		}
	}
}

func TestGenerateDocumentPlacesSharedPrefixBeforeMemberTask(t *testing.T) {
	profile, err := documentprofile.Parse([]byte(ds.Builtins()[2].Roles[0].ProfileSnapshot), documentprofile.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	type payload struct {
		Input []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"input"`
	}
	var payloads []payload
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p payload
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
			t.Fatal(err)
		}
		payloads = append(payloads, p)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"response","status":"completed","output":[{"type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"{\"title\":\"Doc\",\"summary\":\"Sum\",\"sections\":{\"scope\":{\"content\":\"Scope\"},\"behavior\":{\"content\":\"Behavior\"},\"design\":{\"content\":\"Design\"},\"failures\":{\"content\":\"Failures\"},\"verification\":{\"content\":\"Verify\"}},\"references\":[],\"assumptions\":[]}"}]}],"usage":{"input_tokens":50,"output_tokens":10,"total_tokens":60}}`))
	}))
	defer server.Close()

	provider := NewOpenAICompatibleProvider(appconfig.LLMConfig{BaseURL: server.URL, Timeout: time.Second}, appconfig.EmbeddingConfig{})
	shared := `{"capture":{"session_id":"s1"},"shared_design":{"hash":"h1"}}`
	_, err = provider.GenerateDocument(WithRequiredJSON(context.Background()), DocumentGenerationRequest{
		UnapprovedDraft: true,
		Purpose:         ds.EngineeringPurpose,
		SharedPrefix:    shared,
		Profile:         profile,
		Context:         DocumentSourceContext{Title: "Architecture", Body: `{"member":"architecture"}`},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = provider.GenerateDocument(WithRequiredJSON(context.Background()), DocumentGenerationRequest{
		UnapprovedDraft: true,
		Purpose:         ds.EngineeringPurpose,
		SharedPrefix:    shared,
		Profile:         profile,
		Context:         DocumentSourceContext{Title: "Interfaces", Body: `{"member":"interfaces"}`},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = provider.GenerateDocument(WithRequiredJSON(context.Background()), DocumentGenerationRequest{
		UnapprovedDraft: true,
		Purpose:         ds.EngineeringPurpose,
		Profile:         profile,
		Context:         DocumentSourceContext{Title: "Single", Body: `{"single":true}`},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(payloads) != 3 {
		t.Fatalf("payload count = %d, want 3", len(payloads))
	}
	if len(payloads[0].Input) != 3 || len(payloads[1].Input) != 3 {
		t.Fatalf("multi-member shared-prefix calls must emit 3 messages, got %d / %d", len(payloads[0].Input), len(payloads[1].Input))
	}
	if payloads[0].Input[0].Content != payloads[1].Input[0].Content || payloads[0].Input[1].Content != payloads[1].Input[1].Content {
		t.Fatalf("system + shared prefix messages differed across members")
	}
	if !strings.Contains(payloads[0].Input[1].Content, shared) || payloads[0].Input[2].Content == payloads[1].Input[2].Content {
		t.Fatalf("per-member message did not isolate shared vs task content")
	}
	if !strings.Contains(payloads[0].Input[2].Content, "Required output JSON skeleton") || strings.Contains(payloads[0].Input[1].Content, "Required output JSON skeleton") {
		t.Fatalf("shared-prefix task message missing isolated output skeleton")
	}
	if len(payloads[2].Input) != 2 {
		t.Fatalf("single-doc call without SharedPrefix must stay 2 messages, got %d", len(payloads[2].Input))
	}
}

func TestResponsesUsageDistinguishesUnknownZeroAndHitForJSONAndSSE(t *testing.T) {
	cases := []struct {
		name      string
		wire      string
		usageJSON string
		wantKnown bool
		wantHit   int64
		wantState string
	}{
		{"json-unknown", "json", `"usage":{"input_tokens":120,"output_tokens":30,"total_tokens":150}`, false, 0, "unknown"},
		{"json-known-zero", "json", `"usage":{"input_tokens":120,"input_tokens_details":{"cached_tokens":0},"output_tokens":30,"total_tokens":150}`, true, 0, "known_zero"},
		{"json-known-hit", "json", `"usage":{"input_tokens":120,"input_tokens_details":{"cached_tokens":96},"output_tokens":30,"total_tokens":150}`, true, 96, "known_hit"},
		{"sse-unknown", "sse", `"usage":{"input_tokens":200,"output_tokens":40,"total_tokens":240}`, false, 0, "unknown"},
		{"sse-known-zero", "sse", `"usage":{"input_tokens":200,"input_tokens_details":{"cached_tokens":0},"output_tokens":40,"total_tokens":240}`, true, 0, "known_zero"},
		{"sse-known-hit", "sse", `"usage":{"input_tokens":200,"input_tokens_details":{"cached_tokens":160},"output_tokens":40,"total_tokens":240}`, true, 160, "known_hit"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				respJSON := `{"id":"resp_1","object":"response","status":"completed","output":[{"type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"ok"}]}],` + tc.usageJSON + `}`
				if tc.wire == "json" {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(respJSON))
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte("event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":" + respJSON + "}\n\ndata: [DONE]\n\n"))
			}))
			defer server.Close()
			p := NewOpenAICompatibleProvider(appconfig.LLMConfig{BaseURL: server.URL, ChatModel: "gpt-test", Timeout: time.Second}, appconfig.EmbeddingConfig{})
			var got GenerationUsage
			ctx := WithGenerationUsageRecorder(WithCacheSession(context.Background(), "set:s:capture:c"), func(u GenerationUsage) {
				got = u
			})
			if _, err := p.responseCompletion(ctx, "sys", "user", 0.2); err != nil {
				t.Fatal(err)
			}
			if got.ResponseWire != tc.wire || got.CachedTokensKnown != tc.wantKnown || got.CachedInputTokens != tc.wantHit || got.CacheState != tc.wantState {
				t.Fatalf("usage = %#v, want wire=%s known=%v cached=%d state=%s", got, tc.wire, tc.wantKnown, tc.wantHit, tc.wantState)
			}
		})
	}
}

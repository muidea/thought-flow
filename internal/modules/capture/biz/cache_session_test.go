package biz

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"thoughtflow/internal/pkg/ai"
	"thoughtflow/internal/pkg/appconfig"
	"thoughtflow/internal/pkg/scratchpad"
)

func TestBuildCaptureContextWithRetryBindsStableCacheSessionHeader(t *testing.T) {
	var mu sync.Mutex
	var sessionIDs []string
	var requestIDs []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		sessionIDs = append(sessionIDs, r.Header.Get("Session-Id"))
		requestIDs = append(requestIDs, r.Header.Get("X-Request-ID"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"response","status":"completed","output":[{"type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"{\"assistant_reply\":\"Noted.\",\"topic\":\"Architecture\",\"goal\":\"Design cache\",\"confirmed_facts\":[\"Store stays false\"],\"open_questions\":[],\"conflicts\":[],\"candidate_title\":\"Cache Note\",\"candidate_tags\":[\"cache\"],\"candidate_summary\":\"Summary\",\"candidate_body\":\"Body\",\"source_links\":[],\"related_thought_ids\":[],\"suggested_topic_ids\":[],\"archive_intent\":\"menu\",\"archive_strategy\":\"update_thought\"}"}]}],"usage":{"input_tokens":100,"input_tokens_details":{"cached_tokens":64},"output_tokens":20,"total_tokens":120}}`))
	}))
	defer server.Close()

	provider := ai.NewOpenAICompatibleProvider(appconfig.LLMConfig{
		BaseURL:   server.URL,
		APIKey:    "test-key",
		ChatModel: "gpt-test",
		Timeout:   5 * time.Second,
	}, appconfig.EmbeddingConfig{})

	store := newMemoryScratchpad()
	_, err := store.Update("cap-sess-1", func(sp *scratchpad.Scratchpad) error {
		sp.DocumentSetID = "set-abc"
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	svc := NewScratchpadService(store, WithCaptureContextProvider(provider))
	req := ai.CaptureContextRequest{
		SessionID: "cap-sess-1",
		Content:   "Draft note",
	}
	if _, err := svc.buildCaptureContextWithRetry(context.Background(), "cap-sess-1", "Draft note", req); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.buildCaptureContextWithRetry(context.Background(), "cap-sess-1", "Draft note", req); err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(sessionIDs) != 2 || sessionIDs[0] == "" || sessionIDs[0] != sessionIDs[1] {
		t.Fatalf("Session-Id headers = %v, want two matching non-empty values", sessionIDs)
	}
	if len(requestIDs) != 2 || requestIDs[0] == "" || requestIDs[0] == requestIDs[1] {
		t.Fatalf("X-Request-ID headers = %v, want distinct per-request IDs", requestIDs)
	}
}

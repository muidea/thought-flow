package documentsetflow

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"thoughtflow/internal/pkg/ai"
	"thoughtflow/internal/pkg/appconfig"
	"thoughtflow/internal/pkg/documentprofile"
	ds "thoughtflow/internal/pkg/documentset"
	"thoughtflow/internal/pkg/models"
)

type httpBackedGenerator struct {
	provider ai.DocumentGenerationProvider
}

func (g httpBackedGenerator) GenerateDocument(ctx context.Context, req ai.DocumentGenerationRequest) (models.DocumentDraft, error) {
	return g.provider.GenerateDocument(ctx, req)
}

func TestBoundedCallPersistsCacheSessionAndUsageTelemetry(t *testing.T) {
	var mu sync.Mutex
	var sessions []string
	var sectionKeys []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		sessions = append(sessions, r.Header.Get("Session-Id"))
		keys := append([]string(nil), sectionKeys...)
		mu.Unlock()
		sections := make(map[string]map[string]string, len(keys))
		for _, k := range keys {
			sections[k] = map[string]string{"content": "This section explains boundaries, constraints, and verification details."}
		}
		draftBytes, _ := json.Marshal(map[string]any{
			"title":       "Arch",
			"summary":     "Sum",
			"sections":    sections,
			"references":  []any{},
			"assumptions": []any{},
		})
		respBytes, _ := json.Marshal(map[string]any{
			"object": "response",
			"status": "completed",
			"output": []map[string]any{
				{
					"type":   "message",
					"role":   "assistant",
					"status": "completed",
					"content": []map[string]any{
						{"type": "output_text", "text": string(draftBytes)},
					},
				},
			},
			"usage": map[string]any{
				"input_tokens": 512,
				"input_tokens_details": map[string]any{
					"cached_tokens": 384,
				},
				"output_tokens": 96,
				"total_tokens":  608,
			},
		})
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Request-ID", "upstream-req-42")
		_, _ = w.Write(respBytes)
	}))
	defer server.Close()

	provider := ai.NewDocumentGenerationProvider(appconfig.LLMConfig{BaseURL: server.URL, APIKey: "test-key", ChatModel: "gpt-test", Timeout: 5 * time.Second})
	s, _, plan := setup(t, httpBackedGenerator{provider: provider}, reviewer{})
	run := ds.Run{
		ID:          "run-telemetry",
		OperationID: "op-telemetry",
		Plan:        plan,
		State:       "running",
		Calls:       []ds.Call{},
	}
	if e := s.Store.SaveRun(run); e != nil {
		t.Fatal(e)
	}
	profile, err := documentprofile.Parse([]byte(plan.Members[0].ProfileSnapshot), documentprofile.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	for _, sec := range profile.Sections {
		sectionKeys = append(sectionKeys, sec.Key)
	}
	mu.Unlock()
	ctx := ai.WithCacheSession(ai.WithRequiredJSON(context.Background()), cacheSessionNamespace(plan.SetID, plan.Capture.SessionID))
	genReq := ai.DocumentGenerationRequest{
		Purpose:      ds.EngineeringPurpose,
		SharedPrefix: `{"shared":"frozen"}`,
		Profile:      profile,
		Context:      ai.DocumentSourceContext{Title: "Arch"},
	}

	_, err = boundedCall(ctx, s, &run, "member", plan.Members[0].Key, genReq, func(callCtx context.Context) (models.DocumentDraft, error) {
		return s.opts.Generator.GenerateDocument(callCtx, genReq)
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(run.Calls) != 1 {
		t.Fatalf("run.Calls = %d, want 1", len(run.Calls))
	}
	call := run.Calls[0]
	if call.RequestID != "upstream-req-42" || call.CacheSessionID == "" || call.ActualInputTokens != 512 || call.ActualOutputTokens != 96 || !call.CachedInputTokensKnown || call.CachedInputTokens != 384 || call.CacheState != "known_hit" {
		t.Fatalf("call telemetry = %#v", call)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(sessions) != 1 || sessions[0] == "" || sessions[0] != call.CacheSessionID {
		t.Fatalf("wire Session-Id = %v vs persisted %q", sessions, call.CacheSessionID)
	}
}

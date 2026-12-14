package biz

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"thoughtflow/internal/testutil/llmfixture"
	"time"

	"thoughtflow/internal/pkg/ai"
	"thoughtflow/internal/pkg/appconfig"
	"thoughtflow/internal/pkg/documentprofile"
	"thoughtflow/internal/pkg/models"
	"thoughtflow/internal/pkg/scratchpad"
)

func TestCaptureParameterTypeFailurePreservesContextAndPrivateEvidence(t *testing.T) {
	for _, valid := range []bool{false, true} {
		t.Run(map[bool]string{false: "object rejected", true: "string accepted"}[valid], func(t *testing.T) {
			const requestID = "capture-parameter-request"
			content := `<escape>{"assistant_reply":"New answer","document_parameters":{"purpose":{"value":"PRIVATE-PARAMETER-CANARY","confirmed":true}}}</escape>`
			if valid {
				content = `<escape>{"assistant_reply":"New answer","document_parameters":{"purpose":"model suggestion"}}</escape>`
			}
			var formatted, plain atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request map[string]json.RawMessage
				_ = json.NewDecoder(r.Body).Decode(&request)
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("X-Request-ID", requestID)
				if _, ok := request["text"]; ok {
					formatted.Add(1)
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"error":{"code":"conversion_unsupported","feature":"response_format"}}`))
					return
				}
				plain.Add(1)
				_ = json.NewEncoder(w).Encode(llmfixture.Response(content))
			}))
			defer server.Close()
			root := t.TempDir()
			store := scratchpad.New(filepath.Join(root, "sessions"))
			before, err := store.Save(scratchpad.Scratchpad{
				SessionID: "s", InputGeneration: 14, Content: "Original confirmed material",
				Messages:       []scratchpad.Message{{Role: "user", Text: "Original confirmed material"}},
				SessionContext: scratchpad.SessionContext{CandidateProfileID: models.DocumentProfileBuiltinNote, CandidateProfileVersion: 1, CandidateDocumentFamily: models.DocumentFamilyNote, AssistantReply: "Previous answer", DocumentParameters: map[string]string{"purpose": "user confirmed"}, ParameterValues: map[string]scratchpad.ParameterValue{"purpose": {Value: "user confirmed", Confirmed: true, Source: "user"}}},
				Operation:      &scratchpad.ArchiveOperation{ID: "old-operation", State: "failed", InputGeneration: 12, Error: "OLD_PLANNER_ERROR"},
			})
			if err != nil {
				t.Fatal(err)
			}
			provider := ai.NewOpenAICompatibleProvider(appconfig.LLMConfig{BaseURL: server.URL, ChatModel: "parameter-types", Timeout: time.Second}, appconfig.EmbeddingConfig{})
			svc := NewScratchpadService(store, WithCaptureContextProvider(provider), WithCaptureJSONDiagnostics(root), WithCaptureContextRetryDelays(0, 0))
			var logs bytes.Buffer
			previousLogger := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			defer slog.SetDefault(previousLogger)
			svc.handleCaptureContextEnrichRequest(captureContextEnrichRequest{SessionID: "s", ContentAtSchedule: before.Content, InputGeneration: before.InputGeneration, ExistingContext: before.SessionContext})
			after, err := store.Get("s")
			if err != nil {
				t.Fatal(err)
			}
			if after.Content != before.Content || after.SessionContext.DocumentParameters["purpose"] != "user confirmed" || !after.SessionContext.ParameterValues["purpose"].Confirmed {
				t.Fatal("user input or confirmed parameter changed")
			}
			paths, err := filepath.Glob(filepath.Join(root, ".content-registry/private/capture/*/diagnostics/*.json"))
			if err != nil {
				t.Fatal(err)
			}
			if valid {
				if len(paths) != 0 || after.SessionContext.AssistantReply != "New answer" {
					t.Fatal("successful response retained private completion or lost answer")
				}
			} else {
				if !reflect.DeepEqual(after.SessionContext, before.SessionContext) || len(paths) != 1 {
					t.Fatal("invalid response updated context or lost evidence")
				}
				message := after.Messages[len(after.Messages)-1].Text
				if !strings.Contains(message, "document_parameters") || !strings.Contains(message, requestID) || strings.Contains(message, "PRIVATE-PARAMETER-CANARY") {
					t.Fatal("field/request evidence missing from safe chat error")
				}
				data, err := os.ReadFile(paths[0])
				if err != nil {
					t.Fatal(err)
				}
				var record struct {
					InputGeneration uint64                    `json:"input_generation"`
					Stage           string                    `json:"stage"`
					Response        ai.JSONResponseDiagnostic `json:"response"`
				}
				if json.Unmarshal(data, &record) != nil || record.InputGeneration != before.InputGeneration || record.Stage != "capture_context" || record.Response.Content != content || record.Response.RequestID != requestID || record.Response.ResponseHash != models.ContentHash(content) {
					t.Fatal("private response evidence was changed")
				}
				info, err := os.Stat(paths[0])
				if err != nil || info.Mode().Perm() != 0600 {
					t.Fatal("private evidence permissions incorrect")
				}
			}
			stored, err := os.ReadFile(filepath.Join(root, "sessions/s.json"))
			if err != nil || strings.Contains(string(stored)+logs.String(), "PRIVATE-PARAMETER-CANARY") {
				t.Fatal("model output leaked to session or ordinary logs")
			}
			if formatted.Load() != 1 || plain.Load() != 1 {
				t.Fatal("parameter validation retried the model", formatted.Load(), plain.Load())
			}
		})
	}
}

func TestCaptureDiagnosticSymlinkCannotExposeFailedResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Request-ID", "capture-private-failure")
		_ = json.NewEncoder(w).Encode(llmfixture.Response(`{"assistant_reply":"answer","document_parameters":{"purpose":{"value":"PRIVATE-CAPTURE-CANARY"}}}}`))
	}))
	defer server.Close()
	provider := ai.NewOpenAICompatibleProvider(appconfig.LLMConfig{BaseURL: server.URL, Timeout: time.Second}, appconfig.EmbeddingConfig{})
	_, failure := provider.BuildCaptureContext(context.Background(), ai.CaptureContextRequest{Content: "original material"})
	if failure == nil {
		t.Fatal("parameter object accepted")
	}
	root, outside := t.TempDir(), t.TempDir()
	private := filepath.Join(root, ".content-registry/private")
	if err := os.MkdirAll(private, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(private, "capture")); err != nil {
		t.Fatal(err)
	}
	svc := NewScratchpadService(nil, WithCaptureJSONDiagnostics(root))
	failure = svc.persistCaptureJSONFailure("../../outside", 4, failure)
	var providerError ai.ProviderError
	if !errors.As(failure, &providerError) || providerError.Field != "document_parameters" || providerError.RequestID != "capture-private-failure" || !strings.Contains(failure.Error(), "persist private capture JSON response diagnostic") || strings.Contains(failure.Error(), "PRIVATE-CAPTURE-CANARY") {
		t.Fatal("diagnostic persistence failure lost the safe provider error", failure)
	}
	entries, err := os.ReadDir(outside)
	if err != nil || len(entries) != 0 {
		t.Fatal("private capture output escaped workspace", err)
	}
}

func TestPrepareArchivePersistsPrivateJSONDiagnosticOnSectionStringFailure(t *testing.T) {
	const requestID = "archive-section-string-request"
	const rawModelJSON = `{"title":"写给 LLM 的 PRD","summary":"摘要","sections":{"lead":"PRIVATE-ARCHIVE-CANARY","body":"正文","example":"示例","conclusion":"结语"},"references":[],"assumptions":[]}`
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Request-ID", requestID)
		_ = json.NewEncoder(w).Encode(llmfixture.Response(rawModelJSON))
	}))
	defer server.Close()

	root := t.TempDir()
	registry, err := documentprofile.NewRegistry("", models.DocumentProfileBuiltinNote, documentprofile.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	provider := ai.NewOpenAICompatibleProvider(appconfig.LLMConfig{
		BaseURL:   server.URL,
		ChatModel: "strict-archive-model",
		Timeout:   time.Second,
	}, appconfig.EmbeddingConfig{})
	svc := NewScratchpadService(
		newMemoryScratchpad(),
		WithDocumentProfiles(registry, provider, 10, 2),
		WithCaptureJSONDiagnostics(root),
	)

	var logs bytes.Buffer
	previousLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(previousLogger)

	sp := scratchpad.Scratchpad{
		SessionID:       "archive-diag-session",
		InputGeneration: 12,
		ArchiveStrategy: scratchpad.ArchiveStrategyNew,
		SessionContext: scratchpad.SessionContext{
			CandidateTitle:          "写给 LLM 的 PRD",
			CandidateBody:           "讨论如何编写面向 LLM 的 PRD。",
			CandidateProfileID:      "builtin.blog-post",
			CandidateProfileVersion: 2,
			DocumentParameters: map[string]string{
				"audience":     "工程师",
				"core_message": "可执行规格说明书",
				"purpose":      "技术分享",
				"subtype":      "tutorial",
			},
		},
	}
	_, err = svc.PrepareArchive(context.Background(), sp, nil)
	if err == nil {
		t.Fatal("expected section-string failure")
	}
	var failure ai.ProviderError
	if !errors.As(err, &failure) || failure.Code != "thoughtflow.ai.invalid_json_response" || failure.Reason != "invalid_field_type" || failure.Field != "sections" || failure.RequestID != requestID {
		t.Fatalf("unexpected error: %#v (%v)", failure, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected no automatic retry on invalid section type, got calls=%d", calls.Load())
	}
	if strings.Contains(err.Error()+logs.String(), "PRIVATE-ARCHIVE-CANARY") {
		t.Fatal("raw model completion leaked to error or ordinary logs")
	}
	if !strings.Contains(logs.String(), "persisted private capture JSON diagnostic") || !strings.Contains(logs.String(), "diagnostic_path=.content-registry/private/capture/") {
		t.Fatalf("missing safe diagnostic path log: %s", logs.String())
	}

	paths, err := filepath.Glob(filepath.Join(root, ".content-registry/private/capture/*/diagnostics/*.json"))
	if err != nil || len(paths) != 1 {
		t.Fatalf("expected 1 private archive diagnostic file, got %v (err=%v)", paths, err)
	}
	info, err := os.Stat(paths[0])
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("unexpected diagnostic permissions: %v (err=%v)", info.Mode().Perm(), err)
	}
	data, err := os.ReadFile(paths[0])
	if err != nil {
		t.Fatal(err)
	}
	var record struct {
		SessionID       string                    `json:"session_id"`
		InputGeneration uint64                    `json:"input_generation"`
		Stage           string                    `json:"stage"`
		Response        ai.JSONResponseDiagnostic `json:"response"`
	}
	if err := json.Unmarshal(data, &record); err != nil {
		t.Fatal(err)
	}
	if record.SessionID != sp.SessionID || record.InputGeneration != sp.InputGeneration || record.Stage != "archive_document" || record.Response.RequestID != requestID || record.Response.Content != rawModelJSON || record.Response.ResponseHash != models.ContentHash(rawModelJSON) {
		t.Fatalf("unexpected private diagnostic record: %+v", record)
	}
}

func TestPrepareAutomaticArchiveContextPersistsPrivateJSONDiagnostic(t *testing.T) {
	const requestID = "auto-archive-context-bad-json"
	const rawModelJSON = `{"assistant_reply":"ok","document_parameters":{"purpose":{"nested":"PRIVATE-AUTO-CANARY"}}}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Request-ID", requestID)
		_ = json.NewEncoder(w).Encode(llmfixture.Response(rawModelJSON))
	}))
	defer server.Close()

	root := t.TempDir()
	registry, err := documentprofile.NewRegistry("", models.DocumentProfileBuiltinNote, documentprofile.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	provider := ai.NewOpenAICompatibleProvider(appconfig.LLMConfig{BaseURL: server.URL, Timeout: time.Second}, appconfig.EmbeddingConfig{})
	store := scratchpad.New(filepath.Join(root, "sessions"))
	sp, err := store.Save(scratchpad.Scratchpad{
		SessionID:       "auto-diag-session",
		InputGeneration: 3,
		Content:         "需要归档这段素材",
		Messages:        []scratchpad.Message{{Role: "user", Text: "需要归档这段素材"}},
		Operation:       &scratchpad.ArchiveOperation{ID: "op-auto-1", State: "preparing", InputGeneration: 3, AutoCommit: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	svc := NewScratchpadService(
		store,
		WithCaptureContextProvider(provider),
		WithDocumentProfiles(registry, provider, 10, 2),
		WithCaptureJSONDiagnostics(root),
		WithCaptureContextRetryDelays(0),
	)

	var logs bytes.Buffer
	previousLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(previousLogger)

	_, err = svc.PrepareAutomaticArchive(context.Background(), sp)
	if err == nil {
		t.Fatal("expected automatic archive context JSON failure")
	}
	if strings.Contains(err.Error()+logs.String(), "PRIVATE-AUTO-CANARY") {
		t.Fatal("raw model completion leaked to error or logs")
	}
	paths, err := filepath.Glob(filepath.Join(root, ".content-registry/private/capture/*/diagnostics/*.json"))
	if err != nil || len(paths) != 1 {
		t.Fatalf("expected 1 private diagnostic file from automatic archive context, got %v (err=%v)", paths, err)
	}
	data, err := os.ReadFile(paths[0])
	if err != nil {
		t.Fatal(err)
	}
	var record struct {
		Stage    string                    `json:"stage"`
		Response ai.JSONResponseDiagnostic `json:"response"`
	}
	if err := json.Unmarshal(data, &record); err != nil || record.Stage != "capture_context" || record.Response.RequestID != requestID || record.Response.Content != rawModelJSON {
		t.Fatalf("unexpected automatic archive diagnostic record: %+v (err=%v)", record, err)
	}
}

package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"thoughtflow/assets/documentformats"
	"thoughtflow/internal/pkg/appconfig"
	"thoughtflow/internal/pkg/documentprofile"
	"thoughtflow/internal/testutil/llmfixture"
)

func TestDocumentDraftWireJSONSchemaClosedAndOpen(t *testing.T) {
	closedProfile, err := documentprofile.Parse([]byte(documentformats.BlogPostV2), documentprofile.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	closed := documentDraftWireJSONSchema(closedProfile)
	if closed.Name != "thoughtflow_document_draft" || !closed.Strict {
		t.Fatalf("closed wire schema = %+v", closed)
	}
	if _, hasRef := closed.Schema["$ref"]; hasRef || closed.Schema["type"] != "object" || closed.Schema["additionalProperties"] != false {
		t.Fatalf("wire root schema must be an inline strict object: %+v", closed.Schema)
	}
	props := closed.Schema["properties"].(map[string]any)
	sections := props["sections"].(map[string]any)
	if sections["additionalProperties"] != false {
		t.Fatalf("closed profile must forbid unknown sections: %+v", sections)
	}
	wantAll := make([]string, 0, len(closedProfile.Sections))
	for _, s := range closedProfile.Sections {
		wantAll = append(wantAll, s.Key)
	}
	if !reflect.DeepEqual(sections["required"], wantAll) {
		t.Fatalf("closed sections required = %#v want %#v", sections["required"], wantAll)
	}

	openProfile := documentprofile.DocumentProfile{
		Sections: []documentprofile.SectionSpec{
			{Key: "summary", Required: false},
			{Key: "notes", Required: false},
		},
		Validation: documentprofile.ValidationPolicy{AllowUnknownSections: true},
	}
	open := documentDraftWireJSONSchema(openProfile)
	if open.Strict {
		t.Fatalf("open profile must disable strict flag: %+v", open)
	}
	openSections := open.Schema["properties"].(map[string]any)["sections"].(map[string]any)
	if req, ok := openSections["required"].([]string); !ok || req == nil || len(req) != 0 {
		t.Fatalf("open profile required must be non-nil empty slice: %#v", openSections["required"])
	}
	addProps, ok := openSections["additionalProperties"].(map[string]any)
	if !ok || addProps["type"] != "object" {
		t.Fatalf("open profile additionalProperties must allow DocumentSection object: %#v", openSections["additionalProperties"])
	}

	captureSchema := captureContextWireJSONSchema()
	if captureSchema.Name != "thoughtflow_capture_context" || captureSchema.Strict {
		t.Fatalf("capture schema = %+v", captureSchema)
	}
	if len(captureSchema.Schema["properties"].(map[string]any)) != 26 {
		t.Fatalf("capture schema properties count = %d want 26", len(captureSchema.Schema["properties"].(map[string]any)))
	}
}

func TestOnlyJSONSchemaUnsupportedClassification(t *testing.T) {
	cases := []struct {
		name string
		err  ProviderError
		want bool
	}{
		{"text-format-schema", ProviderError{Code: "thoughtflow.ai.conversion_unsupported", Feature: "text.format.json_schema"}, true},
		{"response-format-schema", ProviderError{Code: "thoughtflow.ai.conversion_unsupported", Feature: "response_format.json_schema"}, true},
		{"json-schema", ProviderError{Code: "thoughtflow.ai.conversion_unsupported", UnsupportedFeatures: []string{"json_schema"}}, true},
		{"schema-strict", ProviderError{Code: "thoughtflow.ai.conversion_unsupported", Feature: "text.format.json_schema.strict"}, true},
		{"http-400-schema", ProviderError{Code: "thoughtflow.ai.http_status", StatusCode: http.StatusBadRequest, Message: "Unsupported text.format type: json_schema"}, true},
		{"wholesale-text-format", ProviderError{Code: "thoughtflow.ai.conversion_unsupported", Feature: "text.format"}, false},
		{"wholesale-response-format", ProviderError{Code: "thoughtflow.ai.conversion_unsupported", Feature: "response_format"}, false},
		{"json-object", ProviderError{Code: "thoughtflow.ai.conversion_unsupported", Feature: "text.format.json_object"}, false},
		{"mixed-features", ProviderError{Code: "thoughtflow.ai.conversion_unsupported", UnsupportedFeatures: []string{"text.format.json_schema", "store"}}, false},
		{"empty-feature", ProviderError{Code: "thoughtflow.ai.conversion_unsupported"}, false},
		{"http-500-schema", ProviderError{Code: "thoughtflow.ai.http_status", StatusCode: http.StatusInternalServerError, Message: "unsupported json_schema"}, false},
		{"http-400-other", ProviderError{Code: "thoughtflow.ai.http_status", StatusCode: http.StatusBadRequest, Message: "Invalid temperature parameter"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.err.onlyJSONSchemaUnsupported(); got != tc.want {
				t.Fatalf("onlyJSONSchemaUnsupported() = %v want %v (%+v)", got, tc.want, tc.err)
			}
		})
	}
}

func TestRequiredJSONSchemaFallsBackToJSONObjectWithoutPlainTextFallback(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"conversion-text-format", http.StatusBadRequest, `{"error":{"code":"conversion_unsupported","feature":"text.format.json_schema"}}`},
		{"conversion-response-format", http.StatusBadRequest, `{"error":{"code":"conversion_unsupported","feature":"response_format.json_schema"}}`},
		{"http-400-message", http.StatusBadRequest, `{"error":{"code":"invalid_request_error","message":"text.format json_schema is not supported for this model"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var schemaCalls, objectCalls, plainCalls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					Text struct {
						Format struct {
							Type string `json:"type"`
						} `json:"format"`
					} `json:"text"`
				}
				_ = json.NewDecoder(r.Body).Decode(&req)
				w.Header().Set("Content-Type", "application/json")
				switch req.Text.Format.Type {
				case "json_schema":
					schemaCalls.Add(1)
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(tc.body))
				case "json_object":
					objectCalls.Add(1)
					_ = json.NewEncoder(w).Encode(llmfixture.Response(`{"body":"repaired markdown"}`))
				default:
					plainCalls.Add(1)
					t.Errorf("required JSON call unexpectedly fell back to plain format: %q", req.Text.Format.Type)
				}
			}))
			defer server.Close()

			p := NewOpenAICompatibleProvider(appconfig.LLMConfig{BaseURL: server.URL, ChatModel: "schema-fallback", Timeout: time.Second}, appconfig.EmbeddingConfig{})
			for i := 0; i < 2; i++ {
				res, usedFallback, err := p.responseCompletionJSONSchema(WithRequiredJSON(context.Background()), "system", "user", 0, documentRepairWireJSONSchema())
				if err != nil || usedFallback || res != `{"body":"repaired markdown"}` {
					t.Fatalf("call %d res=%q fallback=%v err=%v", i, res, usedFallback, err)
				}
			}
			if schemaCalls.Load() != 1 || objectCalls.Load() != 2 || plainCalls.Load() != 0 {
				t.Fatalf("calls schema=%d object=%d plain=%d want 1/2/0", schemaCalls.Load(), objectCalls.Load(), plainCalls.Load())
			}

			// jsonFormatCapabilities must remain clean after json_schema-only fallback.
			state, release, err := jsonFormatCapabilities.lease(context.Background(), p.jsonFormat)
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			skipFormat, completeFormat, err := state.acquire(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if completeFormat != nil {
				completeFormat(errors.New("probe aborted without network"))
			}
			if skipFormat {
				t.Fatal("json_schema rejection poisoned jsonFormatCapabilities")
			}
		})
	}
}

func TestRequiredJSONSchemaFailsImmediatelyOnWholesaleFormatUnsupported(t *testing.T) {
	for _, errBody := range []string{
		`{"error":{"code":"conversion_unsupported","feature":"text.format"}}`,
		`{"error":{"code":"conversion_unsupported","feature":"response_format"}}`,
		`{"error":{"code":"conversion_unsupported","feature":"text.format.json_object"}}`,
		`{"error":{"code":"conversion_unsupported","unsupported_features":["text.format.json_schema","store"]}}`,
	} {
		t.Run(errBody, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(errBody))
			}))
			defer server.Close()

			p := NewOpenAICompatibleProvider(appconfig.LLMConfig{BaseURL: server.URL, ChatModel: "wholesale-unsupported", Timeout: time.Second}, appconfig.EmbeddingConfig{})
			_, usedFallback, err := p.responseCompletionJSONSchema(WithRequiredJSON(context.Background()), "system", "user", 0, documentRepairWireJSONSchema())
			var failure ProviderError
			if usedFallback || !errors.As(err, &failure) || failure.Code != "thoughtflow.ai.conversion_unsupported" || calls.Load() != 1 {
				t.Fatalf("calls=%d fallback=%v err=%v", calls.Load(), usedFallback, err)
			}
		})
	}
}

func TestOptionalJSONSchemaFallbackModesAndLogs(t *testing.T) {
	t.Run("schema-only-falls-back-to-object", func(t *testing.T) {
		var logs bytes.Buffer
		prev := slog.Default()
		slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
		defer slog.SetDefault(prev)

		var schemaCalls, objectCalls, plainCalls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Text struct {
					Format struct {
						Type string `json:"type"`
					} `json:"format"`
				} `json:"text"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			w.Header().Set("Content-Type", "application/json")
			switch req.Text.Format.Type {
			case "json_schema":
				schemaCalls.Add(1)
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"code":"conversion_unsupported","feature":"text.format.json_schema"}}`))
			case "json_object":
				objectCalls.Add(1)
				_ = json.NewEncoder(w).Encode(llmfixture.Response(`{"assistant_reply":"ok"}`))
			default:
				plainCalls.Add(1)
			}
		}))
		defer server.Close()

		p := NewOpenAICompatibleProvider(appconfig.LLMConfig{BaseURL: server.URL, ChatModel: "optional-schema-only", Timeout: time.Second}, appconfig.EmbeddingConfig{})
		var sawSchema, sawObject, sawText bool
		for i := 0; i < 2; i++ {
			res, err := p.BuildCaptureContext(WithGenerationScope(context.Background(), "cap-1"), CaptureContextRequest{SessionID: "cap-1", Content: "内容"})
			if err != nil || res.AssistantReply != "ok" {
				t.Fatalf("call %d res=%+v err=%v", i, res, err)
			}
		}
		if schemaCalls.Load() != 1 || objectCalls.Load() != 2 || plainCalls.Load() != 0 {
			t.Fatalf("calls schema=%d object=%d plain=%d want 1/2/0", schemaCalls.Load(), objectCalls.Load(), plainCalls.Load())
		}

		for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
			var record map[string]any
			if err := json.Unmarshal([]byte(line), &record); err != nil {
				t.Fatal(err)
			}
			if record["endpoint"] == "/v1/responses" {
				if record["json_format"] != true {
					t.Fatalf("expected json_format=true, got %#v", record)
				}
				switch record["json_format_mode"] {
				case "json_schema":
					sawSchema = true
				case "json_object":
					sawObject = true
				case "text":
					sawText = true
				}
			}
		}
		if !sawSchema || !sawObject || sawText {
			t.Fatalf("expected json_schema and json_object mode logs without text fallback, sawSchema=%v sawObject=%v sawText=%v\n%s", sawSchema, sawObject, sawText, logs.String())
		}
	})

	t.Run("wholesale-format-skips-object-to-plain", func(t *testing.T) {
		var schemaCalls, objectCalls, plainCalls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req map[string]json.RawMessage
			_ = json.NewDecoder(r.Body).Decode(&req)
			w.Header().Set("Content-Type", "application/json")
			if rawText, exists := req["text"]; exists {
				var tf struct {
					Format struct {
						Type string `json:"type"`
					} `json:"format"`
				}
				_ = json.Unmarshal(rawText, &tf)
				if tf.Format.Type == "json_schema" {
					schemaCalls.Add(1)
				} else {
					objectCalls.Add(1)
				}
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(formatUnsupportedResponse))
				return
			}
			plainCalls.Add(1)
			_ = json.NewEncoder(w).Encode(llmfixture.Response(`{"assistant_reply":"plain ok"}`))
		}))
		defer server.Close()

		p := NewOpenAICompatibleProvider(appconfig.LLMConfig{BaseURL: server.URL, ChatModel: "optional-wholesale", Timeout: time.Second}, appconfig.EmbeddingConfig{})
		for i := 0; i < 2; i++ {
			res, err := p.BuildCaptureContext(context.Background(), CaptureContextRequest{SessionID: "cap-2", Content: "内容"})
			if err != nil || res.AssistantReply != "plain ok" {
				t.Fatalf("call %d res=%+v err=%v", i, res, err)
			}
		}
		if schemaCalls.Load() != 1 || objectCalls.Load() != 0 || plainCalls.Load() != 2 {
			t.Fatalf("calls schema=%d object=%d plain=%d want 1/0/2", schemaCalls.Load(), objectCalls.Load(), plainCalls.Load())
		}

		// Subsequent WithRequiredJSON calls still have jsonSchemaCapabilities un-poisoned.
		schemaState, release, err := jsonSchemaCapabilities.lease(context.Background(), p.jsonFormat)
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		skipSchema, completeSchema, err := schemaState.acquireWith(context.Background(), isJSONSchemaUnsupportedError)
		if err != nil {
			t.Fatal(err)
		}
		if completeSchema != nil {
			completeSchema(errors.New("probe aborted without network"))
		}
		if skipSchema {
			t.Fatal("wholesale text.format rejection should not mark jsonSchemaCapabilities unsupported")
		}
	})
}

func TestConcurrentJSONSchemaProbeAndCancellation(t *testing.T) {
	entered := make(chan struct{})
	releaseServer := make(chan struct{})
	var schemaCalls, objectCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Text struct {
				Format struct {
					Type string `json:"type"`
				} `json:"format"`
			} `json:"text"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		if req.Text.Format.Type == "json_schema" {
			if schemaCalls.Add(1) == 1 {
				close(entered)
				<-releaseServer
			}
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"code":"conversion_unsupported","feature":"text.format.json_schema"}}`))
			return
		}
		objectCalls.Add(1)
		_ = json.NewEncoder(w).Encode(llmfixture.Response(`{"body":"ok"}`))
	}))
	defer server.Close()

	p := NewOpenAICompatibleProvider(appconfig.LLMConfig{BaseURL: server.URL, ChatModel: "concurrent-schema", Timeout: 5 * time.Second}, appconfig.EmbeddingConfig{})

	// Pre-cancelled context must never touch server or cache.
	cancelledCtx, cancel := context.WithCancel(WithRequiredJSON(context.Background()))
	cancel()
	if _, _, err := p.responseCompletionJSONSchema(cancelledCtx, "s", "u", 0, documentRepairWireJSONSchema()); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled err = %v", err)
	}
	if schemaCalls.Load() != 0 || objectCalls.Load() != 0 {
		t.Fatalf("cancelled request reached server: %d/%d", schemaCalls.Load(), objectCalls.Load())
	}

	var wg sync.WaitGroup
	errs := make(chan error, 8)
	// First worker triggers the single json_schema probe.
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, fb, err := p.responseCompletionJSONSchema(WithRequiredJSON(context.Background()), "s", "u", 0, documentRepairWireJSONSchema())
		if fb {
			errs <- errors.New("unexpected plain fallback")
			return
		}
		errs <- err
	}()
	<-entered

	// Cancel one waiter while waiting on the in-flight probe.
	waiterCtx, cancelWaiter := context.WithCancel(WithRequiredJSON(context.Background()))
	go func() {
		time.Sleep(15 * time.Millisecond)
		cancelWaiter()
	}()
	if _, _, err := p.responseCompletionJSONSchema(waiterCtx, "s", "u", 0, documentRepairWireJSONSchema()); !errors.Is(err, context.Canceled) {
		t.Fatalf("waiting waiter cancel err = %v", err)
	}

	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			ctx := context.Background()
			if idx%2 == 0 {
				ctx = WithRequiredJSON(ctx)
			}
			_, fb, err := p.responseCompletionJSONSchema(ctx, "s", "u", 0, documentRepairWireJSONSchema())
			if fb {
				errs <- errors.New("unexpected plain fallback in concurrent caller")
				return
			}
			errs <- err
		}(i)
	}
	close(releaseServer)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent schema fallback error: %v", err)
		}
	}
	if schemaCalls.Load() != 1 || objectCalls.Load() != 6 {
		t.Fatalf("concurrent calls schema=%d object=%d want 1/6", schemaCalls.Load(), objectCalls.Load())
	}
}

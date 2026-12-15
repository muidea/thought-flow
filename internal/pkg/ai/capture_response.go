package ai

import (
	"encoding/json"
	"strings"
)

// Select a complete response that satisfies the required answer contract. A
// leading auxiliary JSON object is not necessarily the requested response.
// Decode each candidate independently; never merge objects or promote a nested
// example/metadata object into a conversation answer. No model retry is needed.
func parseCaptureContextResponse(content string) (captureContextJSON, error) {
	remaining := strings.TrimSpace(content)
	var firstErr error
	for start := strings.Index(remaining, "{"); start >= 0; start = strings.Index(remaining, "{") {
		candidate := extractJSONObject(remaining[start:])
		var parsed captureContextJSON
		err := json.Unmarshal([]byte(candidate), &parsed)
		if err == nil {
			if strings.TrimSpace(parsed.AssistantReply) != "" {
				return parsed, nil
			}
			err = requiredJSONFieldError{field: "assistant_reply"}
		}
		if firstErr == nil {
			firstErr = err
		}
		remaining = remaining[start+len(candidate):]
	}
	if firstErr == nil {
		var parsed captureContextJSON
		firstErr = json.Unmarshal([]byte(content), &parsed)
		if firstErr == nil {
			firstErr = requiredJSONFieldError{field: "assistant_reply"}
		}
	}
	return captureContextJSON{}, firstErr
}

func stringArraySchema() map[string]any {
	return map[string]any{"type": "array", "items": map[string]any{"type": "string"}}
}

func captureContextWireJSONSchema() jsonSchemaFormat {
	return jsonSchemaFormat{
		Name:   "thoughtflow_capture_context",
		Strict: false,
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"issues": map[string]any{
					"type": "array",
					"items": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"source_message": map[string]any{"type": "string"},
							"fields":         stringArraySchema(),
							"id":             map[string]any{"type": "string"},
							"kind":           map[string]any{"type": "string"},
							"status":         map[string]any{"type": "string"},
							"blocking":       map[string]any{"type": "boolean"},
							"message":        map[string]any{"type": "string"},
							"resolution":     map[string]any{"type": "string"},
						},
						"required":             []string{"kind", "message"},
						"additionalProperties": false,
					},
				},
				"profile_contract_hash":     map[string]any{"type": "string"},
				"assistant_reply":           map[string]any{"type": "string"},
				"topic":                     map[string]any{"type": "string"},
				"goal":                      map[string]any{"type": "string"},
				"confirmed_facts":           stringArraySchema(),
				"open_questions":            stringArraySchema(),
				"conflicts":                 stringArraySchema(),
				"candidate_title":           map[string]any{"type": "string"},
				"candidate_tags":            stringArraySchema(),
				"candidate_summary":         map[string]any{"type": "string"},
				"candidate_body":            map[string]any{"type": "string"},
				"source_links":              stringArraySchema(),
				"related_thought_ids":       stringArraySchema(),
				"suggested_topic_ids":       stringArraySchema(),
				"archive_intent":            map[string]any{"type": "string"},
				"archive_strategy":          map[string]any{"type": "string"},
				"candidate_document_family": map[string]any{"type": "string"},
				"candidate_profile_id":      map[string]any{"type": "string"},
				"candidate_profile_version": map[string]any{"type": "integer"},
				"profile_confidence":        map[string]any{"type": "integer"},
				"profile_match_reason":      map[string]any{"type": "string"},
				"profile_explicit":          map[string]any{"type": "boolean"},
				"document_parameters":       map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"}},
				"missing_profile_inputs":    stringArraySchema(),
				"archive_readiness":         map[string]any{"type": "string"},
			},
			"required":             []string{"assistant_reply"},
			"additionalProperties": false,
		},
	}
}

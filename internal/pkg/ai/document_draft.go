package ai

import (
	"reflect"
	"strings"

	"thoughtflow/internal/pkg/documentprofile"
	ds "thoughtflow/internal/pkg/documentset"
	"thoughtflow/internal/pkg/models"
)

// The dynamic profile keys and the DTO value shape are one contract. This
// schema is embedded in prompt context as DTO reference alongside wire json_schema.
func documentDraftResponseSchema(profile documentprofile.DocumentProfile) map[string]any {
	schema := responseSchema(reflect.TypeOf(models.DocumentDraft{}))
	defs := schema["$defs"].(map[string]any)
	draft := defs["DocumentDraft"].(map[string]any)
	properties := draft["properties"].(map[string]any)
	sections := map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false, "required": profile.RequiredSectionKeys()}
	if profile.Validation.AllowUnknownSections {
		sections["additionalProperties"] = map[string]any{"$ref": "#/$defs/DocumentSection"}
	}
	for _, section := range profile.Sections {
		sections["properties"].(map[string]any)[section.Key] = map[string]any{"$ref": "#/$defs/DocumentSection"}
	}
	properties["sections"] = sections
	draft["description"] = "One document, not a set, role wrapper or validation report. references and assumptions are top-level arrays, not section keys unless the profile explicitly declares those sections."
	defs["DocumentSection"].(map[string]any)["properties"].(map[string]any)["content"].(map[string]any)["description"] = "Actual Markdown body string for this exact section key, not a nested object, array or renamed field."
	return schema
}

func documentSectionObjectSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"content": map[string]any{"type": "string"},
		},
		"required":             []string{"content"},
		"additionalProperties": false,
	}
}

func documentDraftWireJSONSchema(profile documentprofile.DocumentProfile) jsonSchemaFormat {
	sectionProperties := make(map[string]any, len(profile.Sections))
	allKeys := make([]string, 0, len(profile.Sections))
	seen := make(map[string]bool, len(profile.Sections))
	for _, section := range profile.Sections {
		sectionProperties[section.Key] = documentSectionObjectSchema()
		if !seen[section.Key] {
			seen[section.Key] = true
			allKeys = append(allKeys, section.Key)
		}
	}
	sectionsSchema := map[string]any{
		"type":       "object",
		"properties": sectionProperties,
	}
	strict := !profile.Validation.AllowUnknownSections
	if strict {
		sectionsSchema["required"] = allKeys
		sectionsSchema["additionalProperties"] = false
	} else {
		required := profile.RequiredSectionKeys()
		if required == nil {
			required = []string{}
		}
		sectionsSchema["required"] = required
		sectionsSchema["additionalProperties"] = documentSectionObjectSchema()
	}
	return jsonSchemaFormat{
		Name:   "thoughtflow_document_draft",
		Strict: strict,
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"title":    map[string]any{"type": "string"},
				"summary":  map[string]any{"type": "string"},
				"sections": sectionsSchema,
				"references": map[string]any{
					"type": "array",
					"items": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"id":          map[string]any{"type": "string"},
							"source_link": map[string]any{"type": "string"},
							"title":       map[string]any{"type": "string"},
						},
						"required":             []string{"id", "source_link", "title"},
						"additionalProperties": false,
					},
				},
				"assumptions": stringArraySchema(),
			},
			"required":             []string{"title", "summary", "sections", "references", "assumptions"},
			"additionalProperties": false,
		},
	}
}

type documentDraftSectionsError struct{}

func (documentDraftSectionsError) Error() string {
	return "document draft sections contain keys not declared by the profile; references and assumptions belong at the top level"
}

// Parse exactly the normalized outer response. Never search a failed DTO for
// a nested object that happens to unmarshal with all of its fields discarded.
func decodeDocumentDraft(content string, profile documentprofile.DocumentProfile) (models.DocumentDraft, error) {
	var out models.DocumentDraft
	if err := ds.StrictJSON([]byte(content), &out); err != nil {
		return out, err
	}
	if out.Sections == nil {
		return out, requiredJSONFieldError{field: "sections"}
	}
	declared := map[string]bool{}
	for _, section := range profile.Sections {
		declared[section.Key] = true
	}
	if !profile.Validation.AllowUnknownSections {
		for key := range out.Sections {
			if !declared[key] {
				return out, documentDraftSectionsError{}
			}
		}
	}
	return out, nil
}

func validateDocumentDraftSections(draft models.DocumentDraft, profile documentprofile.DocumentProfile) error {
	for _, section := range profile.Sections {
		if section.Required && strings.TrimSpace(draft.Sections[section.Key].Content) == "" {
			return requiredJSONFieldError{field: "sections." + section.Key + ".content"}
		}
	}
	return nil
}

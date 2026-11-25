package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	mcevent "github.com/muidea/magicCommon/event"
	"thoughtflow/internal/pkg/ai"
	"thoughtflow/internal/pkg/contentlibrary"
	"thoughtflow/internal/pkg/documentprofile"
	ds "thoughtflow/internal/pkg/documentset"
	"thoughtflow/internal/pkg/documentsetflow"
	"thoughtflow/internal/pkg/documentsetstore"
	"thoughtflow/internal/pkg/documentstore"
	"thoughtflow/internal/pkg/documentvalidation"
	"thoughtflow/internal/pkg/markdown"
	"thoughtflow/internal/pkg/models"
	"thoughtflow/internal/pkg/objectlocation"
	"thoughtflow/internal/pkg/scratchpad"
)

func (s *Service) configureDocumentSets() {
	if s.workspace == nil {
		return
	}
	opts := documentsetflow.Options{Enabled: s.config.DocumentProfiles.Enabled && s.config.Documents.Enabled, Generator: ai.NewDocumentGenerationProvider(s.config.LLM), ModelHash: documentstore.HashJSON([]string{s.config.LLM.BaseURL, s.config.LLM.ChatModel}), Snapshot: s.captureSetSnapshot, SnapshotUnderLease: func(id string) (ds.CaptureSnapshot, error) { return s.captureSetSnapshotUnderLease(id, true) }}
	if s.config.LLM.APIKey != "" {
		provider := ai.NewOpenAICompatibleProvider(s.config.LLM, s.config.Embedding)
		opts.Planner = provider
		opts.Reviewer = provider
	}
	opts.Emit = func(kind string, payload map[string]any) error {
		if s.events != nil {
			event := models.DomainEvent{EventType: kind, SourceUnit: "document-set", OccurredAt: time.Now().UTC(), WorkspaceID: s.workspace.ID, ResourceType: "document-set", ResourceID: payload["set_id"].(string), PayloadVersion: 1, Payload: payload}
			if thoughtID, ok := payload["thought_id"].(string); ok {
				event.ResourceType = models.ResourceTypeThought
				event.ResourceID = thoughtID
			}
			s.events.Post(mcevent.NewEvent(kind, "document-set", "#", mcevent.NewHeader(), event))
		}
		return nil
	}
	opts.Commit = func(paths []string) error {
		if s.events != nil {
			event := models.DomainEvent{EventType: models.EventGitCommitRequested, SourceUnit: "document-set", OccurredAt: time.Now().UTC(), WorkspaceID: s.workspace.ID, ResourceType: "document-set", PayloadVersion: 1, Payload: models.GitCommitRequestedPayload{Paths: paths, Reason: "document-set"}}
			s.events.Post(mcevent.NewEvent(event.EventType, "document-set", "#", mcevent.NewHeader(), event))
		}
		return nil
	}
	s.documentSets = documentsetflow.New(s.workspace.RootPath, opts)
	if s.scratchpadSvc != nil {
		s.scratchpadSvc.SetDocumentSetCatalog(func() []documentprofile.DocumentProfileDescriptor {
			if s.documentSets == nil || !s.config.DocumentProfiles.Enabled || !s.config.Documents.Enabled {
				return nil
			}
			var out []documentprofile.DocumentProfileDescriptor
			for _, p := range s.documentSets.Profiles() {
				if p.Enabled {
					out = append(out, p.CaptureDescriptor())
				}
			}
			return out
		}, func(ref models.DocumentProfileRef) (documentprofile.DocumentProfileDescriptor, error) {
			p, err := s.documentSets.ResolveProfile(ref.ProfileID, ref.Version, ref.ContentHash)
			if err != nil {
				return documentprofile.DocumentProfileDescriptor{}, err
			}
			return p.CaptureDescriptor(), nil
		})
	}

	for _, e := range s.documentSets.Recover() {
		slog.Warn("document set recovery needs attention", "error", e)
	}
}
func (s *Service) captureSetSnapshot(id string) (ds.CaptureSnapshot, error) {
	return s.captureSetSnapshotUnderLease(id, false)
}
func (s *Service) captureSetSnapshotUnderLease(id string, underLease bool) (ds.CaptureSnapshot, error) {
	if s.scratchpad == nil {
		return ds.CaptureSnapshot{}, ds.ErrUnavailable
	}
	get := s.scratchpad.Get
	if existing, ok := s.scratchpad.(interface {
		GetExisting(string) (scratchpad.Scratchpad, error)
	}); ok {
		get = existing.GetExisting
	}
	sp, e := get(id)
	if e != nil {
		if os.IsNotExist(e) {
			return ds.CaptureSnapshot{}, fmt.Errorf("%w: %v", ds.ErrCaptureMissing, e)
		}
		return ds.CaptureSnapshot{}, e
	}
	if sp.SessionID == "" {
		return ds.CaptureSnapshot{}, ds.ErrCaptureMissing
	}
	c := ds.CaptureSnapshot{SessionID: id, Generation: sp.InputGeneration, ConfirmedFacts: sp.SessionContext.ConfirmedFacts, Sources: models.SourceManifest{SchemaVersion: 1}}
	for _, m := range sp.Messages {
		c.Messages = append(c.Messages, ds.Message{Role: m.Role, Text: m.Text})
	}
	c.ContextHash = documentstore.HashJSON(struct {
		Content  string
		Messages []ds.Message
		Context  any
	}{sp.Content, c.Messages, sp.SessionContext})
	// Freeze approved links without fetching or disclosing private evidence.
	for i, link := range sp.SessionContext.SourceLinks {
		if documentvalidation.SensitiveLocator(link) {
			return c, ds.ErrInvalid
		}
		c.Sources.Sources = append(c.Sources.Sources, models.DocumentSource{ID: fmt.Sprintf("S%d", i+1), Type: "url", Locator: link, Hash: documentstore.Hash([]byte(link)), VerificationStatus: "unverified"})
	}
	for _, thoughtID := range sp.SessionContext.RelatedThoughtIDs {
		var thought models.Thought
		var content models.ThoughtContent
		var err error
		if underLease {
			thought, content, err = markdown.ReadThoughtUnderNamespace(s.workspace.RootPath, thoughtID)
		} else {
			thought, content, err = markdown.ReadThought(s.workspace.RootPath, thoughtID)
		}
		if err != nil {
			if os.IsNotExist(err) {
				return c, fmt.Errorf("%w: %s", ds.ErrSourceMissing, thoughtID)
			}
			return c, err
		}
		c.Sources.Sources = append(c.Sources.Sources, models.DocumentSource{ID: fmt.Sprintf("S%d", len(c.Sources.Sources)+1), Type: "thought", ResourceID: thoughtID, Locator: "thought://" + thoughtID, Hash: documentstore.HashJSON(content), Version: fmt.Sprint(thought.UpdatedAt.UnixNano()), VerificationStatus: "frozen"})
	}
	c.ScopeHash = documentstore.HashJSON([]any{sp.SessionContext.Goal, sp.SessionContext.ConfirmedFacts, sp.SessionContext.DocumentParameters})
	return c, nil
}
func (s *Service) registerDocumentSetRoutes() {
	s.registry.AddHandler("/api/thoughts/:id/document-conversions", "POST", s.handleDocumentConversion)
	s.registry.AddHandler("/api/thoughts/:id/document-conversions", "GET", s.handleDocumentConversion)
	for _, route := range [][2]string{{"GET", "/api/document-set-profiles"}, {"POST", "/api/document-set-profiles"}, {"POST", "/api/capture/sessions/:id/document-set-plans"}, {"POST", "/api/capture/sessions/:id/document-set-markdown-previews"}, {"POST", "/api/capture/sessions/:id/document-set-runs"}, {"GET", "/api/document-set-runs"}, {"GET", "/api/document-set-runs/:id"}, {"POST", "/api/document-set-runs/:id/cancel"}, {"POST", "/api/document-set-runs/:id/retry"}, {"POST", "/api/document-set-runs/:id/recover"}, {"GET", "/api/document-sets/:id"}, {"GET", "/api/document-sets/:id/revisions/:revision"}, {"GET", "/api/document-sets/:id/members/:key/content"}, {"GET", "/api/document-sets/:id/search"}, {"POST", "/api/document-sets/:id/reopen-session"}, {"POST", "/api/document-sets/:id/reviews"}, {"POST", "/api/document-sets/:id/finalizations"}, {"POST", "/api/document-sets/:id/exports"}, {"POST", "/api/document-sets/:id/handoff-previews"}, {"POST", "/api/document-sets/:id/handoff-exports"}, {"POST", "/api/document-set-imports"}} {
		s.registry.AddHandler(route[1], route[0], s.handleDocumentSet)
	}
}
func setError(w http.ResponseWriter, r *http.Request, e error) {
	status, code := 500, "failed"
	switch {
	case errors.Is(e, ds.ErrPrecondition):
		status, code = 428, "precondition_required"
	case errors.Is(e, ds.ErrConflict), errors.Is(e, ds.ErrSourceMissing), errors.Is(e, objectlocation.ErrConflict), errors.Is(e, objectlocation.ErrOperationConflict), errors.Is(e, documentstore.ErrConflict):
		status, code = 409, "conflict"
	case errors.Is(e, ds.ErrInvalid), errors.Is(e, ds.ErrRules), errors.Is(e, objectlocation.ErrInvalid), errors.Is(e, objectlocation.ErrUnsafe):
		status, code = 422, "validation_blocked"
	case errors.Is(e, ds.ErrBudget):
		status, code = 422, "budget_exceeded"
	case errors.Is(e, ds.ErrUnavailable):
		status, code = 503, "unavailable"
	case errors.Is(e, os.ErrNotExist), errors.Is(e, ds.ErrCaptureMissing):
		status, code = 404, "not_found"
	case errors.Is(e, context.Canceled), errors.Is(e, context.DeadlineExceeded):
		status, code = 503, "interrupted"
	}
	writeError(w, r, status, "thoughtflow.document_set."+code, e.Error())
}
func (s *Service) handleDocumentSet(ctx context.Context, w http.ResponseWriter, r *http.Request) {
	if s.documentSets == nil {
		setError(w, r, ds.ErrUnavailable)
		return
	}
	flow := s.documentSets
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	var result any
	var e error
	status := 200
	if len(parts) < 2 {
		setError(w, r, ds.ErrInvalid)
		return
	}
	switch parts[1] {
	case "document-set-profiles":
		if r.Method == "GET" {
			result = flow.Profiles()
		} else {
			var p ds.Profile
			raw, err := io.ReadAll(io.LimitReader(r.Body, (256<<10)+1))
			e = err
			if e == nil {
				p, e = ds.ParseProfile(raw, s.documentProfiles)
			}
			if e == nil {
				e = flow.PublishProfile(p)
				result = p
				status = 201
			}
		}
	case "capture":
		if len(parts) != 5 {
			e = ds.ErrInvalid
			break
		}
		session := parts[3]
		if parts[4] == "document-set-markdown-previews" {
			var req documentsetflow.MarkdownPreviewRequest
			if e = decodeWorkspace(r, &req); e == nil {
				var plan ds.Plan
				plan, e = flow.Store.Plan(req.SetID, req.PlanID)
				if e == nil && plan.Capture.SessionID != session {
					e = ds.ErrConflict
				}
				if e == nil {
					result, e = flow.PreviewMarkdown(req)
				}
			}
		} else if parts[4] == "document-set-plans" {
			var req documentsetflow.PlanRequest
			if e = decodeWorkspace(r, &req); e == nil {
				result, e = flow.Plan(ctx, session, req)
				if e == nil {
					plan := result.(ds.Plan)
					_, e = s.scratchpad.Update(session, func(sp *scratchpad.Scratchpad) error {
						sp.DocumentSetID = plan.SetID
						sp.DocumentSetPlanID = plan.ID
						return nil
					})
				}
			}
		} else {
			var req documentsetflow.RunRequest
			if e = decodeWorkspace(r, &req); e == nil {
				plan, err := flow.Store.Plan(req.SetID, req.PlanID)
				if err != nil {
					e = err
				} else if plan.Capture.SessionID != session {
					e = ds.ErrConflict
				} else {
					result, e = flow.StartWithBinding(req, func(run ds.Run) error {
						_, err := s.scratchpad.Update(session, func(sp *scratchpad.Scratchpad) error {
							if sp.InputGeneration != run.Plan.Capture.Generation || sp.DocumentSetPlanID != run.Plan.ID {
								return ds.ErrConflict
							}
							sp.DocumentSetRunID = run.ID
							return nil
						})
						return err
					})
					status = 202
				}
			}
		}
	case "document-set-runs":
		if len(parts) == 2 {
			result, e = flow.Store.Runs()
			break
		}
		id := parts[2]
		if r.Method == "GET" {
			result, e = flow.Store.Run(id)
		} else if len(parts) == 4 && parts[3] == "cancel" {
			result, e = flow.Cancel(id)
		} else if len(parts) == 4 && parts[3] == "recover" {
			result, e = flow.RecoverRun(id)
		} else if len(parts) == 4 && parts[3] == "retry" {
			var req documentsetflow.RetryRequest
			if e = decodeWorkspace(r, &req); e == nil {
				result, e = flow.RetryWithBinding(id, req, func(run ds.Run) error {
					if s.scratchpad == nil {
						return ds.ErrUnavailable
					}
					_, err := s.scratchpad.Update(run.Plan.Capture.SessionID, func(sp *scratchpad.Scratchpad) error {
						if sp.InputGeneration != run.Plan.Capture.Generation || sp.DocumentSetID != run.Plan.SetID || (sp.DocumentSetRunID != id && sp.DocumentSetRunID != run.ID) {
							return ds.ErrConflict
						}
						sp.DocumentSetRunID = run.ID
						return nil
					})
					return err
				})
				status = 202
			}
		} else {
			e = ds.ErrInvalid
		}
	case "document-sets":
		if len(parts) < 3 {
			e = ds.ErrInvalid
			break
		}
		id := parts[2]
		if len(parts) == 3 {
			head, err := flow.Store.Head(id)
			e = err
			if e == nil {
				revisions := []ds.Revision{}
				seen := map[string]bool{}
				for _, start := range []string{head.Working, head.Finalized} {
					for rev := start; rev != "" && !seen[rev]; {
						seen[rev] = true
						v, err := flow.Store.Read(id, rev)
						if err != nil {
							e = err
							break
						}
						revisions = append(revisions, v)
						rev = v.Parent
					}
				}
				result = map[string]any{"head": head, "revisions": revisions}
			}
			break
		}
		switch parts[3] {
		case "revisions":
			if len(parts) == 5 {
				result, e = flow.Store.Read(id, parts[4])
			} else {
				e = ds.ErrInvalid
			}
		case "members":
			if len(parts) == 6 && parts[5] == "content" {
				rev := r.URL.Query().Get("set_revision")
				if rev == "" {
					e = ds.ErrPrecondition
				} else {
					key, err := url.PathUnescape(parts[4])
					if err != nil {
						e = ds.ErrInvalid
					} else {
						result, e = flow.Store.Member(id, rev, key)
					}
				}
			} else {
				e = ds.ErrInvalid
			}
		case "search":
			rev := r.URL.Query().Get("set_revision")
			if rev == "" {
				e = ds.ErrPrecondition
			} else {
				result, e = flow.Search(id, rev, r.URL.Query().Get("q"))
			}
		case "reopen-session":
			if len(parts) != 4 || r.Method != http.MethodPost {
				e = ds.ErrInvalid
			} else {
				result, e = s.reopenDocumentSetSession(ctx, id, r)
			}
		case "reviews":
			var req documentsetflow.ReviewRequest
			if e = decodeWorkspace(r, &req); e == nil {
				run, err := flow.Store.Run(req.RunID)
				if err != nil {
					e = err
				} else if run.Plan.SetID != id {
					e = ds.ErrConflict
				} else {
					result, e = flow.Review(req)
				}
			}
		case "finalizations":
			var req documentsetflow.FinalizeRequest
			if e = decodeWorkspace(r, &req); e == nil {
				result, e = flow.Finalize(id, req)
			}
		case "handoff-previews", "handoff-exports":
			var req documentsetstore.HandoffRequest
			if e = decodeWorkspace(r, &req); e == nil {
				if parts[3] == "handoff-previews" {
					result, e = flow.Store.Handoff(id, req)
				} else {
					var raw []byte
					raw, e = flow.Store.ExportHandoff(id, req)
					if e == nil {
						w.Header().Set("Content-Type", "application/zip")
						w.Header().Set("Content-Disposition", `attachment; filename="design-handoff.zip"`)
						w.Header().Set("Cache-Control", "no-store")
						w.Write(raw)
						return
					}
				}
			}
		case "exports":
			var req documentsetstore.ExportRequest
			if e = decodeWorkspace(r, &req); e == nil {
				var raw []byte
				raw, e = flow.Store.Export(id, req)
				if e == nil {
					w.Header().Set("Content-Type", "application/zip")
					w.Header().Set("Content-Disposition", `attachment; filename="document-set.zip"`)
					w.Header().Set("Cache-Control", "no-store")
					w.Write(raw)
					return
				}
			}
		default:
			e = ds.ErrInvalid
		}
	case "document-set-imports":
		operation := r.URL.Query().Get("operation_id")
		r.Body = http.MaxBytesReader(w, r.Body, documentsetstore.MaxPackageBytes+1)
		var raw []byte
		raw, e = io.ReadAll(r.Body)
		if e == nil {
			result, e = flow.Store.Import(raw, operation)
			status = 201
		}
	default:
		e = ds.ErrInvalid
	}
	if e != nil {
		setError(w, r, e)
		return
	}
	writeJSON(w, r, status, result)
}

// Archive intent selects a frozen set profile automatically. Planning and all
// generation/checking gates run on the server. Unapproved designs are saved as
// private drafts; only eligible, validated sets enter the publication path.
func (s *Service) archiveDocumentSet(ctx context.Context, sp scratchpad.Scratchpad) error {
	if s.documentSets == nil || sp.Operation == nil {
		return ds.ErrUnavailable
	}
	var old ds.Plan
	var e error
	if sp.DocumentSetPlanID != "" {
		old, e = s.documentSets.Store.Plan(sp.DocumentSetID, sp.DocumentSetPlanID)
		if e != nil {
			return e
		}
	}
	plan := old
	if old.ID == "" || old.Capture.Generation != sp.InputGeneration {
		ref := sp.SessionContext.FrozenSetProfile
		if old.ID != "" {
			ref = &models.DocumentProfileRef{ProfileID: old.Profile.ID, Version: old.Profile.Version, ContentHash: old.Profile.Hash}
		}
		if ref == nil {
			return ds.ErrInvalid
		}
		profile, err := s.documentSets.ResolveProfile(ref.ProfileID, ref.Version, ref.ContentHash)
		if err != nil {
			return err
		}
		head := ds.Head{}
		if sp.DocumentSetID != "" {
			head, err = s.documentSets.Store.HeadOrEmpty(sp.DocumentSetID)
		}
		if err != nil {
			return err
		}
		plan, e = s.documentSets.Plan(ctx, sp.SessionID, documentsetflow.PlanRequest{OperationID: sp.Operation.ID, SetID: sp.DocumentSetID, Name: profile.Name, ExpectedGeneration: &head.Generation, CaptureGeneration: &sp.InputGeneration, ProfileID: profile.ID, ProfileVersion: profile.Version, ProfileHash: profile.Hash})
		if e != nil {
			return e
		}
	}
	_, e = s.scratchpad.Update(sp.SessionID, func(current *scratchpad.Scratchpad) error {
		if current.InputGeneration != sp.InputGeneration || current.Operation == nil || current.Operation.ID != sp.Operation.ID {
			return ds.ErrConflict
		}
		current.DocumentSetID = plan.SetID
		current.DocumentSetPlanID = plan.ID
		current.DocumentSetRunID = ""
		return nil
	})
	if e != nil {
		return e
	}
	_, e = s.documentSets.StartWithBinding(documentsetflow.RunRequest{ArchiveDraft: true, OperationID: sp.Operation.ID, SetID: plan.SetID, PlanID: plan.ID, PlanHash: plan.Hash, ExpectedGeneration: &plan.BaseGeneration, CaptureGeneration: &plan.Capture.Generation}, func(run ds.Run) error {
		_, err := s.scratchpad.Update(sp.SessionID, func(current *scratchpad.Scratchpad) error {
			if current.InputGeneration != sp.InputGeneration || current.Operation == nil || current.Operation.ID != sp.Operation.ID || current.DocumentSetPlanID != plan.ID {
				return ds.ErrConflict
			}
			current.DocumentSetRunID = run.ID
			current.Operation.State = "document_set"
			current.Operation.InputGeneration = sp.InputGeneration
			if run.State == "needs_clarification" {
				clarification := captureSetClarification(plan, run.ID)
				current.Operation.State = "needs_input"
				current.Operation.Clarification = &clarification
				current.Operation.Error = strings.Join(clarification.Questions, "\n")
				current.Messages = append(current.Messages, scratchpad.Message{Role: "ai", ArchiveOperationID: current.Operation.ID, Text: captureSetClarificationText(clarification), At: time.Now().UTC()})
			}
			return nil
		})
		return err
	})
	if s.scratchpadSvc != nil {
		s.scratchpadSvc.NotifyContextUpdated(sp.SessionID)
	}
	return e
}

func (s *Service) reopenDocumentSetSession(ctx context.Context, setID string, r *http.Request) (map[string]any, error) {
	if s.scratchpad == nil || s.documentSets == nil || s.workspace == nil {
		return nil, ds.ErrUnavailable
	}
	if !documentstore.ValidID(setID) {
		return nil, ds.ErrInvalid
	}
	rawBody, err := io.ReadAll(io.LimitReader(r.Body, (1<<20)+1))
	if err != nil {
		return nil, ds.ErrInvalid
	}
	if len(rawBody) > (1 << 20) {
		return nil, ds.ErrInvalid
	}
	var req struct {
		SessionID   string `json:"session_id"`
		Kind        string `json:"kind"`
		Version     string `json:"version"`
		SetRevision string `json:"set_revision"`
	}
	if len(bytes.TrimSpace(rawBody)) > 0 {
		if err := json.Unmarshal(rawBody, &req); err != nil {
			return nil, ds.ErrInvalid
		}
	}
	sel := contentlibrary.Selection{
		Kind: strings.TrimSpace(req.Kind),
		ID:   strings.TrimSpace(req.Version),
	}
	if sel.ID == "" && strings.TrimSpace(req.SetRevision) != "" {
		sel.Kind = "revision"
		sel.ID = strings.TrimSpace(req.SetRevision)
	}
	if sel.Kind != "" && sel.Kind != "revision" && sel.Kind != "archive" {
		return nil, ds.ErrInvalid
	}
	if (sel.Kind == "") != (sel.ID == "") {
		return nil, ds.ErrInvalid
	}

	detail, err := contentlibrary.New(s.workspace.RootPath).Detail(ctx, setID, sel)
	if err != nil {
		return nil, err
	}

	var plan ds.Plan
	if detail.Selection.Kind == "archive" {
		run, err := s.documentSets.Store.Run(detail.Selection.ID)
		if err != nil {
			return nil, err
		}
		plan = run.Plan
	} else {
		rev, err := s.documentSets.Store.Read(setID, detail.Selection.ID)
		if err != nil {
			return nil, err
		}
		plan = rev.Plan
	}

	// BuildPlan strips raw conversation and confirmed facts from the public plan;
	// read the private capture snapshot when available so prior evidence indices
	// and confirmed facts remain intact for follow-up revisions.
	captureSnapshot := plan.Capture
	var privateCapture ds.CaptureSnapshot
	if err := objectlocation.ReadJSON(s.workspace.RootPath, documentsetstore.Private(setID)+"/captures/"+plan.ID+".json", &privateCapture); err == nil {
		if len(privateCapture.Messages) > 0 {
			captureSnapshot.Messages = privateCapture.Messages
		}
		if len(privateCapture.ConfirmedFacts) > 0 {
			captureSnapshot.ConfirmedFacts = privateCapture.ConfirmedFacts
		}
		if len(captureSnapshot.Sources.Sources) == 0 && len(privateCapture.Sources.Sources) > 0 {
			captureSnapshot.Sources = privateCapture.Sources
		}
	}

	profileRef := models.DocumentProfileRef{
		ProfileID:   plan.Profile.ID,
		Version:     plan.Profile.Version,
		ContentHash: plan.Profile.Hash,
	}
	if prof, err := s.documentSets.ResolveProfile(plan.Profile.ID, plan.Profile.Version, plan.Profile.Hash); err == nil {
		profileRef.Family = prof.CaptureDescriptor().Family
	} else {
		profileRef.Family = plan.Profile.CaptureDescriptor().Family
	}
	if profileRef.Family == "" {
		profileRef.Family = "design"
	}

	var sourceLinks []string
	var relatedThoughts []string
	for _, src := range captureSnapshot.Sources.Sources {
		switch src.Type {
		case "url":
			if link := strings.TrimSpace(src.Locator); link != "" {
				sourceLinks = append(sourceLinks, link)
			}
		case "thought":
			if tid := strings.TrimSpace(src.ResourceID); tid != "" {
				relatedThoughts = append(relatedThoughts, tid)
			}
		}
	}

	summary := formatDocumentSetReopenSummary(setID, detail)
	sessionID := strings.TrimSpace(req.SessionID)
	if sessionID != "" && !documentstore.ValidID(sessionID) {
		return nil, ds.ErrInvalid
	}
	if sessionID == "" {
		sessionID = models.NewEventID(time.Now().UTC())
	}
	now := time.Now().UTC()
	// Preserve prior capture messages at their original indices so carried-over
	// confirmed fact/condition evidence remains valid across set revisions.
	messages := make([]scratchpad.Message, 0, len(captureSnapshot.Messages)+1)
	msgTime := plan.CreatedAt
	if msgTime.IsZero() {
		msgTime = now
	}
	for _, msg := range captureSnapshot.Messages {
		messages = append(messages, scratchpad.Message{Role: msg.Role, Text: msg.Text, At: msgTime})
	}
	messages = append(messages, scratchpad.Message{Role: "ai", Text: summary, At: now})
	sp := scratchpad.Scratchpad{
		SessionID:       sessionID,
		DocumentSetID:   setID,
		Title:           detail.Title,
		Messages:        messages,
		ArchiveStrategy: scratchpad.ArchiveStrategyUpdate,
		ArchiveIntent:   scratchpad.ArchiveIntentMenu,
		SessionContext: scratchpad.SessionContext{
			Topic:                   detail.Title,
			Goal:                    strings.TrimSpace(detail.Description),
			CandidateTitle:          detail.Title,
			CandidateSummary:        summary,
			CandidateBody:           summary,
			ConfirmedFacts:          append([]string(nil), captureSnapshot.ConfirmedFacts...),
			OpenQuestions:           append([]string(nil), detail.Questions...),
			SourceLinks:             sourceLinks,
			RelatedThoughtIDs:       relatedThoughts,
			ArchiveIntent:           scratchpad.ArchiveIntentMenu,
			ArchiveStrategy:         scratchpad.ArchiveStrategyUpdate,
			CandidateDocumentFamily: profileRef.Family,
			CandidateProfileID:      profileRef.ProfileID,
			CandidateProfileVersion: profileRef.Version,
			CandidateProfileKind:    "document_set",
			FrozenSetProfile:        &profileRef,
			ProfileExplicit:         true,
			ProfileConfidence:       100,
			ProfileMatchReason:      "inherited existing document set profile",
			ArchiveReadiness:        "ready",
		},
	}

	created, err := s.scratchpad.Update(sessionID, func(current *scratchpad.Scratchpad) error {
		if current.SessionGeneration != 0 {
			return ds.ErrConflict
		}
		*current = sp
		return nil
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"session_id": created.SessionID,
		"scratchpad": created,
		"set_id":     setID,
		"selection":  detail.Selection,
	}, nil
}

func formatDocumentSetReopenSummary(setID string, detail contentlibrary.Detail) string {
	var b strings.Builder
	title := strings.TrimSpace(detail.Title)
	if title == "" {
		title = setID
	}
	fmt.Fprintf(&b, "## %s\n\n", title)
	fmt.Fprintf(&b, "- Set ID: `%s`\n", setID)
	fmt.Fprintf(&b, "- Version: `%s:%s` (%s)\n", detail.Selection.Kind, detail.Selection.ID, detail.State)
	if desc := strings.TrimSpace(detail.Description); desc != "" {
		fmt.Fprintf(&b, "\n%s\n", desc)
	}
	if len(detail.Members) > 0 {
		b.WriteString("\n### Members\n")
		for _, m := range detail.Members {
			role := strings.TrimSpace(m.Role)
			if role != "" {
				fmt.Fprintf(&b, "- %s (`%s` · %s)\n", firstNonEmpty(strings.TrimSpace(m.Title), m.Key), m.Key, role)
			} else {
				fmt.Fprintf(&b, "- %s (`%s`)\n", firstNonEmpty(strings.TrimSpace(m.Title), m.Key), m.Key)
			}
		}
	}
	if len(detail.Questions) > 0 {
		b.WriteString("\n### Open Questions\n")
		for _, q := range detail.Questions {
			fmt.Fprintf(&b, "- %s\n", q)
		}
	}
	return strings.TrimSpace(b.String())
}

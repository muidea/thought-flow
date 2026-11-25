package service

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"thoughtflow/internal/pkg/contentlibrary"
	ds "thoughtflow/internal/pkg/documentset"
	"thoughtflow/internal/pkg/documentsetflow"
	"thoughtflow/internal/pkg/scratchpad"
	"thoughtflow/internal/testutil/designfixture"
)

func TestDocumentSetReopenSessionFromRevisionAndArchiveDraft(t *testing.T) {
	t.Run("revision", func(t *testing.T) {
		ctx := context.Background()
		s, _ := documentHTTPFixture(t, "design")
		c, shared := designfixture.Capture()
		store := scratchpad.New(filepath.Join(s.workspace.RootPath, "sessions"))
		s.scratchpad = store
		sp, err := store.Save(scratchpad.Scratchpad{
			SessionID:       c.SessionID,
			InputGeneration: 1,
			Messages:        []scratchpad.Message{{Role: "user", Text: c.Messages[0].Text}},
		})
		if err != nil {
			t.Fatal(err)
		}
		s.documentSets = documentsetflow.New(s.workspace.RootPath, documentsetflow.Options{
			Enabled:            true,
			ModelHash:          "reopen-test-model",
			Snapshot:           s.captureSetSnapshot,
			SnapshotUnderLease: func(id string) (ds.CaptureSnapshot, error) { return s.captureSetSnapshotUnderLease(id, true) },
			Generator:          engineeringHTTPGenerator{},
			Reviewer:           engineeringHTTPReviewer{},
		})
		t.Cleanup(s.documentSets.Close)

		post := func(path string, body any) *httptest.ResponseRecorder {
			raw, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
			res := httptest.NewRecorder()
			s.handleDocumentSet(ctx, res, req)
			return res
		}

		profile := ds.Builtins()[2]
		zero := uint64(0)
		planRes := post("/api/capture/sessions/"+c.SessionID+"/document-set-plans", documentsetflow.PlanRequest{
			OperationID:        "reopen-base-plan",
			ExpectedGeneration: &zero,
			CaptureGeneration:  &sp.InputGeneration,
			ProfileID:          profile.ID,
			ProfileVersion:     profile.Version,
			ProfileHash:        profile.Hash,
			Shared:             &shared,
		})
		if planRes.Code != http.StatusOK {
			t.Fatalf("plan status=%d body=%s", planRes.Code, planRes.Body.String())
		}
		var planEnv struct {
			Data ds.Plan `json:"data"`
		}
		if err := json.Unmarshal(planRes.Body.Bytes(), &planEnv); err != nil {
			t.Fatal(err)
		}
		plan := planEnv.Data

		runRes := post("/api/capture/sessions/"+c.SessionID+"/document-set-runs", documentsetflow.RunRequest{
			OperationID:        "reopen-base-run",
			SetID:              plan.SetID,
			PlanID:             plan.ID,
			PlanHash:           plan.Hash,
			ExpectedGeneration: &zero,
			CaptureGeneration:  &sp.InputGeneration,
		})
		if runRes.Code != http.StatusAccepted {
			t.Fatalf("run status=%d body=%s", runRes.Code, runRes.Body.String())
		}
		deadline := time.Now().Add(60 * time.Second)
		var run ds.Run
		for time.Now().Before(deadline) {
			run, err = s.documentSets.Store.Run("reopen-base-run")
			if err != nil {
				t.Fatal(err)
			}
			if run.State == "committed" || strings.HasPrefix(run.State, "failed") {
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
		if run.State != "committed" {
			t.Fatalf("run state=%q err=%q", run.State, run.Error)
		}
		head, err := s.documentSets.Store.Head(plan.SetID)
		if err != nil || head.Working == "" {
			t.Fatalf("head=%#v err=%v", head, err)
		}
		firstRevID := head.Working

		// Default reopen (empty JSON body) picks latest revision.
		defaultRes := post("/api/document-sets/"+plan.SetID+"/reopen-session", map[string]any{})
		if defaultRes.Code != http.StatusOK {
			t.Fatalf("default reopen status=%d body=%s", defaultRes.Code, defaultRes.Body.String())
		}
		var defaultEnv struct {
			Data struct {
				SessionID string                   `json:"session_id"`
				SetID     string                   `json:"set_id"`
				Selection contentlibrary.Selection `json:"selection"`
			} `json:"data"`
		}
		if err := json.Unmarshal(defaultRes.Body.Bytes(), &defaultEnv); err != nil {
			t.Fatal(err)
		}
		if defaultEnv.Data.SessionID == "" || defaultEnv.Data.SetID != plan.SetID || defaultEnv.Data.Selection.Kind != "revision" || defaultEnv.Data.Selection.ID != firstRevID {
			t.Fatalf("unexpected default reopen payload: %#v", defaultEnv.Data)
		}

		// Explicit revision & session_id reopen.
		reopenID := "reopen-rev-1"
		explicitRes := post("/api/document-sets/"+plan.SetID+"/reopen-session", map[string]any{
			"session_id": reopenID,
			"kind":       "revision",
			"version":    firstRevID,
		})
		if explicitRes.Code != http.StatusOK {
			t.Fatalf("explicit reopen status=%d body=%s", explicitRes.Code, explicitRes.Body.String())
		}

		reopened, err := store.Get(reopenID)
		if err != nil {
			t.Fatal(err)
		}
		if reopened.DocumentSetID != plan.SetID || reopened.DocumentSetPlanID != "" || reopened.DocumentSetRunID != "" {
			t.Fatalf("unexpected scratchpad set binding: %#v", reopened)
		}
		if reopened.SessionContext.CandidateProfileKind != "document_set" || !reopened.SessionContext.ProfileExplicit {
			t.Fatalf("unexpected session context flags: %#v", reopened.SessionContext)
		}
		if reopened.SessionContext.FrozenSetProfile == nil || reopened.SessionContext.FrozenSetProfile.ProfileID != plan.Profile.ID {
			t.Fatalf("unexpected frozen set profile: %#v", reopened.SessionContext.FrozenSetProfile)
		}
		if len(reopened.Messages) != len(c.Messages)+1 {
			t.Fatalf("unexpected message count=%d want %d: %#v", len(reopened.Messages), len(c.Messages)+1, reopened.Messages)
		}
		lastMsg := reopened.Messages[len(reopened.Messages)-1]
		if lastMsg.Role != "ai" || !strings.Contains(lastMsg.Text, reopened.Title) {
			t.Fatalf("unexpected trailing assistant summary message: %#v", lastMsg)
		}

		// Conflict check on reusing an already initialized session_id.
		conflictRes := post("/api/document-sets/"+plan.SetID+"/reopen-session", map[string]any{
			"session_id": reopenID,
			"kind":       "revision",
			"version":    firstRevID,
		})
		if conflictRes.Code != http.StatusConflict {
			t.Fatalf("duplicate reopen status=%d want 409 body=%s", conflictRes.Code, conflictRes.Body.String())
		}

		// Adding follow-up input and planning against the bound DocumentSetID targets the existing set cleanly.
		updated, err := store.Update(reopenID, func(cur *scratchpad.Scratchpad) error {
			cur.Messages = append(cur.Messages, scratchpad.Message{Role: "user", Text: "Refine verification coverage for restart durability.", At: time.Now().UTC()})
			cur.InputGeneration++
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		nextPlanRes := post("/api/capture/sessions/"+reopenID+"/document-set-plans", documentsetflow.PlanRequest{
			OperationID:        "reopen-followup-plan",
			SetID:              updated.DocumentSetID,
			ExpectedGeneration: &head.Generation,
			CaptureGeneration:  &updated.InputGeneration,
			ProfileID:          updated.SessionContext.FrozenSetProfile.ProfileID,
			ProfileVersion:     updated.SessionContext.FrozenSetProfile.Version,
			ProfileHash:        updated.SessionContext.FrozenSetProfile.ContentHash,
			Shared:             &shared,
		})
		if nextPlanRes.Code != http.StatusOK {
			t.Fatalf("followup plan status=%d body=%s", nextPlanRes.Code, nextPlanRes.Body.String())
		}
		var nextPlanEnv struct {
			Data ds.Plan `json:"data"`
		}
		if err := json.Unmarshal(nextPlanRes.Body.Bytes(), &nextPlanEnv); err != nil {
			t.Fatal(err)
		}
		if nextPlanEnv.Data.SetID != plan.SetID || nextPlanEnv.Data.BaseGeneration != head.Generation {
			t.Fatalf("followup plan=%#v", nextPlanEnv.Data)
		}
		// Original revision remains intact on disk.
		if _, err := s.documentSets.Store.Read(plan.SetID, firstRevID); err != nil {
			t.Fatalf("original revision %q damaged: %v", firstRevID, err)
		}
	})

	t.Run("archive_draft_and_errors", func(t *testing.T) {
		ctx := context.Background()
		s, run := savedLibraryFixture(t)
		post := func(path string, body any) *httptest.ResponseRecorder {
			raw, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
			res := httptest.NewRecorder()
			s.handleDocumentSet(ctx, res, req)
			return res
		}

		res := post("/api/document-sets/"+run.Plan.SetID+"/reopen-session", map[string]any{
			"session_id": "reopen-archive-1",
			"kind":       "archive",
			"version":    run.ID,
		})
		if res.Code != http.StatusOK {
			t.Fatalf("archive reopen status=%d body=%s", res.Code, res.Body.String())
		}
		var env struct {
			Data struct {
				SessionID  string                   `json:"session_id"`
				Selection  contentlibrary.Selection `json:"selection"`
				Scratchpad scratchpad.Scratchpad    `json:"scratchpad"`
			} `json:"data"`
		}
		if err := json.Unmarshal(res.Body.Bytes(), &env); err != nil {
			t.Fatal(err)
		}
		if env.Data.SessionID != "reopen-archive-1" || env.Data.Selection.Kind != "archive" || env.Data.Selection.ID != run.ID {
			t.Fatalf("unexpected archive reopen payload: %#v", env.Data)
		}
		if env.Data.Scratchpad.DocumentSetID != run.Plan.SetID || env.Data.Scratchpad.SessionContext.FrozenSetProfile == nil {
			t.Fatalf("unexpected archive reopen scratchpad: %#v", env.Data.Scratchpad)
		}

		if missing := post("/api/document-sets/missing-set/reopen-session", map[string]any{}); missing.Code != http.StatusNotFound {
			t.Fatalf("missing set status=%d want 404 body=%s", missing.Code, missing.Body.String())
		}
		if invalidKind := post("/api/document-sets/"+run.Plan.SetID+"/reopen-session", map[string]any{"kind": "invalid", "version": run.ID}); invalidKind.Code != http.StatusUnprocessableEntity {
			t.Fatalf("invalid kind status=%d want 422 body=%s", invalidKind.Code, invalidKind.Body.String())
		}
		if partial := post("/api/document-sets/"+run.Plan.SetID+"/reopen-session", map[string]any{"kind": "revision"}); partial.Code != http.StatusUnprocessableEntity {
			t.Fatalf("partial selection status=%d want 422 body=%s", partial.Code, partial.Body.String())
		}
		if badSession := post("/api/document-sets/"+run.Plan.SetID+"/reopen-session", map[string]any{"session_id": "../escape"}); badSession.Code != http.StatusUnprocessableEntity {
			t.Fatalf("traversal session_id status=%d want 422 body=%s", badSession.Code, badSession.Body.String())
		}
	})
}

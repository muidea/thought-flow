package service

import (
	"context"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	capturebiz "thoughtflow/internal/modules/capture/biz"
	"thoughtflow/internal/pkg/ai"
	"thoughtflow/internal/pkg/appconfig"
	"thoughtflow/internal/pkg/documentprofile"
	"thoughtflow/internal/pkg/models"
	"thoughtflow/internal/pkg/scratchpad"
)

type auditBlockingGenerator struct{ started, release chan struct{} }

func (g *auditBlockingGenerator) GenerateDocument(ctx context.Context, req ai.DocumentGenerationRequest) (models.DocumentDraft, error) {
	select {
	case g.started <- struct{}{}:
	default:
	}
	select {
	case <-g.release:
	case <-ctx.Done():
		return models.DocumentDraft{}, ctx.Err()
	}
	return ai.NewLocalRefineProvider().GenerateDocument(ctx, req)
}

func TestArchiveRegressionPreviewOverwritingNewMessage(t *testing.T) {
	root := t.TempDir()
	store := scratchpad.New(filepath.Join(root, "scratchpad"))
	registry, err := documentprofile.NewRegistry("", "", documentprofile.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	gen := &auditBlockingGenerator{make(chan struct{}, 1), make(chan struct{})}
	svc := capturebiz.NewScratchpadService(store, capturebiz.WithDocumentProfiles(registry, gen, 10, 0))
	initial := scratchpad.Scratchpad{SessionID: "audit", Content: "original", Messages: []scratchpad.Message{{Role: "user", Text: "original"}}, SessionContext: scratchpad.SessionContext{CandidateBody: "original content", CandidateProfileID: "builtin.design-doc", CandidateProfileVersion: 1, DocumentParameters: map[string]string{"problem": "failure", "goals": "recovery", "non_goals": "scope"}}}
	if _, err := store.Save(initial); err != nil {
		t.Fatal(err)
	}
	handler := &Service{scratchpad: store, scratchpadSvc: svc, captureService: capturebiz.NewService(&models.Workspace{RootPath: root}, nil, nil)}
	res := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/capture/sessions/audit/archive/preview", nil)
	done := make(chan struct{})
	go func() { defer close(done); handler.handleArchivePreview(req.Context(), res, req) }()
	select {
	case <-gen.started:
	case <-time.After(10 * time.Second):
		t.Fatal("generation not entered")
	}
	if _, err := svc.AppendMessage("audit", "user", "NEW MESSAGE DURING PREVIEW"); err != nil {
		close(gen.release)
		t.Fatal(err)
	}
	before, _ := store.Get("audit")
	if len(before.Messages) != 2 {
		close(gen.release)
		t.Fatalf("concurrent message not saved: %d", len(before.Messages))
	}
	close(gen.release)
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("handler timeout")
	}
	after, _ := store.Get("audit")
	if res.Code != 200 {
		t.Fatalf("preview status=%d body=%s", res.Code, res.Body)
	}
	if len(after.Messages) != 2 || !strings.Contains(after.Content, "NEW MESSAGE DURING PREVIEW") {
		t.Fatalf("new message was lost, messages=%d content=%q", len(after.Messages), after.Content)
	}
	reloaded, _ := scratchpad.New(filepath.Join(root, "scratchpad")).Get("audit")
	if len(reloaded.Messages) != 2 {
		t.Fatal("new message missing on disk")
	}
	if after.ArchivePreview != nil {
		t.Fatal("stale preview was published")
	}
}

type queuedArchiveBackground struct{ work []func() }

func (b *queuedArchiveBackground) AsyncFunction(f func()) error {
	b.work = append(b.work, f)
	return nil
}

func TestArchiveAcceptedRequestSurvivesDisconnectAndStoreRestart(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "sessions")
	store := scratchpad.New(stateDir)
	registry, e := documentprofile.NewRegistry("", "", documentprofile.Limits{})
	if e != nil {
		t.Fatal(e)
	}
	capture := capturebiz.NewService(&models.Workspace{ID: "test", RootPath: root}, nil, nil)
	svc := capturebiz.NewScratchpadService(store, capturebiz.WithCapture(capture), capturebiz.WithDocumentProfiles(registry, nil, 10, 1))
	_, e = store.Save(scratchpad.Scratchpad{SessionID: "accepted", Content: "Persist accepted intent", SessionContext: scratchpad.SessionContext{CandidateTitle: "Accepted", CandidateBody: "Persist accepted intent", CandidateProfileID: "builtin.note", CandidateProfileVersion: 1}})
	if e != nil {
		t.Fatal(e)
	}
	background := &queuedArchiveBackground{}
	handler := &Service{scratchpad: store, scratchpadSvc: svc, captureService: capture, background: background}
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest("POST", "/api/capture/sessions/accepted/archive/preview", strings.NewReader(`{"commit_after_preview":true}`)).WithContext(ctx)
	response := httptest.NewRecorder()
	handler.handleArchivePreview(ctx, response, req)
	if response.Code != 202 || len(background.work) != 1 {
		t.Fatalf("not accepted: %d %s", response.Code, response.Body)
	}
	cancel()
	before, _ := store.Get("accepted")
	read := httptest.NewRecorder()
	get := httptest.NewRequest("GET", req.URL.String(), nil)
	handler.handleArchivePreview(get.Context(), read, get)
	after, _ := store.Get("accepted")
	if after.SessionGeneration != before.SessionGeneration {
		t.Fatal("GET mutated state")
	}
	// Discard the queued process and reload only the durable files.
	restored := scratchpad.New(stateDir)
	restoredSvc := capturebiz.NewScratchpadService(restored, capturebiz.WithCapture(capture), capturebiz.WithDocumentProfiles(registry, nil, 10, 1))
	nextQueue := &queuedArchiveBackground{}
	restarted := &Service{scratchpad: restored, scratchpadSvc: restoredSvc, captureService: capture, background: nextQueue}
	restarted.resumeCaptureArchives()
	if len(nextQueue.work) != 1 {
		t.Fatal("accepted operation was not resumed")
	}
	nextQueue.work[0]()
	saved, _ := restored.Get("accepted")
	if saved.Operation.State != "saved" || saved.CommittedThoughtID == "" {
		t.Fatalf("not archived without client: %+v", saved)
	}
	if _, e := capture.GetThought(context.Background(), saved.CommittedThoughtID); e != nil {
		t.Fatal(e)
	}
}
func TestArchiveShutdownCancelsAndLeavesResumableOperation(t *testing.T) {
	root := t.TempDir()
	store := scratchpad.New(filepath.Join(root, "sessions"))
	registry, e := documentprofile.NewRegistry("", "", documentprofile.Limits{})
	if e != nil {
		t.Fatal(e)
	}
	capture := capturebiz.NewService(&models.Workspace{ID: "test", RootPath: root}, nil, nil)
	gen := &auditBlockingGenerator{make(chan struct{}, 1), make(chan struct{})}
	svc := capturebiz.NewScratchpadService(store, capturebiz.WithCapture(capture), capturebiz.WithDocumentProfiles(registry, gen, 10, 1))
	_, e = store.Save(scratchpad.Scratchpad{SessionID: "stop", Content: "Original", SessionContext: scratchpad.SessionContext{CandidateBody: "Original", CandidateTitle: "Title", CandidateProfileID: "builtin.design-doc", CandidateProfileVersion: 1, DocumentParameters: map[string]string{"problem": "failure", "goals": "recovery", "non_goals": "scope"}}})
	if e != nil {
		t.Fatal(e)
	}
	ctx, cancel := context.WithCancel(context.Background())
	queue := &queuedArchiveBackground{}
	handler := &Service{scratchpad: store, scratchpadSvc: svc, captureService: capture, background: queue, shutdownCtx: ctx, shutdownCancel: cancel}
	sp, e := svc.BeginPreview("stop", false)
	if e != nil {
		t.Fatal(e)
	}
	if e = handler.startCaptureArchive(sp); e != nil {
		t.Fatal(e)
	}
	done := make(chan struct{})
	go func() { defer close(done); queue.work[0]() }()
	select {
	case <-gen.started:
	case <-time.After(5 * time.Second):
		t.Fatal("worker not started")
	}
	closed := make(chan struct{})
	go func() { handler.Close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown did not drain")
	}
	<-done
	final, _ := scratchpad.New(filepath.Join(root, "sessions")).Get("stop")
	if final.Operation.State != "interrupted" || final.Content != "Original" {
		t.Fatalf("interrupted operation lost: %+v", final)
	}
}

func TestCaptureDraftRemainsPrivateWhenPublicSharingIsEnabled(t *testing.T) {
	workspace := &models.Workspace{ID: "test", RootPath: t.TempDir()}
	capture := capturebiz.NewService(workspace, nil, nil)
	service := &Service{captureService: capture, workspace: workspace, config: appconfig.Config{Server: appconfig.ServerConfig{PublicThoughtsEnabled: true}}}
	for _, draft := range []bool{true, false} {
		result, e := capture.Capture(context.Background(), models.CaptureCommand{Type: models.ThoughtTypeText, Title: "Public gate fixture", Content: "Content for explicit sharing gate", CaptureDraft: draft})
		if e != nil {
			t.Fatal(e)
		}
		request := httptest.NewRequest("GET", "/p/thoughts/"+result.Thought.ID, nil)
		response := httptest.NewRecorder()
		service.handlePublicThought(request.Context(), response, request)
		if draft {
			if response.Code != 404 || !strings.Contains(response.Body.String(), "thoughtflow.document.not_final") {
				t.Fatalf("private draft leaked: %d %s", response.Code, response.Body)
			}
		} else if response.Code != 200 {
			t.Fatalf("ordinary public control failed: %d %s", response.Code, response.Body)
		}
	}
}

func TestArchiveStartupDoesNotRegenerateUnknownCompletion(t *testing.T) {
	root := t.TempDir()
	for _, state := range []string{"preparing", "interrupted", "saving"} {
		store := scratchpad.New(filepath.Join(root, state))
		_, err := store.Save(scratchpad.Scratchpad{SessionID: "unknown", Content: "User input remains", InputGeneration: 2, Operation: &scratchpad.ArchiveOperation{ID: "op-unknown", State: state, GenerationStarted: true, InputGeneration: 2, AutoCommit: true}})
		if err != nil {
			t.Fatal(err)
		}
		if state == "preparing" {
			if _, err := store.Update("unknown", func(sp *scratchpad.Scratchpad) error {
				sp.SaveCommand = &scratchpad.SaveCommand{OperationID: "prior-save", State: "completed"}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		// Reopen storage to model a restart after a request was sent, before output
		// publication. Recovery must not queue another model request.
		store = scratchpad.New(filepath.Join(root, state))
		svc := capturebiz.NewScratchpadService(store)
		queue := &queuedArchiveBackground{}
		handler := &Service{scratchpad: store, scratchpadSvc: svc, background: queue}
		handler.resumeCaptureArchives()
		got, err := store.Get("unknown")
		if err != nil || len(queue.work) != 0 || got.Operation.State != "failed" || got.Content != "User input remains" || !strings.Contains(got.Operation.Error, "explicit retry") {
			t.Fatalf("unknown execution replayed: %+v %v", got, err)
		}
		next, err := svc.BeginPreview("unknown", true)
		if err != nil || next.Operation.GenerationStarted || next.Operation.ID == "op-unknown" {
			t.Fatalf("explicit retry unavailable: %+v %v", next, err)
		}
	}
}

type archiveBudgetRecordingGenerator struct {
	perCall   time.Duration
	first     models.DocumentDraft
	repaired  models.DocumentDraft
	deadlines []time.Time
	starts    []time.Time
}

func (g *archiveBudgetRecordingGenerator) GenerationTimeout() time.Duration { return g.perCall }

func (g *archiveBudgetRecordingGenerator) GenerateDocument(ctx context.Context, _ ai.DocumentGenerationRequest) (models.DocumentDraft, error) {
	deadline, ok := ctx.Deadline()
	if !ok {
		return models.DocumentDraft{}, errors.New("missing generation deadline")
	}
	g.starts = append(g.starts, time.Now())
	g.deadlines = append(g.deadlines, deadline)
	if len(g.deadlines) == 1 {
		time.Sleep(15 * time.Millisecond)
		return g.first, nil
	}
	return g.repaired, nil
}

func TestStartCaptureArchiveMultiStepBudgetCoversSlowFirstAttemptAndRepair(t *testing.T) {
	root := t.TempDir()
	store := scratchpad.New(filepath.Join(root, "sessions"))
	registry, err := documentprofile.NewRegistry("", models.DocumentProfileBuiltinNote, documentprofile.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	firstDraft := models.DocumentDraft{
		Title:   "写给 LLM 的 PRD",
		Summary: "面向 LLM 的可执行 PRD 方法。",
		Sections: map[string]models.DocumentSection{
			"lead":       {Content: strings.Repeat("介绍可执行规格说明书的背景与价值。", 6)},
			"body":       {Content: strings.Repeat("详述环境、输入、步骤、预期、验证与失败处理。", 6)},
			"example":    {Content: strings.Repeat("展示任务依赖与追踪矩阵示例。", 6)},
			"conclusion": {Content: strings.Repeat("给出三步落地建议。", 6)},
		},
	}
	repairedDraft := firstDraft
	repairedDraft.Sections = map[string]models.DocumentSection{
		"lead":       firstDraft.Sections["lead"],
		"body":       firstDraft.Sections["body"],
		"example":    {Content: firstDraft.Sections["example"].Content + "\n\n注：示例未运行验证。"},
		"conclusion": firstDraft.Sections["conclusion"],
	}

	const perCallTimeout = 30 * time.Second
	gen := &archiveBudgetRecordingGenerator{
		perCall:  perCallTimeout,
		first:    firstDraft,
		repaired: repairedDraft,
	}

	capture := capturebiz.NewService(&models.Workspace{ID: "test", RootPath: root}, nil, nil)
	svc := capturebiz.NewScratchpadService(store,
		capturebiz.WithCapture(capture),
		capturebiz.WithDocumentProfiles(registry, gen, 10, 2),
	)
	if _, err := store.Save(scratchpad.Scratchpad{
		SessionID:       "slow-repair",
		Content:         "输出一份如何编写 PRD 的博文",
		ArchiveStrategy: scratchpad.ArchiveStrategyNew,
		SessionContext: scratchpad.SessionContext{
			CandidateTitle:          "写给 LLM 的 PRD",
			CandidateBody:           "讨论如何编写面向 LLM 的 PRD，包含环境、输入、步骤、预期、验证和失败处理。",
			CandidateProfileID:      "builtin.blog-post",
			CandidateProfileVersion: 2,
			DocumentParameters: map[string]string{
				"audience":     "工程师",
				"core_message": "PRD 是可执行规格说明书",
				"purpose":      "技术分享",
				"subtype":      "tutorial",
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	handler := &Service{
		scratchpad:     store,
		scratchpadSvc:  svc,
		captureService: capture,
		config: appconfig.Config{
			LLM:              appconfig.LLMConfig{Timeout: perCallTimeout},
			DocumentProfiles: appconfig.DocumentProfilesConfig{MaxRepairAttempts: 2},
		},
	}
	if got := handler.captureArchiveTimeout(); got != 4*perCallTimeout {
		t.Fatalf("captureArchiveTimeout() = %v, want %v", got, 4*perCallTimeout)
	}
	// Disabled document profiles should not inflate repair steps from default struct state.
	noProfilesSvc := capturebiz.NewScratchpadService(store)
	noProfilesHandler := &Service{
		scratchpadSvc: noProfilesSvc,
		config:        appconfig.Config{LLM: appconfig.LLMConfig{Timeout: perCallTimeout}},
	}
	if got := noProfilesHandler.captureArchiveTimeout(); got != 2*perCallTimeout {
		t.Fatalf("captureArchiveTimeout() without profiles = %v, want %v", got, 2*perCallTimeout)
	}
	// Overflowing configuration values must clamp safely to a positive duration.
	overflowHandler := &Service{
		config: appconfig.Config{
			LLM:              appconfig.LLMConfig{Timeout: 24 * time.Hour},
			DocumentProfiles: appconfig.DocumentProfilesConfig{MaxRepairAttempts: math.MaxInt},
		},
	}
	if got := overflowHandler.captureArchiveTimeout(); got <= 0 {
		t.Fatalf("captureArchiveTimeout() overflowed: %v", got)
	}

	sp, err := svc.BeginPreview("slow-repair", true)
	if err != nil {
		t.Fatal(err)
	}
	if err := handler.startCaptureArchive(sp); err != nil {
		t.Fatal(err)
	}
	final, err := store.Get("slow-repair")
	if err != nil {
		t.Fatal(err)
	}
	if len(gen.deadlines) != 2 || final.Operation == nil || final.Operation.State != "saved" || final.CommittedThoughtID == "" {
		t.Fatalf("multi-step archive did not finish across repair: attempts=%d op=%+v thought=%q", len(gen.deadlines), final.Operation, final.CommittedThoughtID)
	}
	for i, deadline := range gen.deadlines {
		budget := deadline.Sub(gen.starts[i])
		if budget < perCallTimeout-2*time.Second || budget > perCallTimeout+time.Second {
			t.Fatalf("attempt %d budget = %v, want ~%v", i+1, budget, perCallTimeout)
		}
	}
	if !gen.deadlines[1].After(gen.deadlines[0]) {
		t.Fatalf("repair attempt shared first attempt deadline: first=%v second=%v", gen.deadlines[0], gen.deadlines[1])
	}
}

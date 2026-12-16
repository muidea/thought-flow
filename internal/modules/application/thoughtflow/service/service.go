package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	mcevent "github.com/muidea/magicCommon/event"
	"github.com/muidea/magicCommon/framework/configuration"
	engine "github.com/muidea/magicEngine/http"

	capturebiz "thoughtflow/internal/modules/capture/biz"
	composebiz "thoughtflow/internal/modules/compose/biz"
	refinerbiz "thoughtflow/internal/modules/refiner/biz"
	searchbiz "thoughtflow/internal/modules/search/biz"
	topicbiz "thoughtflow/internal/modules/topic/biz"
	"thoughtflow/internal/pkg/ai"
	"thoughtflow/internal/pkg/appconfig"
	"thoughtflow/internal/pkg/composedraft"
	"thoughtflow/internal/pkg/contentlibrary"
	"thoughtflow/internal/pkg/documentflow"
	"thoughtflow/internal/pkg/documentprofile"
	"thoughtflow/internal/pkg/documentsetflow"
	"thoughtflow/internal/pkg/documentstore"
	"thoughtflow/internal/pkg/eventstream"
	"thoughtflow/internal/pkg/markdown"
	"thoughtflow/internal/pkg/models"
	"thoughtflow/internal/pkg/objectlocation"
	"thoughtflow/internal/pkg/observability"
	"thoughtflow/internal/pkg/scratchpad"
	"thoughtflow/internal/pkg/workspace"
	webassets "thoughtflow/web"
)

type Service struct {
	archiveMu        sync.Mutex
	archiveWG        sync.WaitGroup
	archiveClosing   bool
	archiveRunning   map[string]bool
	registry         engine.RouteRegistry
	captureService   *capturebiz.Service
	scratchpadSvc    *capturebiz.ScratchpadService
	refinerService   *refinerbiz.Service
	composeService   *composebiz.Service
	searchService    *searchbiz.Service
	topicService     *topicbiz.Service
	classifyProvider ai.ClassifyProvider
	scratchpad       scratchpadStore
	gitQueries       gitQueryReader
	jobs             jobQueryReader
	events           eventPublisher
	background       backgroundTaskAcceptor
	stream           *eventstream.Stream
	workspace        *models.Workspace
	config           appconfig.Config
	publicConfigMu   sync.RWMutex
	publicConfigSet  bool
	publicEnabled    bool
	publicBaseURL    string
	configManager    configuration.ConfigManager
	serverWatcher    configuration.ConfigChangeHandler
	shutdownCtx      context.Context
	shutdownCancel   context.CancelFunc
	documentProfiles *documentprofile.Registry
	documentSets     *documentsetflow.Service
	documents        *documentflow.Service
}

func (s *Service) SetDocumentProfiles(registry *documentprofile.Registry) {
	s.documentProfiles = registry
	s.configureDocuments()
	s.configureDocumentSets()
}

// SubscribePublicThoughtsConfig applies server-section change events from the
// framework config manager. Watching the section (rather than a dotted key)
// matches magicCommon's top-level global config event model.
func (s *Service) SubscribePublicThoughtsConfig(manager configuration.ConfigManager) error {
	if manager == nil {
		return nil
	}
	watcher := func(event configuration.ConfigChangeEvent) {
		s.applyPublicThoughtsConfig(event.NewValue)
	}
	if err := manager.Watch("server", watcher); err != nil {
		return err
	}
	if section, err := manager.Get("server"); err == nil {
		s.applyPublicThoughtsConfig(section)
	}

	s.publicConfigMu.Lock()
	previousManager, previousWatcher := s.configManager, s.serverWatcher
	s.configManager, s.serverWatcher = manager, watcher
	s.publicConfigMu.Unlock()
	if previousManager != nil && previousWatcher != nil {
		_ = previousManager.Unwatch("server", previousWatcher)
	}
	return nil
}

func (s *Service) applyPublicThoughtsConfig(section any) {
	values, _ := section.(map[string]any)
	enabled := false
	if value, ok := values["public_thoughts_enabled"]; ok {
		switch typed := value.(type) {
		case bool:
			enabled = typed
		case string:
			parsed, err := strconv.ParseBool(strings.TrimSpace(typed))
			enabled = err == nil && parsed
		}
	}
	baseURL := ""
	if value, ok := values["public_base_url"]; ok && value != nil {
		baseURL = strings.TrimRight(strings.TrimSpace(fmt.Sprint(value)), "/")
	}
	s.publicConfigMu.Lock()
	s.publicConfigSet = true
	s.publicEnabled = enabled
	s.publicBaseURL = baseURL
	s.publicConfigMu.Unlock()
}

func (s *Service) runtimeConfig() appconfig.Config {
	cfg := s.config
	s.publicConfigMu.RLock()
	if s.publicConfigSet {
		cfg.Server.PublicThoughtsEnabled = s.publicEnabled
		cfg.Server.PublicBaseURL = s.publicBaseURL
	}
	s.publicConfigMu.RUnlock()
	return cfg
}

type gitQueryReader interface {
	RecentCommits(ctx context.Context, relativePath string, resourceID string, limit int) []models.GitCommitRecord
	RuntimeStatus(ctx context.Context) models.GitRuntimeStatus
}

type jobQueryReader interface {
	Get(jobID string) (models.Job, error)
	List() ([]models.Job, error)
	RecentByResource(resourceID string, limit int) ([]models.Job, error)
	RuntimeStatus() models.BackgroundRuntimeStatus
}

// scratchpadStore is the slice of the scratchpad.Store API the HTTP
// handlers actually call. Tests can substitute a fake that records
// what was called without spinning up a real on-disk store.
type scratchpadStore interface {
	Update(string, func(*scratchpad.Scratchpad) error) (scratchpad.Scratchpad, error)
	Get(sessionID string) (scratchpad.Scratchpad, error)
	Save(sp scratchpad.Scratchpad) (scratchpad.Scratchpad, error)
	Delete(sessionID string) error
	List() []scratchpad.Summary
	MarkCommitted(sessionID, thoughtID string) (scratchpad.Scratchpad, error)
	Reset(sessionID string) (scratchpad.Scratchpad, error)
	LastActive() (scratchpad.Scratchpad, bool)
}

type eventPublisher interface {
	Post(event mcevent.Event)
}

type backgroundTaskAcceptor interface {
	AsyncFunction(function func()) error
}

func decodeJSONBody(req *http.Request, target any) error {
	decoder := json.NewDecoder(io.LimitReader(req.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	return nil
}

func New(registry engine.RouteRegistry, captureService *capturebiz.Service, scratchpadService *capturebiz.ScratchpadService, refinerService *refinerbiz.Service, composeService *composebiz.Service, searchService *searchbiz.Service, topicService *topicbiz.Service, scratchpadStore scratchpadStore, gitQueries gitQueryReader, jobs jobQueryReader, events eventPublisher, background backgroundTaskAcceptor, stream *eventstream.Stream, workspace *models.Workspace, cfg appconfig.Config) *Service {
	shutdownCtx, shutdownCancel := context.WithCancel(context.Background())
	svc := &Service{
		registry:         registry,
		captureService:   captureService,
		scratchpadSvc:    scratchpadService,
		refinerService:   refinerService,
		composeService:   composeService,
		searchService:    searchService,
		topicService:     topicService,
		classifyProvider: ai.NewClassifyProvider(cfg.LLM),
		scratchpad:       scratchpadStore,
		gitQueries:       gitQueries,
		jobs:             jobs,
		events:           events,
		background:       background,
		stream:           stream,
		workspace:        workspace,
		config:           cfg,
		shutdownCtx:      shutdownCtx,
		shutdownCancel:   shutdownCancel,
	}
	if scratchpadService != nil {
		scratchpadService.SetArchiveScheduler(svc.startCaptureArchive)
	}
	return svc
}

func (s *Service) Close() {
	s.archiveMu.Lock()
	s.archiveClosing = true
	s.archiveMu.Unlock()
	if s.shutdownCancel != nil {
		s.shutdownCancel()
	}
	s.archiveWG.Wait()
	if s.documentSets != nil {
		s.documentSets.Close()
	}
	if s.documents != nil {
		s.documents.Close()
	}
	s.publicConfigMu.Lock()
	manager, watcher := s.configManager, s.serverWatcher
	s.configManager, s.serverWatcher = nil, nil
	s.publicConfigMu.Unlock()
	if manager != nil && watcher != nil {
		_ = manager.Unwatch("server", watcher)
	}
	if s.shutdownCancel != nil {
		s.shutdownCancel()
	}
}

func (s *Service) RegisterRoutes() {
	s.registerDocumentRoutes()
	s.registerDocumentSetRoutes()
	s.registerTopicWorkspaceRoutes()
	s.replayWorkspaceOutbox()
	s.registry.AddHandler("/", engine.GET, s.handleWeb)
	s.registry.AddHandler("/index.html", engine.GET, s.handleWeb)
	s.registry.AddHandler("/styles.css", engine.GET, s.handleWeb)
	s.registry.AddHandler("/app.js", engine.GET, s.handleWeb)
	s.registry.AddHandler("/content-library.js", engine.GET, s.handleWeb)
	s.registry.AddHandler("/session-lock.js", engine.GET, s.handleWeb)
	s.registry.AddHandler("/i18n/index.js", engine.GET, s.handleWeb)
	s.registry.AddHandler("/i18n/zh-CN.js", engine.GET, s.handleWeb)
	s.registry.AddHandler("/i18n/en-US.js", engine.GET, s.handleWeb)
	s.registry.AddHandler("/vendor/markdown-it.min.js", engine.GET, s.handleWeb)
	s.registry.AddHandler("/vendor/markdown-it.LICENSE", engine.GET, s.handleWeb)
	s.registry.AddHandler("/assets/thoughtflow.png", engine.GET, s.handleWeb)
	s.registerContentLibraryRoutes()
	s.registry.AddHandler("/api/thoughts", engine.GET, s.handleListThoughts)
	s.registry.AddHandler("/api/thoughts", engine.POST, s.handleCreateThought)
	s.registry.AddHandler("/api/thoughts/import", engine.POST, s.handleImportThought)
	s.registry.AddHandler("/api/thoughts/:id/import-source", engine.GET, s.handleThoughtImportSource)
	s.registry.AddHandler("/api/thoughts/:id/markdown", engine.GET, s.handleThoughtMarkdown)
	s.registry.AddHandler("/api/thoughts/:id/retry-refine", engine.POST, s.handleRetryRefine)
	s.registry.AddHandler("/api/thoughts/:id/suggest", engine.GET, s.handleThoughtSuggest)
	s.registry.AddHandler("/api/thoughts/:id", engine.GET, s.handleGetThought)
	s.registry.AddHandler("/api/thoughts/:id", "PATCH", s.handlePatchThought)
	s.registry.AddHandler("/api/thoughts/:id", "DELETE", s.handleDeleteThought)
	s.registry.AddHandler("/api/thoughts/:id/reopen-session", engine.POST, s.handleReopenSession)
	// Register this route regardless of its current configuration. The handler
	// checks the latest runtime setting so public sharing can be enabled or
	// disabled through the file watcher's hot reload without restarting.
	s.registry.AddHandler("/p/thoughts/:id", engine.GET, s.handlePublicThought)
	s.registry.AddHandler("/api/capture/sessions", engine.POST, s.handleCreateSession)
	s.registry.AddHandler("/api/capture/sessions", engine.GET, s.handleListSessions)
	s.registry.AddHandler("/api/capture/sessions/active", engine.GET, s.handleGetActiveSession)
	s.registry.AddHandler("/api/capture/sessions/:id", engine.GET, s.handleGetSession)
	s.registry.AddHandler("/api/capture/sessions/:id", "DELETE", s.handleDeleteSession)
	s.registry.AddHandler("/api/capture/sessions/:id/messages", engine.POST, s.handleSessionMessage)
	s.registry.AddHandler("/api/capture/sessions/:id/context", engine.POST, s.handleSessionContext)
	s.registry.AddHandler("/api/capture/sessions/:id/intent", engine.POST, s.handleSessionIntent)
	s.registry.AddHandler("/api/capture/sessions/:id/strategy", engine.POST, s.handleSessionStrategy)
	s.registry.AddHandler("/api/capture/sessions/:id/profile", engine.POST, s.handleSessionProfile)
	s.registry.AddHandler("/api/capture/sessions/:id/archive/preview", engine.GET, s.handleArchivePreview)
	s.registry.AddHandler("/api/capture/sessions/:id/archive/preview", engine.POST, s.handleArchivePreview)
	s.registry.AddHandler("/api/capture/sessions/:id/parameters", "PATCH", s.handleCaptureParameters)
	s.registry.AddHandler("/api/capture/sessions/:id/archive/draft", engine.POST, s.handleCaptureDraft)
	s.registry.AddHandler("/api/capture/sessions/:id/archive", engine.POST, s.handleSessionArchive)
	s.registry.AddHandler("/api/search", engine.GET, s.handleSearch)
	s.registry.AddHandler("/api/compose/sources", engine.GET, s.handleGetComposeBasket)
	s.registry.AddHandler("/api/compose/sources", engine.PUT, s.handleSaveComposeBasket)
	s.registry.AddHandler("/api/compose/sources", "DELETE", s.handleClearComposeBasket)
	s.registry.AddHandler("/api/compose/drafts", engine.GET, s.handleListComposeDrafts)
	s.registry.AddHandler("/api/compose/drafts", engine.POST, s.handleCreateComposeDraft)
	s.registry.AddHandler("/api/compose/drafts/:id", engine.GET, s.handleGetComposeDraft)
	s.registry.AddHandler("/api/compose/drafts/:id", "DELETE", s.handleDeleteComposeDraft)
	s.registry.AddHandler("/api/compose/drafts/:id/save", engine.POST, s.handleSaveComposeDraft)
	s.registry.AddHandler("/api/document-profiles", engine.GET, s.handleListDocumentProfiles)
	s.registry.AddHandler("/api/document-profiles/validate", engine.POST, s.handleValidateDocumentProfile)
	s.registry.AddHandler("/api/document-profiles/reload", engine.POST, s.handleReloadDocumentProfiles)
	s.registry.AddHandler("/api/document-profiles/publish", engine.POST, s.handlePublishDocumentProfile)
	s.registry.AddHandler("/api/document-profiles/:id", engine.GET, s.handleGetDocumentProfile)
	s.registry.AddHandler("/api/topics", engine.GET, s.handleListTopics)
	s.registry.AddHandler("/api/topics", engine.POST, s.handleCreateTopic)
	s.registry.AddHandler("/api/topics/:id/refresh", engine.POST, s.handleRefreshTopic)
	s.registry.AddHandler("/api/topics/:id/weave-preview", engine.POST, s.handlePreviewWeave)
	s.registry.AddHandler("/api/topics/:id/weave-accept", engine.POST, s.handleAcceptWeave)
	s.registry.AddHandler("/api/topics/:id/weave-proposals/:proposal_id", engine.GET, s.handleGetWeaveProposal)
	s.registry.AddHandler("/api/topics/:id/weave-proposals", engine.GET, s.handleListWeaveProposals)
	s.registry.AddHandler("/api/topics/:id/candidates", engine.GET, s.handleListSessionCandidates)
	s.registry.AddHandler("/api/topics/:id", engine.GET, s.handleGetTopic)
	s.registry.AddHandler("/api/topics/:id", engine.PUT, s.handleUpdateTopic)
	s.registry.AddHandler("/api/jobs", engine.GET, s.handleListJobs)
	s.registry.AddHandler("/api/jobs/:id", engine.GET, s.handleGetJob)
	s.registry.AddHandler("/api/events", engine.GET, s.handleEvents)
	s.registry.AddHandler("/api/system/status", engine.GET, s.handleSystemStatus)
	s.registry.AddHandler("/api/system/privacy", engine.GET, s.handlePrivacyReport)
	s.registry.AddHandler("/api/system/metrics", engine.GET, s.handleSystemMetrics)
	s.registry.AddHandler("/api/system/reindex", engine.POST, s.handleReindex)
	s.registry.AddHandler("/metrics", engine.GET, s.handlePrometheusMetrics)
	s.registry.AddHandler("/health/live", engine.GET, s.handleLive)
	s.registry.AddHandler("/health/ready", engine.GET, s.handleReady)
	s.resumeCaptureArchives()
}

func (s *Service) handleWeb(ctx context.Context, res http.ResponseWriter, req *http.Request) {
	_ = ctx
	filePath := strings.TrimPrefix(path.Clean(req.URL.Path), "/")
	if filePath == "." || filePath == "" {
		filePath = "index.html"
	}
	if strings.Contains(filePath, "..") {
		http.NotFound(res, req)
		return
	}
	raw, err := webassets.Assets.ReadFile(filePath)
	if errors.Is(err, fs.ErrNotExist) {
		http.NotFound(res, req)
		return
	}
	if err != nil {
		writeError(res, req, http.StatusInternalServerError, "thoughtflow.ui.asset_failed", err.Error())
		return
	}
	switch path.Ext(filePath) {
	case ".css":
		res.Header().Set("Content-Type", "text/css; charset=utf-8")
		res.Header().Set("Cache-Control", "no-cache")
	case ".js":
		res.Header().Set("Content-Type", "application/javascript; charset=utf-8")
		res.Header().Set("Cache-Control", "no-cache")
	case ".LICENSE":
		res.Header().Set("Content-Type", "text/plain; charset=utf-8")
	case ".png":
		res.Header().Set("Content-Type", "image/png")
		res.Header().Set("Cache-Control", "public, max-age=3600")
	default:
		res.Header().Set("Content-Type", "text/html; charset=utf-8")
		res.Header().Set("Cache-Control", "no-cache")
	}
	res.WriteHeader(http.StatusOK)
	_, _ = res.Write(raw)
}

func (s *Service) handleCreateThought(ctx context.Context, res http.ResponseWriter, req *http.Request) {
	var cmd models.CaptureCommand
	if err := json.NewDecoder(req.Body).Decode(&cmd); err != nil {
		writeError(res, req, http.StatusBadRequest, "thoughtflow.capture.invalid_json", err.Error())
		return
	}
	resolved, classified := s.classifyCaptureCommand(ctx, cmd)
	if classified {
		cmd = resolved
	}
	result, err := s.captureService.Capture(ctx, cmd)
	if err != nil {
		writeError(res, req, http.StatusBadRequest, "thoughtflow.capture.invalid_request", err.Error())
		return
	}
	writeJSON(res, req, http.StatusAccepted, result)
}

func (s *Service) handleListThoughts(ctx context.Context, res http.ResponseWriter, req *http.Request) {
	if s.captureService == nil {
		writeJSON(res, req, http.StatusOK, []models.Thought{})
		return
	}
	thoughts, err := s.captureService.ListThoughts(ctx)
	if err != nil {
		writeError(res, req, http.StatusInternalServerError, "thoughtflow.capture.list_failed", err.Error())
		return
	}
	writeJSON(res, req, http.StatusOK, thoughts)
}

var classifyURLPattern = regexp.MustCompile(`(?i)\b((https?://|www\.)[^\s]+)`)

// classifyCaptureCommand fills in the Type field on a CaptureCommand when
// the caller left it empty. It runs the URL regex first (zero cost) and
// falls back to the configured ClassifyProvider. The boolean return value
// is true when the classifier actually ran — callers can use it to decide
// whether the resolved command is safe to forward.
//
// On any provider error or low-confidence response the helper degrades
// gracefully to text. We never let classification failures block a
// capture — the cost of a misclassified text is much lower than the cost
// of dropping the user's note.
func (s *Service) classifyCaptureCommand(ctx context.Context, cmd models.CaptureCommand) (models.CaptureCommand, bool) {
	if strings.TrimSpace(cmd.Type) != "" {
		return cmd, false
	}
	if strings.TrimSpace(cmd.Content) == "" {
		return cmd, false
	}
	if match := classifyURLPattern.FindStringIndex(cmd.Content); match != nil {
		url := strings.TrimRight(cmd.Content[match[0]:match[1]], ".,;:!?\"'")
		prefix := strings.TrimSpace(cmd.Content[:match[0]])
		suffix := strings.TrimSpace(cmd.Content[match[1]:])
		cmd.URL = url
		if prefix == "" && suffix == "" {
			cmd.Type = models.ThoughtTypeURL
			cmd.Content = ""
		} else {
			cmd.Type = models.ThoughtTypeURL
			cmd.Content = strings.TrimSpace(prefix + " " + suffix)
		}
		return cmd, true
	}
	if s.classifyProvider == nil {
		cmd.Type = models.ThoughtTypeText
		return cmd, true
	}
	result, err := s.classifyProvider.Classify(ctx, ai.ClassifyRequest{
		System:    ai.DefaultClassifySystem,
		User:      cmd.Content,
		MaxTokens: 64,
	})
	if err != nil {
		cmd.Type = models.ThoughtTypeText
		return cmd, true
	}
	var parsed struct {
		Type         string  `json:"type"`
		ExtractedURL string  `json:"extracted_url"`
		Confidence   float64 `json:"confidence"`
	}
	if err := json.Unmarshal([]byte(result.Raw), &parsed); err != nil {
		cmd.Type = models.ThoughtTypeText
		return cmd, true
	}
	if parsed.Confidence < 0.5 {
		cmd.Type = models.ThoughtTypeText
		return cmd, true
	}
	switch parsed.Type {
	case "url", "mixed":
		if strings.TrimSpace(parsed.ExtractedURL) == "" {
			cmd.Type = models.ThoughtTypeText
			return cmd, true
		}
		cmd.Type = models.ThoughtTypeURL
		cmd.URL = parsed.ExtractedURL
		if parsed.Type == "url" && strings.Contains(cmd.Content, parsed.ExtractedURL) {
			cmd.Content = strings.TrimSpace(strings.ReplaceAll(cmd.Content, parsed.ExtractedURL, ""))
		}
	default:
		cmd.Type = models.ThoughtTypeText
	}
	return cmd, true
}

// buildCaptureSuggestion asks the refiner for a quick title/tag
// suggestion. It is best-effort: any error degrades to a nil suggestion
// rather than failing the session start, because the user can still see
// the thought content even without an AI suggestion.
func (s *Service) buildCaptureSuggestion(ctx context.Context, thoughtID string) (models.ThoughtSuggestion, error) {
	if s.refinerService == nil {
		return models.ThoughtSuggestion{}, nil
	}
	return s.refinerService.Suggest(ctx, thoughtID)
}

func (s *Service) handleGetThought(ctx context.Context, res http.ResponseWriter, req *http.Request) {
	thoughtID := pathID(req.URL.Path, "/api/thoughts/")
	if thoughtID == "" {
		writeError(res, req, http.StatusBadRequest, "thoughtflow.capture.invalid_request", "thought id is required")
		return
	}
	snapshot, err := s.captureService.GetThought(ctx, thoughtID)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, os.ErrNotExist) || strings.Contains(err.Error(), "no such file") {
			status = http.StatusNotFound
		}
		writeError(res, req, status, "thoughtflow.capture.not_found", err.Error())
		return
	}
	if s.workspace != nil {
		if contexts, err := contentlibrary.New(s.workspace.RootPath).Contexts(ctx, []string{thoughtID}); err == nil {
			snapshot.ContentSet = contexts[thoughtID]
		}
	}
	snapshot.Jobs = recentJobsByResource(s.jobs, thoughtID, 20)
	if s.gitQueries != nil {
		snapshot.GitCommits = s.gitQueries.RecentCommits(ctx, snapshot.Thought.Path, thoughtID, 5)
	}
	writeJSON(res, req, http.StatusOK, snapshot)
}

// handlePublicThought serves the full Thought Markdown document (or a
// simple HTML view) for external consumers — web search tools, crawlers,
// RAG ingest pipelines, etc. Unlike GET /api/thoughts/{id} it returns the
// raw body without the API envelope so a bare HTTP GET yields readable
// content. Default format is text/markdown; pass ?format=html or Accept:
// text/html for a minimal HTML page, ?format=json for the same snapshot
// shape as the private API (still under /p so shareable URLs stay stable).
func (s *Service) handlePublicThought(ctx context.Context, res http.ResponseWriter, req *http.Request) {
	if !s.runtimeConfig().Server.PublicThoughtsEnabled {
		writeError(res, req, http.StatusNotFound, "thoughtflow.public.disabled", "public thought sharing is disabled")
		return
	}
	thoughtID := pathID(req.URL.Path, "/p/thoughts/")
	if thoughtID == "" || strings.Contains(thoughtID, "/") {
		writeError(res, req, http.StatusBadRequest, "thoughtflow.capture.invalid_request", "thought id is required")
		return
	}
	if s.captureService == nil {
		writeError(res, req, http.StatusServiceUnavailable, "thoughtflow.capture.unavailable", "capture service is not ready")
		return
	}
	snapshot, err := s.captureService.GetThought(ctx, thoughtID)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, os.ErrNotExist) || strings.Contains(err.Error(), "no such file") {
			status = http.StatusNotFound
		}
		writeError(res, req, status, "thoughtflow.capture.not_found", err.Error())
		return
	}
	if snapshot.Thought.CaptureDraft {
		writeError(res, req, 404, "thoughtflow.document.not_final", "capture draft is private")
		return
	}
	raw, err := markdown.ReadThoughtRaw(s.workspace.RootPath, thoughtID)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, os.ErrNotExist) {
			status = http.StatusNotFound
		}
		writeError(res, req, status, "thoughtflow.capture.not_found", err.Error())
		return
	}
	res.Header().Set("Vary", "Accept")
	format := resolvePublicThoughtFormat(req)
	if format == "" {
		writeError(res, req, http.StatusNotAcceptable, "thoughtflow.public.not_acceptable", "requested response format is not available")
		return
	}
	switch format {
	case "json":
		writeJSON(res, req, http.StatusOK, snapshot)
	case "html":
		writePublicThoughtHTML(res, snapshot, raw)
	default:
		writePublicThoughtMarkdown(res, raw)
	}
}

func resolvePublicThoughtFormat(req *http.Request) string {
	if req == nil {
		return "markdown"
	}
	switch strings.ToLower(strings.TrimSpace(req.URL.Query().Get("format"))) {
	case "html", "htm":
		return "html"
	case "json":
		return "json"
	case "md", "markdown", "text":
		return "markdown"
	}
	return publicThoughtFormatForAccept(req.Header.Get("Accept"))
}

func publicThoughtFormatForAccept(accept string) string {
	if strings.TrimSpace(accept) == "" {
		return "markdown"
	}
	bestFormat := "markdown"
	bestQuality := -1.0
	bestSpecificity := -1
	for _, item := range strings.Split(accept, ",") {
		mediaType, params, err := mime.ParseMediaType(strings.TrimSpace(item))
		if err != nil {
			continue
		}
		format := ""
		specificity := 2
		switch strings.ToLower(mediaType) {
		case "text/html":
			format = "html"
		case "application/json":
			format = "json"
		case "text/markdown", "text/plain", "*/*":
			format = "markdown"
			if mediaType == "*/*" {
				specificity = 0
			}
		default:
			continue
		}
		quality := 1.0
		if rawQuality, ok := params["q"]; ok {
			quality, err = strconv.ParseFloat(rawQuality, 64)
			if err != nil || quality < 0 || quality > 1 {
				continue
			}
		}
		if quality > 0 && (quality > bestQuality || (quality == bestQuality && specificity > bestSpecificity)) {
			bestFormat, bestQuality, bestSpecificity = format, quality, specificity
		}
	}
	if bestQuality < 0 {
		return ""
	}
	return bestFormat
}

func writePublicThoughtMarkdown(res http.ResponseWriter, body []byte) {
	res.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	res.Header().Set("Cache-Control", "private, max-age=30")
	res.Header().Set("X-Content-Type-Options", "nosniff")
	res.WriteHeader(http.StatusOK)
	_, _ = res.Write(body)
}

func writePublicThoughtHTML(res http.ResponseWriter, snapshot models.ThoughtSnapshot, bodyMD []byte) {
	title := firstNonEmpty(
		snapshot.Thought.DisplayTitle,
		snapshot.Thought.UserTitle,
		snapshot.Thought.ExtractedTitle,
		snapshot.Thought.ID,
	)
	// Keep HTML intentionally minimal and escaped: external tools that
	// request text/html still get a readable page without pulling in the
	// SPA or a Markdown renderer dependency on the server.
	var b strings.Builder
	b.WriteString("<!DOCTYPE html>\n<html lang=\"zh-CN\">\n<head>\n<meta charset=\"utf-8\">\n")
	b.WriteString("<meta name=\"viewport\" content=\"width=device-width, initial-scale=1\">\n")
	b.WriteString("<title>")
	b.WriteString(htmlEscape(title))
	b.WriteString("</title>\n</head>\n<body>\n<article>\n<header>\n<h1>")
	b.WriteString(htmlEscape(title))
	b.WriteString("</h1>\n")
	if summary := strings.TrimSpace(snapshot.Thought.Summary); summary != "" {
		b.WriteString("<p>")
		b.WriteString(htmlEscape(summary))
		b.WriteString("</p>\n")
	}
	b.WriteString("</header>\n<pre>")
	b.WriteString(htmlEscape(string(bodyMD)))
	b.WriteString("</pre>\n</article>\n</body>\n</html>\n")
	res.Header().Set("Content-Type", "text/html; charset=utf-8")
	res.Header().Set("Cache-Control", "private, max-age=30")
	res.Header().Set("X-Content-Type-Options", "nosniff")
	res.WriteHeader(http.StatusOK)
	_, _ = res.Write([]byte(b.String()))
}

func htmlEscape(value string) string {
	replacer := strings.NewReplacer(
		"&", "&amp;",
		"<", "&lt;",
		">", "&gt;",
		`"`, "&quot;",
		"'", "&#39;",
	)
	return replacer.Replace(value)
}

func (s *Service) handlePatchThought(ctx context.Context, res http.ResponseWriter, req *http.Request) {
	thoughtID := pathID(req.URL.Path, "/api/thoughts/")
	if thoughtID == "" || strings.Contains(thoughtID, "/") {
		writeError(res, req, http.StatusBadRequest, "thoughtflow.capture.invalid_request", "thought id is required")
		return
	}
	sessionID := strings.TrimSpace(req.Header.Get("X-Session-Id"))
	if sessionID == "" {
		writeError(res, req, http.StatusBadRequest, "thoughtflow.capture.session_required", "X-Session-Id header is required")
		return
	}
	rawBody, err := io.ReadAll(io.LimitReader(req.Body, 1<<20))
	if err != nil {
		writeError(res, req, http.StatusBadRequest, "thoughtflow.capture.invalid_request", err.Error())
		return
	}
	var patch models.ThoughtPatchRequest
	if len(rawBody) > 0 {
		if err := json.Unmarshal(rawBody, &patch); err != nil {
			writeError(res, req, http.StatusBadRequest, "thoughtflow.capture.invalid_patch", err.Error())
			return
		}
	}
	current, e := s.captureService.GetThought(ctx, thoughtID)
	if e == nil && current.Thought.Document != nil && (patch.Body != nil || patch.AINotes != nil || patch.AINotesAppend != nil || patch.Title != nil || patch.DocumentProfile != nil || patch.DocumentParameters != nil || patch.Links != nil) {
		generation, ok := documentGeneration(res, req)
		if !ok {
			return
		}
		patch.ExpectedDocumentGeneration = &generation
	}
	snapshot, err := s.captureService.PatchThought(ctx, thoughtID, sessionID, patch, rawBody)
	if err != nil {
		switch {
		case errors.Is(err, documentstore.ErrConflict):
			documentError(res, req, err)
		case errors.Is(err, capturebiz.ErrInvalidPatchField):
			writeError(res, req, http.StatusBadRequest, "thoughtflow.capture.invalid_patch", err.Error())
		case errors.Is(err, capturebiz.ErrLocked):
			writeError(res, req, http.StatusConflict, "thoughtflow.capture.locked", err.Error())
		case errors.Is(err, capturebiz.ErrRefining):
			writeError(res, req, http.StatusConflict, "thoughtflow.capture.refining", err.Error())
		case errors.Is(err, os.ErrNotExist) || strings.Contains(err.Error(), "no such file"):
			writeError(res, req, http.StatusNotFound, "thoughtflow.capture.not_found", err.Error())
		default:
			if strings.Contains(err.Error(), "must not be empty") {
				writeError(res, req, http.StatusBadRequest, "thoughtflow.capture.invalid_patch", err.Error())
				return
			}
			writeError(res, req, http.StatusInternalServerError, "thoughtflow.capture.patch_failed", err.Error())
		}
		return
	}
	snapshot.Jobs = recentJobsByResource(s.jobs, thoughtID, 20)
	if s.gitQueries != nil {
		snapshot.GitCommits = s.gitQueries.RecentCommits(ctx, snapshot.Thought.Path, thoughtID, 5)
	}
	writeJSON(res, req, http.StatusOK, snapshot)
}

func (s *Service) handleDeleteThought(ctx context.Context, res http.ResponseWriter, req *http.Request) {
	thoughtID := pathID(req.URL.Path, "/api/thoughts/")
	if thoughtID == "" || strings.Contains(thoughtID, "/") {
		writeError(res, req, http.StatusBadRequest, "thoughtflow.capture.invalid_request", "thought id is required")
		return
	}
	sessionID := strings.TrimSpace(req.Header.Get("X-Session-Id"))
	if sessionID == "" {
		writeError(res, req, http.StatusBadRequest, "thoughtflow.capture.session_required", "X-Session-Id header is required")
		return
	}
	if err := s.captureService.DeleteThought(ctx, thoughtID, sessionID); err != nil {
		switch {
		case errors.Is(err, capturebiz.ErrLocked):
			writeError(res, req, http.StatusConflict, "thoughtflow.capture.locked", err.Error())
		case errors.Is(err, capturebiz.ErrRefining):
			writeError(res, req, http.StatusConflict, "thoughtflow.capture.refining", err.Error())
		case errors.Is(err, os.ErrNotExist) || strings.Contains(err.Error(), "no such file"):
			writeError(res, req, http.StatusNotFound, "thoughtflow.capture.not_found", err.Error())
		default:
			writeError(res, req, http.StatusInternalServerError, "thoughtflow.capture.delete_failed", err.Error())
		}
		return
	}
	writeJSON(res, req, http.StatusOK, map[string]any{"thought_id": thoughtID, "deleted": true})
}

func (s *Service) handleRetryRefine(ctx context.Context, res http.ResponseWriter, req *http.Request) {
	_ = ctx
	thoughtID := strings.TrimSuffix(pathID(req.URL.Path, "/api/thoughts/"), "/retry-refine")
	if thoughtID == "" {
		writeError(res, req, http.StatusBadRequest, "thoughtflow.refiner.invalid_request", "thought id is required")
		return
	}
	job, err := s.refinerService.RetryRefineAsync(thoughtID)
	if err != nil {
		writeError(res, req, http.StatusBadRequest, "thoughtflow.refiner.invalid_request", err.Error())
		return
	}
	writeJSON(res, req, http.StatusAccepted, job)
}

func (s *Service) handleThoughtSuggest(ctx context.Context, res http.ResponseWriter, req *http.Request) {
	if s.refinerService == nil {
		writeError(res, req, http.StatusServiceUnavailable, "thoughtflow.refiner.unavailable", "refiner service is not ready")
		return
	}
	thoughtID := strings.TrimSuffix(pathID(req.URL.Path, "/api/thoughts/"), "/suggest")
	if thoughtID == "" || strings.Contains(thoughtID, "/") {
		writeError(res, req, http.StatusBadRequest, "thoughtflow.refiner.invalid_request", "thought id is required")
		return
	}
	suggestion, err := s.refinerService.Suggest(ctx, thoughtID)
	if err != nil {
		if strings.Contains(err.Error(), "no such file") {
			writeError(res, req, http.StatusNotFound, "thoughtflow.capture.not_found", err.Error())
			return
		}
		writeError(res, req, http.StatusInternalServerError, "thoughtflow.refiner.suggest_failed", err.Error())
		return
	}
	writeJSON(res, req, http.StatusOK, suggestion)
}

func recentJobsByResource(store jobQueryReader, resourceID string, limit int) []models.Job {
	if store == nil || strings.TrimSpace(resourceID) == "" {
		return nil
	}
	jobs, err := store.RecentByResource(resourceID, limit)
	if err != nil {
		return nil
	}
	return jobs
}

func (s *Service) handleSearch(ctx context.Context, res http.ResponseWriter, req *http.Request) {
	observability.IncrementSearchQuery()
	if s.searchService == nil {
		writeError(res, req, http.StatusServiceUnavailable, "thoughtflow.search.unavailable", "search service is not ready")
		return
	}
	query := req.URL.Query()
	limit := intQuery(firstNonEmpty(query.Get("limit"), query.Get("page_size")), 20)
	if limit <= 0 {
		limit = 20
	}
	requestedMode := normalizeSearchMode(query.Get("mode"))
	effectiveMode := requestedMode
	searchQuery := models.SearchQuery{
		Query:             query.Get("q"),
		Mode:              requestedMode,
		Scope:             strings.TrimSpace(query.Get("scope")),
		TopicID:           strings.TrimSpace(query.Get("topic_id")),
		Tags:              splitCSV(query.Get("tags")),
		Page:              intQuery(query.Get("page"), 1),
		PageSize:          limit,
		Limit:             limit,
		IncludeCandidates: boolQuery(query.Get("include_candidates")),
	}
	if searchQuery.Scope == "" {
		searchQuery.Scope = "global"
	}
	if (searchQuery.Scope != "global" && searchQuery.Scope != "topic") || (searchQuery.Scope == "topic" && searchQuery.TopicID == "") {
		writeError(res, req, 400, "invalid_scope", "topic scope requires topic_id")
		return
	}
	if s.workspace != nil {
		var release func()
		ctx, release = objectlocation.For(s.workspace.RootPath).NamespaceRead(ctx)
		defer release()
	}
	if (requestedMode == "semantic" || requestedMode == "hybrid") && strings.TrimSpace(searchQuery.Query) != "" {
		if status := s.searchService.RuntimeStatus(ctx); status.Vector.VectorRows == 0 {
			searchQuery.Mode = "keyword"
			effectiveMode = "keyword"
		}
	}
	result, err := s.searchService.Search(ctx, searchQuery)
	if err != nil && (searchQuery.Mode == "semantic" || searchQuery.Mode == "hybrid") {
		searchQuery.Mode = "keyword"
		effectiveMode = "keyword"
		result, err = s.searchService.Search(ctx, searchQuery)
	}
	if err != nil {
		writeError(res, req, http.StatusInternalServerError, "thoughtflow.search.query_failed", err.Error())
		return
	}
	if (effectiveMode == "hybrid" || effectiveMode == "semantic") && strings.TrimSpace(searchQuery.Query) != "" && !result.SemanticActive {
		effectiveMode = "keyword"
	}
	view := s.buildSearchResultView(ctx, searchQuery, result)
	view.Mode = requestedMode
	view.EffectiveMode = effectiveMode
	writeJSON(res, req, http.StatusOK, view)
}

func normalizeSearchMode(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "hybrid":
		return "hybrid"
	case "semantic":
		return "semantic"
	default:
		return "keyword"
	}
}

// buildSearchResultView narrows the internal SearchResponse down to
// the Web-facing SearchResultView: the per-result summaries drop all
// ranking/debug score fields, and the candidates array is only filled
// when SearchQuery.IncludeCandidates is set. PathHint is normalized to
// a repo-relative form so the Web never sees a host-local filesystem
// path; an empty workspace falls back to the path the search store
// reported.
func (s *Service) buildSearchResultView(ctx context.Context, query models.SearchQuery, response models.SearchResponse) models.SearchResultView {
	summaries := make([]models.SearchResultSummary, 0, len(response.Items))
	for _, item := range response.Items {
		sourceID := firstNonEmpty(item.ThoughtID, item.Path)
		source := models.ComposeSourceTypeThought
		actions := searchResultActions(item.ThoughtID, item.Path)
		if item.SnapshotID != "" {
			source, sourceID, actions = models.ComposeSourceTypeSearchResult, item.SnapshotID, []string{}
		}
		summaries = append(summaries, models.SearchResultSummary{
			IndexedRevisionID: item.IndexedRevisionID, VersionKind: item.VersionKind, ThoughtID: item.ThoughtID, SnapshotID: item.SnapshotID, EntryID: item.EntryID,
			Title:    item.Title,
			Snippet:  item.Snippet,
			Tags:     item.Tags,
			Topics:   item.Topics,
			Source:   source,
			SourceID: sourceID,
			PathHint: s.normalizeRelativePath(item.Path),
			Actions:  actions,
		})
	}
	if s.workspace != nil {
		ids := make([]string, 0, len(summaries))
		for _, item := range summaries {
			if item.ThoughtID != "" {
				ids = append(ids, item.ThoughtID)
			}
		}
		if contexts, err := contentlibrary.New(s.workspace.RootPath).Contexts(ctx, ids); err == nil {
			for i := range summaries {
				summaries[i].ContentSet = contexts[summaries[i].ThoughtID]
			}
		}
	}
	view := models.SearchResultView{
		Results:  summaries,
		Page:     response.Page,
		PageSize: response.PageSize,
		Total:    response.Total,
	}
	if query.IncludeCandidates && s.topicService != nil {
		view.Candidates = s.topicService.SearchCandidatesScoped(ctx, query.Query, query.Tags, query.TopicID, query.Scope, 5)
	}
	return view
}

func searchResultActions(thoughtID string, path string) []string {
	actions := []string{}
	if strings.TrimSpace(thoughtID) != "" {
		actions = append(actions, "preview", "open_note", "add_to_compose")
	}
	actions = append(actions, "topic_impact")
	// copy_path is retained as the action id for UI stability; the Web
	// now copies the public content URL (/p/thoughts/{id}) when a thought
	// id is known, falling back to the workspace-relative path only when
	// no id is available.
	if strings.TrimSpace(thoughtID) != "" || strings.TrimSpace(path) != "" {
		actions = append(actions, "copy_path")
	}
	return actions
}

// normalizeRelativePath converts a search-result path into a
// repo-relative form: absolute paths are stripped of the workspace
// root prefix, and backslashes are normalized to forward slashes so
// the Web can use the string as a stable key. An empty workspace
// or unrelated absolute path falls back to the input verbatim.
func (s *Service) normalizeRelativePath(path string) string {
	cleaned := filepath.ToSlash(strings.TrimSpace(path))
	if cleaned == "" {
		return ""
	}
	if s.workspace == nil || strings.TrimSpace(s.workspace.RootPath) == "" {
		return strings.TrimPrefix(cleaned, "/")
	}
	root := filepath.ToSlash(s.workspace.RootPath) + "/"
	if strings.HasPrefix(cleaned, root) {
		return strings.TrimPrefix(cleaned, root)
	}
	return strings.TrimPrefix(cleaned, "/")
}

func (s *Service) handleCreateComposeDraft(ctx context.Context, res http.ResponseWriter, req *http.Request) {
	if s.composeService == nil {
		writeError(res, req, http.StatusInternalServerError, "thoughtflow.compose.unavailable", "compose service is not ready")
		return
	}
	var request models.ComposeRequest
	if err := json.NewDecoder(req.Body).Decode(&request); err != nil {
		writeError(res, req, http.StatusBadRequest, "thoughtflow.compose.invalid_json", err.Error())
		return
	}
	if len(request.Sources) == 0 {
		writeError(res, req, http.StatusBadRequest, "thoughtflow.compose.invalid_request", "sources is required")
		return
	}
	// Generation runs in the background; the response is the queued job
	// (resource_id = draft id). Clients poll list/get or listen for
	// compose.draft_created / job.updated rather than blocking on the LLM.
	job, err := s.composeService.CreateDraftAsync(ctx, request)
	if err != nil {
		writeError(res, req, http.StatusBadGateway, "thoughtflow.compose.generate_failed", err.Error())
		return
	}
	writeJSON(res, req, http.StatusAccepted, job)
}

func (s *Service) handleListComposeDrafts(ctx context.Context, res http.ResponseWriter, req *http.Request) {
	if s.composeService == nil {
		writeError(res, req, http.StatusInternalServerError, "thoughtflow.compose.unavailable", "compose service is not ready")
		return
	}
	drafts, err := s.composeService.ListDrafts(ctx)
	if err != nil {
		writeError(res, req, http.StatusInternalServerError, "thoughtflow.compose.list_failed", err.Error())
		return
	}
	writeJSON(res, req, http.StatusOK, drafts)
}

func (s *Service) handleGetComposeBasket(ctx context.Context, res http.ResponseWriter, req *http.Request) {
	if s.composeService == nil {
		writeError(res, req, http.StatusInternalServerError, "thoughtflow.compose.unavailable", "compose service is not ready")
		return
	}
	basket, err := s.composeService.GetBasket(ctx)
	if err != nil {
		writeError(res, req, http.StatusInternalServerError, "thoughtflow.compose.sources_failed", err.Error())
		return
	}
	writeJSON(res, req, http.StatusOK, basket)
}

// basketWriteVersion requires a snapshot version for external replacement or
// clear requests. Background consumption uses an atomic delta in the store.
func basketWriteVersion(res http.ResponseWriter, req *http.Request) (uint64, bool) {
	raw := strings.TrimSpace(req.Header.Get("If-Match"))
	if raw == "" {
		writeError(res, req, http.StatusPreconditionRequired, "thoughtflow.compose.version_required", "reload compose sources and send their version in If-Match")
		return 0, false
	}
	version, err := strconv.ParseUint(strings.Trim(raw, "\""), 10, 64)
	if err != nil {
		writeError(res, req, http.StatusBadRequest, "thoughtflow.compose.invalid_version", "invalid compose basket version")
		return 0, false
	}
	return version, true
}

func (s *Service) handleSaveComposeBasket(ctx context.Context, res http.ResponseWriter, req *http.Request) {
	if s.composeService == nil {
		writeError(res, req, http.StatusInternalServerError, "thoughtflow.compose.unavailable", "compose service is not ready")
		return
	}
	var request struct {
		Sources []models.ComposeSource `json:"sources"`
	}
	if err := json.NewDecoder(req.Body).Decode(&request); err != nil {
		writeError(res, req, http.StatusBadRequest, "thoughtflow.compose.invalid_json", err.Error())
		return
	}
	version, ok := basketWriteVersion(res, req)
	if !ok {
		return
	}
	basket, err := s.composeService.SaveBasket(ctx, request.Sources, version)
	if err != nil {
		if errors.Is(err, composedraft.ErrBasketConflict) {
			writeError(res, req, http.StatusConflict, "thoughtflow.compose.sources_conflict", err.Error())
			return
		}
		writeError(res, req, http.StatusInternalServerError, "thoughtflow.compose.sources_failed", err.Error())
		return
	}
	writeJSON(res, req, http.StatusOK, basket)
}

func (s *Service) handleClearComposeBasket(ctx context.Context, res http.ResponseWriter, req *http.Request) {
	if s.composeService == nil {
		writeError(res, req, http.StatusInternalServerError, "thoughtflow.compose.unavailable", "compose service is not ready")
		return
	}
	version, ok := basketWriteVersion(res, req)
	if !ok {
		return
	}
	basket, err := s.composeService.ClearBasket(ctx, version)
	if err != nil {
		if errors.Is(err, composedraft.ErrBasketConflict) {
			writeError(res, req, http.StatusConflict, "thoughtflow.compose.sources_conflict", err.Error())
			return
		}
		writeError(res, req, http.StatusInternalServerError, "thoughtflow.compose.sources_failed", err.Error())
		return
	}
	writeJSON(res, req, http.StatusOK, basket)
}

func (s *Service) handleGetComposeDraft(ctx context.Context, res http.ResponseWriter, req *http.Request) {
	if s.composeService == nil {
		writeError(res, req, http.StatusInternalServerError, "thoughtflow.compose.unavailable", "compose service is not ready")
		return
	}
	draftID := pathID(req.URL.Path, "/api/compose/drafts/")
	if draftID == "" {
		writeError(res, req, http.StatusBadRequest, "thoughtflow.compose.invalid_request", "draft id is required")
		return
	}
	draft, err := s.composeService.GetDraft(ctx, draftID)
	if err != nil {
		writeError(res, req, http.StatusNotFound, "thoughtflow.compose.draft_not_found", err.Error())
		return
	}
	writeJSON(res, req, http.StatusOK, draft)
}

func (s *Service) handleDeleteComposeDraft(ctx context.Context, res http.ResponseWriter, req *http.Request) {
	if s.composeService == nil {
		writeError(res, req, http.StatusInternalServerError, "thoughtflow.compose.unavailable", "compose service is not ready")
		return
	}
	draftID := pathID(req.URL.Path, "/api/compose/drafts/")
	draftID = strings.SplitN(draftID, "/", 2)[0]
	if draftID == "" {
		writeError(res, req, http.StatusBadRequest, "thoughtflow.compose.invalid_request", "draft id is required")
		return
	}
	if err := s.composeService.DeleteDraft(ctx, draftID); err != nil {
		writeError(res, req, http.StatusInternalServerError, "thoughtflow.compose.delete_failed", err.Error())
		return
	}
	writeJSON(res, req, http.StatusOK, map[string]any{"draft_id": draftID, "deleted": true})
}

func (s *Service) handleSaveComposeDraft(ctx context.Context, res http.ResponseWriter, req *http.Request) {
	if s.composeService == nil {
		writeError(res, req, http.StatusInternalServerError, "thoughtflow.compose.unavailable", "compose service is not ready")
		return
	}
	draftID := pathID(req.URL.Path, "/api/compose/drafts/")
	draftID = strings.SplitN(draftID, "/", 2)[0]
	if draftID == "" {
		writeError(res, req, http.StatusBadRequest, "thoughtflow.compose.invalid_request", "draft id is required")
		return
	}
	// The draft id from the path is the canonical id; any draft_id
	// in the body is ignored so a stale client cannot route a save
	// to a different draft than the URL names.
	var request models.ComposeSaveRequest
	if req.ContentLength > 0 {
		if err := json.NewDecoder(req.Body).Decode(&request); err != nil {
			writeError(res, req, http.StatusBadRequest, "thoughtflow.compose.invalid_json", err.Error())
			return
		}
	}
	result, err := s.composeService.SaveDraft(ctx, draftID, request)
	if err != nil {
		writeError(res, req, http.StatusBadRequest, "thoughtflow.compose.save_failed", err.Error())
		return
	}
	writeJSON(res, req, http.StatusAccepted, result)
}

func (s *Service) handleListDocumentProfiles(ctx context.Context, res http.ResponseWriter, req *http.Request) {
	_ = ctx
	if s.documentProfiles == nil {
		writeError(res, req, http.StatusServiceUnavailable, "thoughtflow.profile.unavailable", "document profile registry is not ready")
		return
	}
	writeJSON(res, req, http.StatusOK, map[string]any{
		"profiles": s.documentProfiles.ListProfiles(),
		"issues":   s.documentProfiles.Issues(),
	})
}

func (s *Service) handleGetDocumentProfile(ctx context.Context, res http.ResponseWriter, req *http.Request) {
	_ = ctx
	if s.documentProfiles == nil {
		writeError(res, req, http.StatusServiceUnavailable, "thoughtflow.profile.unavailable", "document profile registry is not ready")
		return
	}
	id := strings.TrimSpace(pathID(req.URL.Path, "/api/document-profiles/"))
	version, _ := strconv.Atoi(req.URL.Query().Get("version"))
	var profile documentprofile.DocumentProfile
	var err error
	if version > 0 {
		profile, err = s.documentProfiles.Resolve(models.DocumentProfileRef{ProfileID: id, Version: version})
	} else {
		profile, err = s.documentProfiles.ResolveLatest(id)
	}
	if err != nil {
		writeError(res, req, http.StatusNotFound, "thoughtflow.profile.not_found", err.Error())
		return
	}
	writeJSON(res, req, http.StatusOK, profile)
}

func (s *Service) handleValidateDocumentProfile(ctx context.Context, res http.ResponseWriter, req *http.Request) {
	_ = ctx
	if s.documentProfiles == nil {
		writeError(res, req, http.StatusServiceUnavailable, "thoughtflow.profile.unavailable", "document profile registry is not ready")
		return
	}
	var body struct {
		Content string `json:"content"`
	}
	if err := decodeJSONBody(req, &body); err != nil {
		writeError(res, req, http.StatusBadRequest, "thoughtflow.profile.invalid", err.Error())
		return
	}
	result := s.documentProfiles.ValidateFormat([]byte(body.Content))
	status := http.StatusOK
	if !result.Valid {
		status = http.StatusUnprocessableEntity
	}
	writeJSON(res, req, status, result)
}

func (s *Service) handleReloadDocumentProfiles(ctx context.Context, res http.ResponseWriter, req *http.Request) {
	_ = ctx
	if s.documentProfiles == nil {
		writeError(res, req, http.StatusServiceUnavailable, "thoughtflow.profile.unavailable", "document profile registry is not ready")
		return
	}
	writeJSON(res, req, http.StatusOK, s.documentProfiles.Reload())
}

func (s *Service) handlePublishDocumentProfile(ctx context.Context, res http.ResponseWriter, req *http.Request) {
	_ = ctx
	if s.documentProfiles == nil {
		writeError(res, req, http.StatusServiceUnavailable, "thoughtflow.profile.unavailable", "document profile registry is not ready")
		return
	}
	var body struct {
		Content string `json:"content"`
	}
	if err := decodeJSONBody(req, &body); err != nil {
		writeError(res, req, http.StatusBadRequest, "thoughtflow.profile.invalid", err.Error())
		return
	}
	profile, err := s.documentProfiles.Publish([]byte(body.Content))
	if err != nil {
		status := http.StatusUnprocessableEntity
		code := "thoughtflow.profile.invalid"
		if errors.Is(err, documentprofile.ErrProfileConflict) {
			status = http.StatusConflict
			code = "thoughtflow.profile.conflict"
		}
		writeError(res, req, status, code, err.Error())
		return
	}
	writeJSON(res, req, http.StatusCreated, profile)
}

func (s *Service) handleListTopics(ctx context.Context, res http.ResponseWriter, req *http.Request) {
	topics, err := s.topicService.ListTopics(ctx)
	if err != nil {
		writeError(res, req, http.StatusInternalServerError, "thoughtflow.topic.list_failed", err.Error())
		return
	}
	includeManagedSets := req != nil && req.URL.Query().Get("include_managed_sets") == "1"
	if !includeManagedSets && s.workspace != nil {
		library := contentlibrary.New(s.workspace.RootPath)
		filtered := make([]models.Topic, 0, len(topics))
		for _, topic := range topics {
			if library.IsManagedSetHost(topic) {
				continue
			}
			filtered = append(filtered, topic)
		}
		topics = filtered
	}
	writeJSON(res, req, http.StatusOK, s.topicDisplay(ctx, topics))
}

func (s *Service) handleCreateTopic(ctx context.Context, res http.ResponseWriter, req *http.Request) {
	var request models.TopicCreateRequest
	if err := json.NewDecoder(req.Body).Decode(&request); err != nil {
		writeError(res, req, http.StatusBadRequest, "thoughtflow.topic.invalid_json", err.Error())
		return
	}
	request.ManagedDocumentSet = false
	topic, err := s.topicService.CreateTopic(ctx, request)
	if err != nil {
		if errors.Is(err, objectlocation.ErrOperationConflict) || errors.Is(err, objectlocation.ErrConflict) {
			workspaceError(res, req, err)
		} else {
			writeError(res, req, http.StatusBadRequest, "thoughtflow.topic.invalid_request", err.Error())
		}
		return
	}
	writeJSON(res, req, http.StatusCreated, topic)
}

func (s *Service) handleGetTopic(ctx context.Context, res http.ResponseWriter, req *http.Request) {
	topicID := pathID(req.URL.Path, "/api/topics/")
	if topicID == "" {
		writeError(res, req, http.StatusBadRequest, "thoughtflow.topic.invalid_request", "topic id is required")
		return
	}
	detail, err := s.topicService.GetTopic(ctx, topicID)
	if err != nil {
		writeError(res, req, http.StatusNotFound, "thoughtflow.topic.not_found", err.Error())
		return
	}
	detail.Activities = topicActivities(s.stream, topicID, 20)
	writeJSON(res, req, http.StatusOK, s.topicDisplay(ctx, detail))
}

func topicActivities(stream *eventstream.Stream, topicID string, limit int) []models.DomainEvent {
	if stream == nil || strings.TrimSpace(topicID) == "" {
		return nil
	}
	history := stream.History()
	activities := []models.DomainEvent{}
	for idx := len(history) - 1; idx >= 0; idx-- {
		item := history[idx]
		if !isTopicActivity(item, topicID) {
			continue
		}
		activities = append(activities, item)
		if limit > 0 && len(activities) >= limit {
			break
		}
	}
	for left, right := 0, len(activities)-1; left < right; left, right = left+1, right-1 {
		activities[left], activities[right] = activities[right], activities[left]
	}
	return activities
}

func isTopicActivity(event models.DomainEvent, topicID string) bool {
	if event.ResourceType == models.ResourceTypeTopic && event.ResourceID == topicID {
		return true
	}
	if strings.HasPrefix(event.EventType, "topic.") && payloadReferencesTopic(event.Payload, topicID) {
		return true
	}
	return false
}

func payloadReferencesTopic(payload any, topicID string) bool {
	switch value := payload.(type) {
	case models.Topic:
		return value.ID == topicID
	case *models.Topic:
		return value != nil && value.ID == topicID
	case models.TopicMembership:
		return value.TopicID == topicID
	case *models.TopicMembership:
		return value != nil && value.TopicID == topicID
	case []models.TopicMembership:
		for _, membership := range value {
			if membership.TopicID == topicID {
				return true
			}
		}
	case []*models.TopicMembership:
		for _, membership := range value {
			if membership != nil && membership.TopicID == topicID {
				return true
			}
		}
	case map[string]any:
		if topicValue, ok := value["topic"]; ok && payloadReferencesTopic(topicValue, topicID) {
			return true
		}
		if topicIDValue, ok := value["topic_id"].(string); ok && topicIDValue == topicID {
			return true
		}
	}
	return false
}

func (s *Service) handleUpdateTopic(ctx context.Context, res http.ResponseWriter, req *http.Request) {
	topicID := pathID(req.URL.Path, "/api/topics/")
	if topicID == "" {
		writeError(res, req, http.StatusBadRequest, "thoughtflow.topic.invalid_request", "topic id is required")
		return
	}
	var request models.TopicUpdateRequest
	if err := json.NewDecoder(req.Body).Decode(&request); err != nil {
		writeError(res, req, http.StatusBadRequest, "thoughtflow.topic.invalid_json", err.Error())
		return
	}
	topic, err := s.topicService.UpdateTopic(ctx, topicID, request)
	if err != nil {
		writeError(res, req, http.StatusBadRequest, "thoughtflow.topic.update_failed", err.Error())
		return
	}
	writeJSON(res, req, http.StatusOK, topic)
}

func (s *Service) handleRefreshTopic(ctx context.Context, res http.ResponseWriter, req *http.Request) {
	_ = ctx
	topicID := strings.TrimSuffix(pathID(req.URL.Path, "/api/topics/"), "/refresh")
	if topicID == "" {
		writeError(res, req, http.StatusBadRequest, "thoughtflow.topic.invalid_request", "topic id is required")
		return
	}
	job, err := s.topicService.RefreshTopic(req.Context(), topicID)
	if err != nil {
		writeError(res, req, http.StatusBadRequest, "thoughtflow.topic.refresh_failed", err.Error())
		return
	}
	writeJSON(res, req, http.StatusAccepted, job)
}

func (s *Service) handlePreviewWeave(ctx context.Context, res http.ResponseWriter, req *http.Request) {
	topicID := strings.TrimSuffix(pathID(req.URL.Path, "/api/topics/"), "/weave-preview")
	if topicID == "" {
		writeError(res, req, http.StatusBadRequest, "thoughtflow.topic.invalid_request", "topic id is required")
		return
	}
	var request models.TopicWeavePreviewRequest
	if err := json.NewDecoder(req.Body).Decode(&request); err != nil {
		writeError(res, req, http.StatusBadRequest, "thoughtflow.topic.invalid_json", err.Error())
		return
	}
	proposal, err := s.topicService.PreviewWeave(ctx, topicID, request.ThoughtID)
	if err != nil {
		writeError(res, req, http.StatusBadRequest, "thoughtflow.topic.weave_preview_failed", err.Error())
		return
	}
	writeJSON(res, req, http.StatusOK, proposal)
}

func (s *Service) handleAcceptWeave(ctx context.Context, res http.ResponseWriter, req *http.Request) {
	topicID := strings.TrimSuffix(pathID(req.URL.Path, "/api/topics/"), "/weave-accept")
	if topicID == "" {
		writeError(res, req, http.StatusBadRequest, "thoughtflow.topic.invalid_request", "topic id is required")
		return
	}
	var request models.TopicWeaveAcceptRequest
	if err := json.NewDecoder(req.Body).Decode(&request); err != nil {
		writeError(res, req, http.StatusBadRequest, "thoughtflow.topic.invalid_json", err.Error())
		return
	}
	detail, err := s.topicService.AcceptWeave(ctx, topicID, request)
	if err != nil {
		writeError(res, req, http.StatusBadRequest, "thoughtflow.topic.weave_accept_failed", err.Error())
		return
	}
	writeJSON(res, req, http.StatusOK, detail)
}

func (s *Service) handleListWeaveProposals(ctx context.Context, res http.ResponseWriter, req *http.Request) {
	topicID := strings.TrimSuffix(pathID(req.URL.Path, "/api/topics/"), "/weave-proposals")
	if topicID == "" {
		writeError(res, req, http.StatusBadRequest, "thoughtflow.topic.invalid_request", "topic id is required")
		return
	}
	proposals, err := s.topicService.ListWeaveProposals(ctx, topicID)
	if err != nil {
		writeError(res, req, http.StatusBadRequest, "thoughtflow.topic.weave_proposals_failed", err.Error())
		return
	}
	writeJSON(res, req, http.StatusOK, proposals)
}

func (s *Service) handleGetWeaveProposal(ctx context.Context, res http.ResponseWriter, req *http.Request) {
	topicID, proposalID := topicWeaveProposalPath(req.URL.Path)
	if topicID == "" || proposalID == "" {
		writeError(res, req, http.StatusBadRequest, "thoughtflow.topic.invalid_request", "topic id and proposal id are required")
		return
	}
	proposal, err := s.topicService.GetWeaveProposal(ctx, topicID, proposalID)
	if err != nil {
		writeError(res, req, http.StatusNotFound, "thoughtflow.topic.weave_proposal_not_found", err.Error())
		return
	}
	writeJSON(res, req, http.StatusOK, proposal)
}

func (s *Service) handleListSessionCandidates(ctx context.Context, res http.ResponseWriter, req *http.Request) {
	topicID := strings.TrimSuffix(pathID(req.URL.Path, "/api/topics/"), "/candidates")
	if topicID == "" {
		writeError(res, req, http.StatusBadRequest, "thoughtflow.topic.invalid_request", "topic id is required")
		return
	}
	candidates, err := s.topicService.ListCandidates(ctx, topicID)
	if err != nil {
		writeError(res, req, http.StatusBadRequest, "thoughtflow.topic.list_candidates_failed", err.Error())
		return
	}
	writeJSON(res, req, http.StatusOK, candidates)
}

func (s *Service) handleGetJob(ctx context.Context, res http.ResponseWriter, req *http.Request) {
	_ = ctx
	jobID := pathID(req.URL.Path, "/api/jobs/")
	if jobID == "" {
		writeError(res, req, http.StatusBadRequest, "thoughtflow.system.invalid_request", "job id is required")
		return
	}
	job, err := s.jobs.Get(jobID)
	if err != nil {
		writeError(res, req, http.StatusNotFound, "thoughtflow.system.job_not_found", err.Error())
		return
	}
	writeJSON(res, req, http.StatusOK, job)
}

// handleListJobs powers the diagnostic "runtime" cards in the web UI
// (Notes page status panel, system metrics rollup). The frontend
// calls /api/jobs?limit=8 and expects the data field to be a JSON
// array of Job records, most-recent-first. Optional query filters:
//   - type=refine|expand|index|git_commit|... narrows by job type
//   - status=queued|running|succeeded|failed|... narrows by status
//   - resource_id=<thought-id> restricts to one thought's jobs
//   - limit=N keeps only the most recent N (after filtering)
//
// The store's List() orders ASC by created_at; the runtime card
// wants the latest job first, so we sort DESC after filtering. We
// copy the slice before mutating it so the in-memory job order in
// the store stays untouched.
func (s *Service) handleListJobs(ctx context.Context, res http.ResponseWriter, req *http.Request) {
	_ = ctx
	if s.jobs == nil {
		writeError(res, req, http.StatusInternalServerError, "thoughtflow.jobs.unavailable", "job store is not ready")
		return
	}
	jobs, err := s.jobs.List()
	if err != nil {
		writeError(res, req, http.StatusInternalServerError, "thoughtflow.jobs.list_failed", err.Error())
		return
	}
	jobs = filterAndSortJobs(jobs, req.URL.Query())
	writeJSON(res, req, http.StatusOK, jobs)
}

func filterAndSortJobs(jobs []models.Job, query url.Values) []models.Job {
	if len(jobs) == 0 {
		return jobs
	}
	sorted := make([]models.Job, len(jobs))
	copy(sorted, jobs)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].CreatedAt.Equal(sorted[j].CreatedAt) {
			return sorted[i].ID < sorted[j].ID
		}
		return sorted[i].CreatedAt.After(sorted[j].CreatedAt)
	})
	if typeFilter := strings.TrimSpace(query.Get("type")); typeFilter != "" {
		sorted = filterJobsByField(sorted, "type", typeFilter)
	}
	if statusFilter := strings.TrimSpace(query.Get("status")); statusFilter != "" {
		sorted = filterJobsByField(sorted, "status", statusFilter)
	}
	if resourceFilter := strings.TrimSpace(query.Get("resource_id")); resourceFilter != "" {
		sorted = filterJobsByField(sorted, "resource_id", resourceFilter)
	}
	if limit := parseJobsLimit(query.Get("limit")); limit > 0 && limit < len(sorted) {
		sorted = sorted[:limit]
	}
	return sorted
}

func filterJobsByField(jobs []models.Job, field string, want string) []models.Job {
	filtered := jobs[:0]
	for _, job := range jobs {
		var got string
		switch field {
		case "type":
			got = job.Type
		case "status":
			got = job.Status
		case "resource_id":
			got = job.ResourceID
		}
		if got == want {
			filtered = append(filtered, job)
		}
	}
	return filtered
}

func parseJobsLimit(raw string) int {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value < 0 {
		return 0
	}
	return value
}

func (s *Service) handleEvents(ctx context.Context, res http.ResponseWriter, req *http.Request) {
	_ = ctx
	res.Header().Set("Content-Type", "text/event-stream")
	res.Header().Set("Cache-Control", "no-cache")
	res.Header().Set("Connection", "keep-alive")

	flusher, ok := res.(http.Flusher)
	if !ok {
		writeError(res, req, http.StatusInternalServerError, "thoughtflow.system.sse_unavailable", "streaming is not supported")
		return
	}
	streamCtx, cancel := context.WithCancel(req.Context())
	defer cancel()
	if s.shutdownCtx != nil {
		go func() {
			select {
			case <-s.shutdownCtx.Done():
				cancel()
			case <-streamCtx.Done():
			}
		}()
	}
	replayParam := strings.TrimSpace(req.URL.Query().Get("replay"))
	skipHistory := strings.EqualFold(replayParam, "0") || strings.EqualFold(replayParam, "false")
	events := s.stream.SubscribeWithOptions(streamCtx, eventstream.SubscribeOptions{
		LastEventID: req.Header.Get("Last-Event-ID"),
		Types:       splitCSV(req.URL.Query().Get("types")),
		SkipHistory: skipHistory,
	})
	heartbeat := s.config.Events.SSEHeartbeat
	if heartbeat <= 0 {
		heartbeat = 20 * time.Second
	}
	ticker := time.NewTicker(heartbeat)
	defer ticker.Stop()

	for {
		select {
		case <-streamCtx.Done():
			return
		case ev, ok := <-events:
			if !ok {
				return
			}
			raw, _ := json.Marshal(ev)
			_, _ = fmt.Fprintf(res, "event: %s\nid: %s\ndata: %s\n\n", ev.EventType, ev.EventID, raw)
			flusher.Flush()
		case <-ticker.C:
			_, _ = fmt.Fprint(res, ": ping\n\n")
			flusher.Flush()
		}
	}
}

func (s *Service) handleSystemStatus(ctx context.Context, res http.ResponseWriter, req *http.Request) {
	status := s.systemStatus(ctx, s.runtimeConfig())
	writeJSON(res, req, http.StatusOK, status)
}

func (s *Service) handlePrivacyReport(ctx context.Context, res http.ResponseWriter, req *http.Request) {
	_ = ctx
	report := buildPrivacyReport(s.config, time.Now().UTC())
	writeJSON(res, req, http.StatusOK, report)
}

func (s *Service) handleSystemMetrics(ctx context.Context, res http.ResponseWriter, req *http.Request) {
	metrics, err := s.systemMetrics(ctx, time.Now().UTC())
	if err != nil {
		writeError(res, req, http.StatusInternalServerError, "thoughtflow.system.metrics_failed", err.Error())
		return
	}
	writeJSON(res, req, http.StatusOK, metrics)
}

func (s *Service) handlePrometheusMetrics(ctx context.Context, res http.ResponseWriter, req *http.Request) {
	metrics, err := s.systemMetrics(ctx, time.Now().UTC())
	if err != nil {
		writeError(res, req, http.StatusInternalServerError, "thoughtflow.system.metrics_failed", err.Error())
		return
	}
	_ = req
	res.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	res.WriteHeader(http.StatusOK)
	_, _ = res.Write([]byte(renderPrometheusMetrics(metrics)))
}

func (s *Service) systemMetrics(ctx context.Context, now time.Time) (models.SystemMetrics, error) {
	_ = ctx
	counters := observability.Snapshot()
	jobs := []models.Job{}
	if s.jobs != nil {
		listed, err := s.jobs.List()
		if err != nil {
			return models.SystemMetrics{}, err
		}
		jobs = listed
	}
	thoughts := []models.Thought{}
	if s.captureService != nil {
		listed, err := s.captureService.ListThoughts(ctx)
		if err != nil {
			return models.SystemMetrics{}, err
		}
		thoughts = listed
	}

	captureTotal := len(thoughts)
	gitCommitTotal := 0
	for _, job := range jobs {
		if job.Type == models.JobTypeGitCommit && job.Status == models.JobStatusSucceeded {
			gitCommitTotal++
		}
	}
	refineDuration := refineDurationMetric(jobs)
	backgroundJobs := backgroundJobsMetric(jobs)
	indexLag := thoughtIndexLagMetric(thoughts, now)
	values := map[string]float64{
		"thoughtflow_capture_total":           float64(captureTotal),
		"thoughtflow_refine_duration_seconds": refineDuration.Average,
		"thoughtflow_ai_request_total":        float64(counters.AIRequestTotal),
		"thoughtflow_search_query_total":      float64(counters.SearchQueryTotal),
		"thoughtflow_index_lag_seconds":       indexLag.Seconds,
		"thoughtflow_topic_weave_total":       float64(counters.TopicWeaveTotal),
		"thoughtflow_git_commit_total":        float64(gitCommitTotal),
		"thoughtflow_background_jobs":         float64(backgroundJobs.Total),
	}
	if s.workspace != nil {
		for name, value := range objectlocation.For(s.workspace.RootPath).Metrics() {
			values[name] = value
		}
	}
	return models.SystemMetrics{
		GeneratedAt:           now,
		Values:                values,
		RefineDurationSeconds: refineDuration,
		BackgroundJobs:        backgroundJobs,
		ThoughtIndexLag:       indexLag,
	}, nil
}

func refineDurationMetric(jobs []models.Job) models.DurationMetric {
	metric := models.DurationMetric{}
	for _, job := range jobs {
		if job.Type != models.JobTypeRefine || job.StartedAt == nil || job.FinishedAt == nil {
			continue
		}
		duration := job.FinishedAt.Sub(*job.StartedAt).Seconds()
		if duration < 0 {
			continue
		}
		metric.Count++
		metric.Sum += duration
		metric.Latest = duration
	}
	if metric.Count > 0 {
		metric.Average = metric.Sum / float64(metric.Count)
	}
	return metric
}

func backgroundJobsMetric(jobs []models.Job) models.BackgroundJobsMetric {
	metric := models.BackgroundJobsMetric{
		Total:    len(jobs),
		ByStatus: map[string]int{},
		ByType:   map[string]int{},
	}
	for _, job := range jobs {
		if job.Status != "" {
			metric.ByStatus[job.Status]++
		}
		if job.Type != "" {
			metric.ByType[job.Type]++
		}
	}
	return metric
}

func thoughtIndexLagMetric(thoughts []models.Thought, now time.Time) models.ThoughtIndexLagMetric {
	metric := models.ThoughtIndexLagMetric{}
	for _, thought := range thoughts {
		switch thought.IndexStatus {
		case models.IndexStatusIndexed:
			continue
		case models.IndexStatusFailed:
			metric.FailedThoughts++
		default:
			metric.PendingThoughts++
		}
		updatedAt := thought.UpdatedAt
		if updatedAt.IsZero() {
			updatedAt = thought.CreatedAt
		}
		if updatedAt.IsZero() {
			continue
		}
		lag := now.Sub(updatedAt).Seconds()
		if lag > metric.Seconds {
			metric.Seconds = lag
		}
	}
	return metric
}

func renderPrometheusMetrics(metrics models.SystemMetrics) string {
	var builder strings.Builder
	writePrometheusSample(&builder, "thoughtflow_capture_total", "counter", "Total captured thoughts.", metrics.Values["thoughtflow_capture_total"])
	writePrometheusSample(&builder, "thoughtflow_refine_duration_seconds", "gauge", "Average thought refinement duration in seconds.", metrics.Values["thoughtflow_refine_duration_seconds"])
	writePrometheusSample(&builder, "thoughtflow_ai_request_total", "counter", "Total LLM and embedding provider requests.", metrics.Values["thoughtflow_ai_request_total"])
	writePrometheusSample(&builder, "thoughtflow_search_query_total", "counter", "Total search queries.", metrics.Values["thoughtflow_search_query_total"])
	writePrometheusSample(&builder, "thoughtflow_index_lag_seconds", "gauge", "Maximum lag for non-indexed thoughts in seconds.", metrics.Values["thoughtflow_index_lag_seconds"])
	writePrometheusSample(&builder, "thoughtflow_topic_weave_total", "counter", "Total topic weave operations.", metrics.Values["thoughtflow_topic_weave_total"])
	writePrometheusSample(&builder, "thoughtflow_git_commit_total", "counter", "Total successful git commit jobs.", metrics.Values["thoughtflow_git_commit_total"])
	writePrometheusSample(&builder, "thoughtflow_background_jobs", "gauge", "Total persisted background jobs.", metrics.Values["thoughtflow_background_jobs"])
	writePrometheusSample(&builder, "thoughtflow_refine_duration_seconds_sum", "counter", "Total refinement duration in seconds.", metrics.RefineDurationSeconds.Sum)
	writePrometheusSample(&builder, "thoughtflow_refine_duration_seconds_count", "counter", "Total completed refinement jobs.", float64(metrics.RefineDurationSeconds.Count))
	for status, count := range metrics.BackgroundJobs.ByStatus {
		writePrometheusLabeledSample(&builder, "thoughtflow_background_jobs", map[string]string{"status": status}, float64(count))
	}
	for jobType, count := range metrics.BackgroundJobs.ByType {
		writePrometheusLabeledSample(&builder, "thoughtflow_background_jobs", map[string]string{"type": jobType}, float64(count))
	}
	metricNames := []string{}
	for name := range metrics.Values {
		if strings.HasPrefix(name, "thoughtflow_workspace_") {
			metricNames = append(metricNames, name)
		}
	}
	sort.Strings(metricNames)
	for _, name := range metricNames {
		kind := "gauge"
		if strings.HasSuffix(name, "_total") {
			kind = "counter"
		}
		writePrometheusSample(&builder, name, kind, "Workspace consistency and recovery metric.", metrics.Values[name])
	}
	return builder.String()
}

func writePrometheusSample(builder *strings.Builder, name string, metricType string, help string, value float64) {
	_, _ = fmt.Fprintf(builder, "# HELP %s %s\n", name, help)
	_, _ = fmt.Fprintf(builder, "# TYPE %s %s\n", name, metricType)
	_, _ = fmt.Fprintf(builder, "%s %.6f\n", name, value)
}

func writePrometheusLabeledSample(builder *strings.Builder, name string, labels map[string]string, value float64) {
	parts := []string{}
	for key, value := range labels {
		parts = append(parts, fmt.Sprintf("%s=%q", key, sanitizePrometheusLabel(value)))
	}
	_, _ = fmt.Fprintf(builder, "%s{%s} %.6f\n", name, strings.Join(parts, ","), value)
}

func sanitizePrometheusLabel(value string) string {
	value = strings.ReplaceAll(value, "\\", "\\\\")
	value = strings.ReplaceAll(value, "\n", "\\n")
	return strings.ReplaceAll(value, "\"", "\\\"")
}

func (s *Service) systemStatus(ctx context.Context, cfg appconfig.Config) models.SystemStatus {
	workspaceStatus := workspace.RuntimeStatus(s.workspace)
	duckdbStatus := models.DuckDBRuntimeStatus{Status: "degraded", Error: "search service is not ready"}
	if s.searchService != nil {
		duckdbStatus = s.searchService.RuntimeStatus(ctx)
	}
	llmStatus := llmRuntimeStatus(cfg)
	embeddingStatus := embeddingRuntimeStatus(cfg)
	readerStatus := readerRuntimeStatus(cfg)
	gitStatus := models.GitRuntimeStatus{Status: "disabled"}
	if s.gitQueries != nil {
		gitStatus = s.gitQueries.RuntimeStatus(ctx)
	}
	backgroundStatus := models.BackgroundRuntimeStatus{Status: "degraded", Error: "job store is not ready"}
	if s.jobs != nil {
		backgroundStatus = s.jobs.RuntimeStatus()
	}
	backgroundStatus = backgroundRuntimeStatus(backgroundStatus, s.background)
	eventsStatus := eventsRuntimeStatus(s.stream, s.events)

	ready := workspaceStatus.Status == "ready" &&
		duckdbStatus.Status == "ready" &&
		backgroundStatus.Status == "ready" &&
		eventsStatus.Status == "ready"
	status := "ready"
	if !ready || llmStatus.Status != "ready" || embeddingStatus.Status != "ready" || readerStatus.Status == "degraded" || gitStatus.Status == "degraded" {
		status = "degraded"
	}
	return models.SystemStatus{
		Status:                status,
		Ready:                 ready,
		PublicThoughtsEnabled: cfg.Server.PublicThoughtsEnabled,
		PublicBaseURL:         strings.TrimRight(strings.TrimSpace(cfg.Server.PublicBaseURL), "/"),
		Workspace:             workspaceStatus,
		DuckDB:                duckdbStatus,
		LLM:                   llmStatus,
		Embedding:             embeddingStatus,
		Reader:                readerStatus,
		Git:                   gitStatus,
		Background:            backgroundStatus,
		Events:                eventsStatus,
	}
}

func llmRuntimeStatus(cfg appconfig.Config) models.LLMRuntimeStatus {
	status := "not_configured"
	configured := strings.TrimSpace(cfg.LLM.APIKey) != ""
	if configured {
		status = "ready"
	}
	return models.LLMRuntimeStatus{
		Status:     status,
		Configured: configured,
		BaseURL:    cfg.LLM.BaseURL,
		ChatModel:  cfg.LLM.ChatModel,
	}
}

func embeddingRuntimeStatus(cfg appconfig.Config) models.EmbeddingRuntimeStatus {
	status := "not_configured"
	configured := strings.TrimSpace(cfg.Embedding.APIKey) != ""
	if configured {
		status = "ready"
	}
	return models.EmbeddingRuntimeStatus{
		Status:     status,
		Configured: configured,
		BaseURL:    cfg.Embedding.BaseURL,
		Model:      cfg.Embedding.Model,
	}
}

func readerRuntimeStatus(cfg appconfig.Config) models.ReaderRuntimeStatus {
	if !cfg.Reader.Enabled {
		return models.ReaderRuntimeStatus{Status: "disabled", Enabled: false, BaseURL: cfg.Reader.BaseURL}
	}
	status := "ready"
	configured := strings.TrimSpace(cfg.Reader.APIKey) != ""
	return models.ReaderRuntimeStatus{
		Status:     status,
		Enabled:    true,
		Configured: configured,
		BaseURL:    cfg.Reader.BaseURL,
	}
}

// buildPrivacyReport composes the privacy view. The hint text is
// built here (not in the UI) so wording changes land in one place
// and so unit tests can assert on it without spinning up a browser.
// The Actions list is intentionally small: the UI only needs to
// badge the user-visible triggers, not every internal call site.
func buildPrivacyReport(cfg appconfig.Config, now time.Time) models.PrivacyReport {
	llm := buildSurface("llm", cfg.LLM.APIKey, cfg.LLM.BaseURL, "AI 整理/扩展/分类会向此地址发送会话内容")
	embedding := buildSurface("embedding", cfg.Embedding.APIKey, cfg.Embedding.BaseURL, "Embedding 与近邻匹配会向此地址发送内容")
	reader := buildSurface("reader", cfg.Reader.APIKey, cfg.Reader.BaseURL, "网页正文抓取失败时会向此地址发送目标 URL（包括查询参数）")
	reader.Enabled = cfg.Reader.Enabled
	if !reader.Enabled {
		reader.Hint = "Reader 已关闭，不会向 Reader 发送 URL；目标原站和 GitHub 请求仍可能联网"
	}
	llm.Enabled = llm.Configured
	embedding.Enabled = embedding.Configured
	if !llm.Enabled {
		llm.Hint = "LLM 未配置，使用本地规则处理"
	}
	if !embedding.Enabled {
		embedding.Hint = "Embedding 未配置，使用本地向量"
	}

	actions := []models.ExternalAction{
		{Action: "capture_message", Method: "POST", Path: "/api/capture/sessions/{id}/messages", Surfaces: llmSurfaces(llm, embedding), Hint: messageActionHint(llm, embedding)},
		{Action: "capture_commit", Method: "POST", Path: "/api/capture/sessions/{id}/archive", Surfaces: commitSurfaces(llm, embedding, reader), Hint: commitActionHint(llm, embedding, reader)},
		{Action: "url_capture", Method: "POST", Path: "/api/thoughts", Surfaces: append([]string{"origin"}, commitSurfaces(llm, embedding, reader)...), Hint: urlActionHint(reader)},
		{Action: "topic_refresh", Method: "POST", Path: "/api/topics/{id}/refresh", Surfaces: embeddingSurfaces(embedding), Hint: embedding.Hint},
	}
	return models.PrivacyReport{
		GeneratedAt: now,
		LLM:         llm,
		Embedding:   embedding,
		Reader:      reader,
		Actions:     actions,
	}
}

func buildSurface(kind string, apiKey string, baseURL string, hintTemplate string) models.ExternalSurface {
	configured := strings.TrimSpace(apiKey) != ""
	provider := providerForBaseURL(baseURL)
	hint := ""
	if configured {
		hint = strings.Replace(hintTemplate, "此地址", baseURL, 1)
	} else {
		hint = strings.Replace(hintTemplate, "此地址", baseURL+" (未配置 API key,使用公共端点)", 1)
	}
	return models.ExternalSurface{
		Kind:       kind,
		Configured: configured,
		Enabled:    true,
		Provider:   provider,
		BaseURL:    baseURL,
		Hint:       hint,
	}
}

func providerForBaseURL(baseURL string) string {
	lower := strings.ToLower(baseURL)
	switch {
	case strings.Contains(lower, "openai.com"):
		return "openai"
	case strings.Contains(lower, "jina.ai"):
		return "jina"
	case strings.Contains(lower, "anthropic.com"):
		return "anthropic"
	case strings.Contains(lower, "localhost"), strings.Contains(lower, "127.0.0.1"):
		return "local"
	}
	return "custom"
}

func llmSurfaces(llm models.ExternalSurface, _ models.ExternalSurface) []string {
	if !llm.Configured {
		return nil
	}
	return []string{"llm"}
}

func embeddingSurfaces(embedding models.ExternalSurface) []string {
	if !embedding.Configured {
		return nil
	}
	return []string{"embedding"}
}

func readerSurfaces(reader models.ExternalSurface) []string {
	if !reader.Enabled {
		return nil
	}
	return []string{"reader"}
}

func commitSurfaces(llm, embedding, reader models.ExternalSurface) []string {
	out := []string{}
	if llm.Configured {
		out = append(out, "llm")
	}
	if embedding.Configured {
		out = append(out, "embedding")
	}
	if reader.Enabled {
		out = append(out, "reader")
	}
	return out
}

func messageActionHint(llm, embedding models.ExternalSurface) string {
	if llm.Configured {
		return "将调用 LLM 维护 session_context,可能包含正在讨论的笔记内容"
	}
	if embedding.Configured {
		return "LLM 未配置,Embedding 仅在自动匹配时触发"
	}
	return "当前配置仅在本地运行,无外部请求"
}

func commitActionHint(llm, embedding, reader models.ExternalSurface) string {
	parts := []string{}
	if llm.Configured {
		parts = append(parts, "LLM")
	}
	if embedding.Configured {
		parts = append(parts, "Embedding")
	}
	if reader.Enabled {
		parts = append(parts, "Reader")
	}
	if len(parts) == 0 {
		return "文本归档使用本地规则；URL 归档仍会请求目标原站和 GitHub"
	}
	return "归档将触发 " + strings.Join(parts, " + ")
}

func urlActionHint(reader models.ExternalSurface) string {
	if !reader.Enabled {
		return "URL 会请求目标原站和 GitHub；Reader fallback 已关闭"
	}
	return "URL 会先请求目标原站或 GitHub；正文不足时向 Reader 发送完整目标 URL，后续 AI 处理取决于 LLM/Embedding 配置"
}

func backgroundRuntimeStatus(status models.BackgroundRuntimeStatus, background backgroundTaskAcceptor) models.BackgroundRuntimeStatus {
	if status.Status != "ready" {
		return status
	}
	if background == nil {
		status.Status = "degraded"
		status.Error = "background routine is not ready"
		return status
	}
	if err := background.AsyncFunction(func() {}); err != nil {
		status.Status = "degraded"
		status.Error = err.Error()
		return status
	}
	status.AcceptingTasks = true
	return status
}

func eventsRuntimeStatus(stream *eventstream.Stream, publisher eventPublisher) models.EventsRuntimeStatus {
	if stream == nil {
		return models.EventsRuntimeStatus{Status: "degraded"}
	}
	stats := stream.Stats()
	status := models.EventsRuntimeStatus{
		Status:      "ready",
		HistorySize: stats.HistorySize,
		Limit:       stats.Limit,
		Subscribers: stats.Subscribers,
	}
	if publisher == nil {
		status.Status = "degraded"
		return status
	}
	publisher.Post(mcevent.NewEvent("thoughtflow.system.health_probe", "application.thoughtflow", "", mcevent.NewHeader(), nil))
	status.Publishable = true
	return status
}

func (s *Service) handleReindex(ctx context.Context, res http.ResponseWriter, req *http.Request) {
	_ = ctx
	if s.searchService == nil {
		writeError(res, req, http.StatusServiceUnavailable, "thoughtflow.search.unavailable", "search service is not ready")
		return
	}
	job, err := s.searchService.ReindexWorkspace(req.Context())
	if err != nil {
		writeError(res, req, http.StatusInternalServerError, "thoughtflow.search.reindex_failed", err.Error())
		return
	}
	writeJSON(res, req, http.StatusAccepted, job)
}

func (s *Service) handleLive(ctx context.Context, res http.ResponseWriter, req *http.Request) {
	_ = ctx
	writeJSON(res, req, http.StatusOK, map[string]string{"status": "live"})
}

func (s *Service) handleReady(ctx context.Context, res http.ResponseWriter, req *http.Request) {
	status := s.systemStatus(ctx, s.runtimeConfig())
	if !status.Ready {
		writeJSON(res, req, http.StatusServiceUnavailable, status)
		return
	}
	writeJSON(res, req, http.StatusOK, status)
}

func writeJSON(res http.ResponseWriter, req *http.Request, status int, data any) {
	res.Header().Set("Content-Type", "application/json; charset=utf-8")
	res.WriteHeader(status)
	_ = json.NewEncoder(res).Encode(models.APIResponse{
		RequestID: requestID(req),
		Data:      data,
		Error:     nil,
	})
}

func writeError(res http.ResponseWriter, req *http.Request, status int, code string, _ string) {
	res.Header().Set("Content-Type", "application/json; charset=utf-8")
	res.Header().Set("Vary", "Accept-Language")
	if prefersEnglish(req) {
		res.Header().Set("Content-Language", "en-US")
	} else {
		res.Header().Set("Content-Language", "zh-CN")
	}
	res.WriteHeader(status)
	_ = json.NewEncoder(res).Encode(models.APIResponse{
		RequestID: requestID(req),
		Data:      nil,
		Error: map[string]any{
			"code":    code,
			"message": localizedErrorMessage(req, code),
		},
	})
}

func requestID(req *http.Request) string {
	if value := req.Header.Get("X-Request-ID"); value != "" {
		return value
	}
	return models.NewEventID(time.Now().UTC())
}

func pathID(path string, prefix string) string {
	if !strings.HasPrefix(path, prefix) {
		return ""
	}
	return strings.Trim(strings.TrimPrefix(path, prefix), "/")
}

func topicWeaveProposalPath(value string) (string, string) {
	tail := pathID(value, "/api/topics/")
	parts := strings.Split(tail, "/")
	if len(parts) != 3 || parts[1] != "weave-proposals" {
		return "", ""
	}
	return strings.TrimSpace(parts[0]), strings.TrimSpace(parts[2])
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

func intQuery(value string, fallback int) int {
	if value == "" {
		return fallback
	}
	var ret int
	_, err := fmt.Sscanf(value, "%d", &ret)
	if err != nil || ret <= 0 {
		return fallback
	}
	return ret
}

func boolQuery(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func floatQuery(value string, fallback float64) float64 {
	if value == "" {
		return fallback
	}
	ret, err := strconv.ParseFloat(value, 64)
	if err != nil {
		return fallback
	}
	return ret
}

func timeQuery(value string, endOfDay bool) (time.Time, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return time.Time{}, nil
	}
	if parsed, err := time.Parse(time.RFC3339, value); err == nil {
		return parsed.UTC(), nil
	}
	parsed, err := time.Parse("2006-01-02", value)
	if err != nil {
		return time.Time{}, err
	}
	parsed = parsed.UTC()
	if endOfDay {
		parsed = parsed.Add(24*time.Hour - time.Nanosecond)
	}
	return parsed, nil
}

func splitCSV(value string) []string {
	if value == "" {
		return nil
	}
	items := []string{}
	for _, item := range strings.Split(value, ",") {
		item = strings.TrimSpace(item)
		if item != "" {
			items = append(items, item)
		}
	}
	return items
}

// handleCreateSession is the new "open or reuse a capture session"
// entry point. Three shapes:
//
//	body.content is set, X-Session-Id set          → append to that session
//	body.content is set, X-Session-Id empty        → append to LastActive, or mint one
//	body.content is empty, body.reuse_last=true    → return LastActive, or mint one
//	body.content is empty, body.reuse_last=false   → mint a new session_id
//
//	POST /api/capture/sessions
//	body: {content?, role?, reuse_last?, source_thought_id?, prev_session_id?}
func (s *Service) handleCreateSession(ctx context.Context, res http.ResponseWriter, req *http.Request) {
	_ = ctx
	if s.scratchpad == nil {
		writeError(res, req, http.StatusServiceUnavailable, "thoughtflow.capture.scratchpad.unavailable", "scratchpad store is not ready")
		return
	}
	rawBody, err := io.ReadAll(io.LimitReader(req.Body, 1<<20))
	if err != nil {
		writeError(res, req, http.StatusBadRequest, "thoughtflow.capture.invalid_request", err.Error())
		return
	}
	var body struct {
		Content       string `json:"content"`
		Role          string `json:"role"`
		ReuseLast     bool   `json:"reuse_last"`
		SourceThought string `json:"source_thought_id"`
		PrevSessionID string `json:"prev_session_id"`
	}
	if len(rawBody) > 0 {
		if err := json.Unmarshal(rawBody, &body); err != nil {
			writeError(res, req, http.StatusBadRequest, "thoughtflow.capture.invalid_json", err.Error())
			return
		}
	}
	if prev := strings.TrimSpace(body.PrevSessionID); prev != "" {
		if err := s.scratchpad.Delete(prev); err != nil {
			writeError(res, req, http.StatusInternalServerError, "thoughtflow.capture.scratchpad.write_failed", err.Error())
			return
		}
	}
	role := strings.TrimSpace(body.Role)
	if role == "" {
		role = "user"
	}
	if content := strings.TrimSpace(body.Content); content != "" {
		sessionID := strings.TrimSpace(req.Header.Get("X-Session-Id"))
		if sessionID == "" {
			if last, ok := s.scratchpad.LastActive(); ok {
				sessionID = last.SessionID
			} else {
				sessionID = models.NewEventID(time.Now().UTC())
			}
		}
		sp, err := s.scratchpadSvc.AppendMessage(sessionID, role, content)
		if err != nil {
			if errors.Is(err, capturebiz.ErrScratchpadUnavailable) {
				writeError(res, req, http.StatusServiceUnavailable, "thoughtflow.capture.scratchpad.unavailable", err.Error())
				return
			}
			writeError(res, req, http.StatusInternalServerError, "thoughtflow.capture.scratchpad.write_failed", err.Error())
			return
		}
		if st := strings.TrimSpace(body.SourceThought); st != "" && sp.SourceThoughtID == "" {
			sp, err = s.scratchpad.Update(sp.SessionID, func(current *scratchpad.Scratchpad) error {
				if current.SourceThoughtID == "" {
					current.SourceThoughtID = st
				}
				return nil
			})
			if err != nil {
				writeError(res, req, http.StatusInternalServerError, "thoughtflow.capture.scratchpad.write_failed", err.Error())
				return
			}
		}
		writeJSON(res, req, http.StatusOK, sp)
		return
	}
	if body.ReuseLast {
		if last, ok := s.scratchpad.LastActive(); ok {
			writeJSON(res, req, http.StatusOK, last)
			return
		}
	}
	newID := models.NewEventID(time.Now().UTC())
	fresh := scratchpad.Scratchpad{SessionID: newID, WorkspaceID: s.workspace.ID}
	if st := strings.TrimSpace(body.SourceThought); st != "" {
		fresh.SourceThoughtID = st
	}
	saved, err := s.scratchpad.Save(fresh)
	if err != nil {
		writeError(res, req, http.StatusInternalServerError, "thoughtflow.capture.scratchpad.write_failed", err.Error())
		return
	}
	writeJSON(res, req, http.StatusOK, saved)
}

// handleListSessions returns every scratchpad summary, with the
// most-recently-active uncommitted session id surfaced separately
// so the front-end boot path can rehydrate it.
//
//	GET /api/capture/sessions
func (s *Service) handleListSessions(ctx context.Context, res http.ResponseWriter, req *http.Request) {
	_ = ctx
	if s.scratchpad == nil {
		writeError(res, req, http.StatusServiceUnavailable, "thoughtflow.capture.scratchpad.unavailable", "scratchpad store is not ready")
		return
	}
	payload := map[string]any{
		"summaries": s.scratchpad.List(),
	}
	if last, ok := s.scratchpad.LastActive(); ok {
		payload["last_active_session_id"] = last.SessionID
	}
	writeJSON(res, req, http.StatusOK, payload)
}

// handleGetActiveSession returns the most recently active
// uncommitted scratchpad, or an empty 200 body when none exists
// (the front end uses that as "open an empty composer").
//
//	GET /api/capture/sessions/active
func (s *Service) handleGetActiveSession(ctx context.Context, res http.ResponseWriter, req *http.Request) {
	_ = ctx
	if s.scratchpad == nil {
		writeError(res, req, http.StatusServiceUnavailable, "thoughtflow.capture.scratchpad.unavailable", "scratchpad store is not ready")
		return
	}
	sp, ok := s.scratchpad.LastActive()
	if !ok {
		writeJSON(res, req, http.StatusOK, map[string]any{})
		return
	}
	writeJSON(res, req, http.StatusOK, sp)
}

// handleGetSession is the canonical scratchpad-by-id read.
//
//	GET /api/capture/sessions/{id}
func (s *Service) handleGetSession(ctx context.Context, res http.ResponseWriter, req *http.Request) {
	_ = ctx
	if s.scratchpad == nil {
		writeError(res, req, http.StatusServiceUnavailable, "thoughtflow.capture.scratchpad.unavailable", "scratchpad store is not ready")
		return
	}
	sessionID := strings.TrimSpace(pathID(req.URL.Path, "/api/capture/sessions/"))
	if sessionID == "" || strings.Contains(sessionID, "/") {
		writeError(res, req, http.StatusBadRequest, "thoughtflow.capture.scratchpad.invalid_session", "session_id is required")
		return
	}
	sp, err := s.scratchpad.Get(sessionID)
	if err != nil {
		writeError(res, req, http.StatusBadRequest, "thoughtflow.capture.scratchpad.invalid_session", err.Error())
		return
	}
	writeJSON(res, req, http.StatusOK, sp)
}

// handleDeleteSession removes a scratchpad. Missing sessions are
// not an error — the UI can issue DELETE on first send of a fresh
// session without special-casing.
//
//	DELETE /api/capture/sessions/{id}
func (s *Service) handleDeleteSession(ctx context.Context, res http.ResponseWriter, req *http.Request) {
	_ = ctx
	if s.scratchpad == nil {
		writeError(res, req, http.StatusServiceUnavailable, "thoughtflow.capture.scratchpad.unavailable", "scratchpad store is not ready")
		return
	}
	sessionID := strings.TrimSpace(pathID(req.URL.Path, "/api/capture/sessions/"))
	if sessionID == "" || strings.Contains(sessionID, "/") {
		writeError(res, req, http.StatusBadRequest, "thoughtflow.capture.scratchpad.invalid_session", "session_id is required")
		return
	}
	if err := s.scratchpad.Delete(sessionID); err != nil {
		if errors.Is(err, scratchpad.ErrConflict) {
			captureArchiveError(res, req, err)
			return
		}
		writeError(res, req, http.StatusInternalServerError, "thoughtflow.capture.scratchpad.write_failed", err.Error())
		return
	}
	writeJSON(res, req, http.StatusOK, map[string]any{"deleted": true})
}

// handleSessionMessage appends a chat message to a scratchpad.
// The LLM tool surface hits this on every turn.
//
//	POST /api/capture/sessions/{id}/messages
//	body: {role, text}
func (s *Service) handleSessionMessage(ctx context.Context, res http.ResponseWriter, req *http.Request) {
	_ = ctx
	if s.scratchpadSvc == nil {
		writeError(res, req, http.StatusServiceUnavailable, "thoughtflow.capture.scratchpad.unavailable", "scratchpad service is not ready")
		return
	}
	sessionID := strings.TrimSpace(pathID(req.URL.Path, "/api/capture/sessions/"))
	// pathID strips the prefix; we need to also strip the trailing /messages
	sessionID = strings.TrimSuffix(sessionID, "/messages")
	if sessionID == "" {
		writeError(res, req, http.StatusBadRequest, "thoughtflow.capture.scratchpad.invalid_session", "session_id is required")
		return
	}
	rawBody, err := io.ReadAll(io.LimitReader(req.Body, 1<<20))
	if err != nil {
		writeError(res, req, http.StatusBadRequest, "thoughtflow.capture.invalid_request", err.Error())
		return
	}
	var body struct {
		Role string `json:"role"`
		Text string `json:"text"`
	}
	if len(rawBody) > 0 {
		if err := json.Unmarshal(rawBody, &body); err != nil {
			writeError(res, req, http.StatusBadRequest, "thoughtflow.capture.invalid_json", err.Error())
			return
		}
	}
	if strings.TrimSpace(body.Text) == "" {
		writeError(res, req, http.StatusBadRequest, "thoughtflow.capture.invalid_request", "text is required")
		return
	}
	sp, err := s.scratchpadSvc.AppendMessage(sessionID, body.Role, body.Text)
	if err != nil {
		if errors.Is(err, capturebiz.ErrScratchpadUnavailable) {
			writeError(res, req, http.StatusServiceUnavailable, "thoughtflow.capture.scratchpad.unavailable", err.Error())
			return
		}
		writeError(res, req, http.StatusInternalServerError, "thoughtflow.capture.scratchpad.write_failed", err.Error())
		return
	}
	writeJSON(res, req, http.StatusOK, sp)
}

// handleSessionContext replaces the structured session_context
// block. The whole block is replaced (not merged) per the
// LLM-tool contract — see ScratchpadService.UpdateSessionContext.
//
//	POST /api/capture/sessions/{id}/context
//	body: {session_context: {topic, goal, ...}}
func (s *Service) handleSessionContext(ctx context.Context, res http.ResponseWriter, req *http.Request) {
	_ = ctx
	if s.scratchpadSvc == nil {
		writeError(res, req, http.StatusServiceUnavailable, "thoughtflow.capture.scratchpad.unavailable", "scratchpad service is not ready")
		return
	}
	sessionID := strings.TrimSpace(pathID(req.URL.Path, "/api/capture/sessions/"))
	sessionID = strings.TrimSuffix(sessionID, "/context")
	if sessionID == "" {
		writeError(res, req, http.StatusBadRequest, "thoughtflow.capture.scratchpad.invalid_session", "session_id is required")
		return
	}
	rawBody, err := io.ReadAll(io.LimitReader(req.Body, 1<<20))
	if err != nil {
		writeError(res, req, http.StatusBadRequest, "thoughtflow.capture.invalid_request", err.Error())
		return
	}
	var body scratchpad.SessionContext
	if len(rawBody) > 0 {
		if err := json.Unmarshal(rawBody, &body); err != nil {
			writeError(res, req, http.StatusBadRequest, "thoughtflow.capture.invalid_json", err.Error())
			return
		}
	}
	sp, err := s.scratchpadSvc.UpdateSessionContext(sessionID, body)
	if err != nil {
		writeError(res, req, http.StatusInternalServerError, "thoughtflow.capture.scratchpad.write_failed", err.Error())
		return
	}
	writeJSON(res, req, http.StatusOK, sp)
}

// handleSessionIntent records WHO is driving the archive.
//
//	POST /api/capture/sessions/{id}/intent
//	body: {intent: "none" | "menu" | "llm"}
func (s *Service) handleSessionIntent(ctx context.Context, res http.ResponseWriter, req *http.Request) {
	_ = ctx
	if s.scratchpadSvc == nil {
		writeError(res, req, http.StatusServiceUnavailable, "thoughtflow.capture.scratchpad.unavailable", "scratchpad service is not ready")
		return
	}
	sessionID := strings.TrimSpace(pathID(req.URL.Path, "/api/capture/sessions/"))
	sessionID = strings.TrimSuffix(sessionID, "/intent")
	if sessionID == "" {
		writeError(res, req, http.StatusBadRequest, "thoughtflow.capture.scratchpad.invalid_session", "session_id is required")
		return
	}
	rawBody, err := io.ReadAll(io.LimitReader(req.Body, 1<<20))
	if err != nil {
		writeError(res, req, http.StatusBadRequest, "thoughtflow.capture.invalid_request", err.Error())
		return
	}
	var body struct {
		Intent scratchpad.ArchiveIntent `json:"intent"`
	}
	if len(rawBody) > 0 {
		if err := json.Unmarshal(rawBody, &body); err != nil {
			writeError(res, req, http.StatusBadRequest, "thoughtflow.capture.invalid_json", err.Error())
			return
		}
	}
	sp, err := s.scratchpadSvc.SetArchiveIntent(sessionID, body.Intent)
	if err != nil {
		writeError(res, req, http.StatusInternalServerError, "thoughtflow.capture.scratchpad.write_failed", err.Error())
		return
	}
	writeJSON(res, req, http.StatusOK, sp)
}

// handleSessionStrategy records the commit routing decision.
// thought_id is only required for "update_thought" / "supplement";
// the service persists it on the scratchpad's SourceThoughtID so
// the eventual commit can find it without the front end re-sending
// it on every call.
//
//	POST /api/capture/sessions/{id}/strategy
//	body: {strategy: "new" | "update_thought" | "supplement", thought_id?: string}
func (s *Service) handleSessionStrategy(ctx context.Context, res http.ResponseWriter, req *http.Request) {
	_ = ctx
	if s.scratchpadSvc == nil {
		writeError(res, req, http.StatusServiceUnavailable, "thoughtflow.capture.scratchpad.unavailable", "scratchpad service is not ready")
		return
	}
	sessionID := strings.TrimSpace(pathID(req.URL.Path, "/api/capture/sessions/"))
	sessionID = strings.TrimSuffix(sessionID, "/strategy")
	if sessionID == "" {
		writeError(res, req, http.StatusBadRequest, "thoughtflow.capture.scratchpad.invalid_session", "session_id is required")
		return
	}
	rawBody, err := io.ReadAll(io.LimitReader(req.Body, 1<<20))
	if err != nil {
		writeError(res, req, http.StatusBadRequest, "thoughtflow.capture.invalid_request", err.Error())
		return
	}
	var body struct {
		Strategy  scratchpad.ArchiveStrategy `json:"strategy"`
		ThoughtID string                     `json:"thought_id"`
	}
	if len(rawBody) > 0 {
		if err := json.Unmarshal(rawBody, &body); err != nil {
			writeError(res, req, http.StatusBadRequest, "thoughtflow.capture.invalid_json", err.Error())
			return
		}
	}
	sp, err := s.scratchpadSvc.SetArchiveStrategy(sessionID, body.Strategy, body.ThoughtID)
	if err != nil {
		writeError(res, req, http.StatusInternalServerError, "thoughtflow.capture.scratchpad.write_failed", err.Error())
		return
	}
	writeJSON(res, req, http.StatusOK, sp)
}

func (s *Service) handleSessionProfile(ctx context.Context, res http.ResponseWriter, req *http.Request) {
	_ = ctx
	if s.scratchpadSvc == nil {
		writeError(res, req, http.StatusServiceUnavailable, "thoughtflow.capture.scratchpad.unavailable", "scratchpad service is not ready")
		return
	}
	sessionID := strings.TrimSpace(pathID(req.URL.Path, "/api/capture/sessions/"))
	sessionID = strings.TrimSuffix(sessionID, "/profile")
	var body struct {
		ProfileID string `json:"profile_id"`
		Version   int    `json:"version"`
	}
	if err := decodeJSONBody(req, &body); err != nil {
		writeError(res, req, http.StatusBadRequest, "thoughtflow.capture.invalid_json", err.Error())
		return
	}
	sp, err := s.scratchpadSvc.SetDocumentProfile(sessionID, body.ProfileID, body.Version)
	if err != nil {
		status := http.StatusBadRequest
		code := "thoughtflow.profile.not_found"
		if errors.Is(err, documentprofile.ErrProfileConflict) {
			status = http.StatusConflict
			code = "thoughtflow.profile.conflict"
		}
		writeError(res, req, status, code, err.Error())
		return
	}
	writeJSON(res, req, http.StatusOK, sp)
}

// handleArchivePreview renders the read-only preview the UI shows
// before commit lands (PRD §3.1). The preview is persisted back
// onto the scratchpad so a re-entry into the capture page surfaces
// the same view rather than re-deriving it.
//
// The handler resolves the strategy in this order:
//
//  1. ?strategy=update_thought|supplement|new  (override)
//  2. sp.ArchiveStrategy (what SetArchiveStrategy last set)
//  3. "new" (default for fresh sessions)
//
// "update_thought" requires the scratchpad to know which thought
// to update (SourceThoughtID); an empty / unset id returns 400
// with the same code as the service-layer ErrDiffRequired so the
// front end has a stable key to key off.
//
//	GET /api/capture/sessions/{id}/archive/preview[?strategy=...]
func (s *Service) handleArchivePreview(ctx context.Context, res http.ResponseWriter, req *http.Request) {
	if s.scratchpad == nil || s.scratchpadSvc == nil || s.captureService == nil {
		writeError(res, req, 503, "thoughtflow.capture.unavailable", "capture service unavailable")
		return
	}
	id := strings.TrimSuffix(strings.TrimPrefix(req.URL.Path, "/api/capture/sessions/"), "/archive/preview")
	if req.Method == http.MethodGet {
		sp, err := s.scratchpad.Get(id)
		if err != nil {
			captureArchiveError(res, req, err)
			return
		}
		writeJSON(res, req, 200, map[string]any{"preview": sp.ArchivePreview, "operation": sp.Operation, "persisted": sp.ArchivePreview != nil, "scratchpad": sp})
		return
	}
	var body struct {
		AutoCommit bool `json:"commit_after_preview"`
	}
	if req.Body != nil && req.ContentLength != 0 {
		if err := decodeJSONBody(req, &body); err != nil {
			writeError(res, req, 400, "thoughtflow.capture.invalid_request", err.Error())
			return
		}
	}
	if strategy := req.URL.Query().Get("strategy"); strategy != "" {
		if _, err := s.scratchpadSvc.SetArchiveStrategy(id, scratchpad.ArchiveStrategy(strategy), ""); err != nil {
			captureArchiveError(res, req, err)
			return
		}
	}
	sp, err := s.scratchpadSvc.BeginPreview(id, body.AutoCommit)
	if err != nil {
		captureArchiveError(res, req, err)
		return
	}
	if sp.Operation.State == "preparing" || sp.Operation.State == "saving" || (sp.Operation.State == "ready" && sp.Operation.AutoCommit) {
		if err = s.startCaptureArchive(sp); err != nil {
			captureArchiveError(res, req, err)
			return
		}
	}
	sp, err = s.scratchpad.Get(id)
	if err != nil {
		captureArchiveError(res, req, err)
		return
	}
	status := http.StatusOK
	if sp.Operation != nil && (sp.Operation.State == "preparing" || sp.Operation.State == "saving") {
		status = http.StatusAccepted
	}
	writeJSON(res, req, status, map[string]any{"preview": sp.ArchivePreview, "operation": sp.Operation, "persisted": sp.ArchivePreview != nil, "scratchpad": sp})
}

// handleSessionArchive lands a scratchpad as a real thought. The
// routing decision (new / update_thought / supplement) is read
// from the scratchpad; the request body may override with
// {strategy, thought_id} for the menu-driven path. The handler
// always runs the preview-equivalent validations first: an
// update_thought / supplement request with no SourceThoughtID
// returns 400. A persisted preview and explicit confirmation are
// both required so the server, not only the UI, enforces the archive gate.
//
//	POST /api/capture/sessions/{id}/archive
//	body: {strategy?, thought_id?, confirmed:true}
func (s *Service) handleSessionArchive(ctx context.Context, res http.ResponseWriter, req *http.Request) {
	if s.scratchpadSvc == nil {
		writeError(res, req, http.StatusServiceUnavailable, "thoughtflow.capture.scratchpad.unavailable", "scratchpad service is not ready")
		return
	}
	sessionID := strings.TrimSpace(pathID(req.URL.Path, "/api/capture/sessions/"))
	sessionID = strings.TrimSuffix(sessionID, "/archive")
	if sessionID == "" {
		writeError(res, req, http.StatusBadRequest, "thoughtflow.capture.scratchpad.invalid_session", "session_id is required")
		return
	}
	rawBody, err := io.ReadAll(io.LimitReader(req.Body, 1<<20))
	if err != nil {
		writeError(res, req, http.StatusBadRequest, "thoughtflow.capture.invalid_request", err.Error())
		return
	}
	var body struct {
		Strategy  scratchpad.ArchiveStrategy `json:"strategy"`
		ThoughtID string                     `json:"thought_id"`
		Confirmed bool                       `json:"confirmed"`
	}
	if len(rawBody) > 0 {
		if err := json.Unmarshal(rawBody, &body); err != nil {
			writeError(res, req, http.StatusBadRequest, "thoughtflow.capture.invalid_json", err.Error())
			return
		}
	}
	if !body.Confirmed {
		writeError(res, req, http.StatusBadRequest, "thoughtflow.archive.confirmation_required", "confirmed=true is required")
		return
	}
	if s.scratchpad == nil {
		writeError(res, req, http.StatusServiceUnavailable, "thoughtflow.capture.scratchpad.unavailable", "scratchpad store is not ready")
		return
	}
	staged, err := s.scratchpad.Get(sessionID)
	if err != nil {
		writeError(res, req, http.StatusBadRequest, "thoughtflow.capture.scratchpad.invalid_session", err.Error())
		return
	}
	if staged.ArchivePreview == nil {
		writeError(res, req, http.StatusConflict, "thoughtflow.archive.preview_required", "archive preview is required")
		return
	}
	if body.Strategy != "" && body.Strategy != staged.ArchivePreview.Strategy {
		captureArchiveError(res, req, capturebiz.ErrArchivePreviewStale)
		return
	}
	if body.ThoughtID != "" && body.ThoughtID != staged.ArchivePreview.ThoughtID && body.ThoughtID != staged.SourceThoughtID {
		captureArchiveError(res, req, capturebiz.ErrArchivePreviewStale)
		return
	}
	result, err := s.scratchpadSvc.Commit(ctx, sessionID)
	if err != nil {
		if errors.Is(err, capturebiz.ErrDiffRequired) {
			writeError(res, req, http.StatusBadRequest, "thoughtflow.capture.diff_required", err.Error())
			return
		}
		if errors.Is(err, capturebiz.ErrAlreadyCommitted) {
			writeError(res, req, http.StatusConflict, "thoughtflow.capture.already_committed", err.Error())
			return
		}
		if errors.Is(err, capturebiz.ErrRefining) {
			writeError(res, req, http.StatusConflict, "thoughtflow.capture.refining", err.Error())
			return
		}
		if errors.Is(err, capturebiz.ErrLocked) {
			writeError(res, req, http.StatusConflict, "thoughtflow.capture.locked", err.Error())
			return
		}
		if errors.Is(err, capturebiz.ErrArchivePreviewRequired) {
			writeError(res, req, http.StatusConflict, "thoughtflow.archive.preview_required", err.Error())
			return
		}
		if errors.Is(err, capturebiz.ErrArchivePreviewStale) {
			writeError(res, req, http.StatusConflict, "thoughtflow.archive.preview_stale", err.Error())
			return
		}
		if errors.Is(err, capturebiz.ErrArchiveFormatInvalid) {
			writeError(res, req, http.StatusConflict, "thoughtflow.archive.format_invalid", err.Error())
			return
		}
		// Capture-side validation (empty content / invalid command)
		// surfaces as 400; everything else is 500.
		if strings.Contains(err.Error(), "is required") || strings.Contains(err.Error(), "is empty") {
			writeError(res, req, http.StatusBadRequest, "thoughtflow.capture.invalid_request", err.Error())
			return
		}
		writeError(res, req, http.StatusInternalServerError, "thoughtflow.capture.commit_failed", err.Error())
		return
	}
	writeJSON(res, req, http.StatusOK, result)
}

// handleReopenSession is the "从已归档 Thought 重新整理" entry
// point (PRD §3.1.1). It seeds a brand-new scratchpad from the
// existing thought's metadata and returns the new session id;
// the front end then reuses the normal capture flow to chat
// against the seeded context.
//
// The default archive strategy is "update_thought" so a subsequent
// archive saves back to the source thought file. The user can switch
// to "supplement" / "new" via /api/capture/sessions/{new_id}/strategy
// before committing.
//
//	POST /api/thoughts/{id}/reopen-session
//	body: {session_id?: string}
func (s *Service) handleReopenSession(ctx context.Context, res http.ResponseWriter, req *http.Request) {
	if s.scratchpadSvc == nil {
		writeError(res, req, http.StatusServiceUnavailable, "thoughtflow.capture.scratchpad.unavailable", "scratchpad service is not ready")
		return
	}
	thoughtID := strings.TrimSpace(pathID(req.URL.Path, "/api/thoughts/"))
	thoughtID = strings.TrimSuffix(thoughtID, "/reopen-session")
	if thoughtID == "" || strings.Contains(thoughtID, "/") {
		writeError(res, req, http.StatusBadRequest, "thoughtflow.capture.invalid_request", "thought id is required")
		return
	}
	rawBody, _ := io.ReadAll(io.LimitReader(req.Body, 1<<20))
	var body struct {
		SessionID string `json:"session_id"`
	}
	if len(rawBody) > 0 {
		if err := json.Unmarshal(rawBody, &body); err != nil {
			writeError(res, req, http.StatusBadRequest, "thoughtflow.capture.invalid_json", err.Error())
			return
		}
	}
	sp, err := s.scratchpadSvc.ReopenFromThought(ctx, thoughtID, body.SessionID)
	if err != nil {
		if strings.Contains(err.Error(), "source thought not found") {
			writeError(res, req, http.StatusNotFound, "thoughtflow.capture.thought_not_found", err.Error())
			return
		}
		if errors.Is(err, capturebiz.ErrScratchpadUnavailable) {
			writeError(res, req, http.StatusServiceUnavailable, "thoughtflow.capture.scratchpad.unavailable", err.Error())
			return
		}
		writeError(res, req, http.StatusInternalServerError, "thoughtflow.capture.reopen_failed", err.Error())
		return
	}
	writeJSON(res, req, http.StatusOK, map[string]any{
		"session_id": sp.SessionID,
		"scratchpad": sp,
	})
}

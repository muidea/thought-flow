package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"log/slog"
	"math"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/openai/openai-go"
	"github.com/openai/openai-go/option"
	"github.com/openai/openai-go/responses"
	"github.com/openai/openai-go/shared"

	"thoughtflow/internal/pkg/appconfig"
	"thoughtflow/internal/pkg/documentprofile"
	"thoughtflow/internal/pkg/models"
	"thoughtflow/internal/pkg/observability"
)

const localEmbeddingModel = "local-hash-embedding-v1"
const openAIMaxAttempts = 3

type RefineRequest struct {
	Thought models.Thought
	Content models.ThoughtContent
}

type EmbedRequest struct {
	ThoughtID string
	Text      string
}

type SynthesisRequest struct {
	ThoughtIDs  []string
	Goal        string
	Format      string
	Snapshots   []models.ThoughtSnapshot
	SourceLinks []string
}

// ExpandRequest is the post-refine expansion input. The expander
// passes the refined thought, its current content, and the LLM-side
// signals (summary / key points / ai tags) so the LLM can produce a
// self-contained "处理思路与方案" without re-reading the entire
// content body. This is intentionally narrower than RefineRequest —
// the plan does not need the full Content struct.
type ExpandRequest struct {
	Thought models.Thought
	Content models.ThoughtContent
	Summary string
	Tags    []string
}

// ExpandResult is the expansion plan as the LLM returned it. The
// caller persists Result.Plan to the thought's expansion_plan front
// matter and shows it under "处理思路与方案" in the UI.
type ExpandResult struct {
	Plan        string
	Model       string
	GeneratedAt time.Time
}

type CaptureContextMessage struct {
	Role string
	Text string
}

type CaptureContextRequest struct {
	PendingArchive    bool
	SessionID         string
	Content           string
	Messages          []CaptureContextMessage
	Existing          CaptureContextResult
	AvailableProfiles []documentprofile.DocumentProfileDescriptor
	ExistingProfile   *models.DocumentProfileRef
}

type CaptureContextResult struct {
	CandidateProfileKind    string                `json:"candidate_profile_kind,omitempty"`
	Issues                  []models.CaptureIssue `json:"issues"`
	ProfileContractHash     string                `json:"profile_contract_hash"`
	AssistantReply          string                `json:"assistant_reply"`
	Topic                   string                `json:"topic"`
	Goal                    string                `json:"goal"`
	ConfirmedFacts          []string              `json:"confirmed_facts"`
	OpenQuestions           []string              `json:"open_questions"`
	Conflicts               []string              `json:"conflicts"`
	CandidateTitle          string                `json:"candidate_title"`
	CandidateTags           []string              `json:"candidate_tags"`
	CandidateSummary        string                `json:"candidate_summary"`
	CandidateBody           string                `json:"candidate_body"`
	SourceLinks             []string              `json:"source_links"`
	RelatedThoughtIDs       []string              `json:"related_thought_ids"`
	SuggestedTopicIDs       []string              `json:"suggested_topic_ids"`
	ArchiveIntent           string                `json:"archive_intent"`
	ArchiveStrategy         string                `json:"archive_strategy"`
	CandidateDocumentFamily string                `json:"candidate_document_family"`
	CandidateProfileID      string                `json:"candidate_profile_id"`
	CandidateProfileVersion int                   `json:"candidate_profile_version"`
	ProfileConfidence       int                   `json:"profile_confidence"`
	ProfileMatchReason      string                `json:"profile_match_reason"`
	ProfileExplicit         bool                  `json:"profile_explicit"`
	DocumentParameters      map[string]string     `json:"document_parameters"`
	MissingProfileInputs    []string              `json:"missing_profile_inputs"`
	ArchiveReadiness        string                `json:"archive_readiness"`
	Model                   string                `json:"model,omitempty"`
	GeneratedAt             time.Time             `json:"generated_at"`
}

type RefineProvider interface {
	Refine(ctx context.Context, req RefineRequest) (models.ThoughtRefinement, error)
}

type EmbeddingProvider interface {
	Embed(ctx context.Context, req EmbedRequest) (models.EmbeddingRecord, error)
}

type WeaveProvider interface {
	Weave(ctx context.Context, req models.TopicWeaveRequest) (models.TopicWeaveResult, error)
}

type SynthesisProvider interface {
	Synthesize(ctx context.Context, req SynthesisRequest) (models.SynthesisDraft, error)
}

type ExpandProvider interface {
	Expand(ctx context.Context, req ExpandRequest) (ExpandResult, error)
}

type CaptureContextProvider interface {
	BuildCaptureContext(ctx context.Context, req CaptureContextRequest) (CaptureContextResult, error)
}

type DocumentSourceContext struct {
	Title       string
	Summary     string
	Body        string
	Facts       []string
	Questions   []string
	Conflicts   []string
	SourceLinks []string
	Assumptions []string
}

type DocumentGenerationRequest struct {
	UnapprovedDraft bool   `json:"unapproved_draft,omitempty"`
	Purpose         string `json:"purpose,omitempty"`
	SharedPrefix    string `json:"shared_prefix,omitempty"`
	Profile         documentprofile.DocumentProfile
	Parameters      map[string]string
	Context         DocumentSourceContext
	PreviousDraft   *models.DocumentDraft
	RepairIssues    []models.ValidationIssue
}

type DocumentGenerationProvider interface {
	GenerateDocument(ctx context.Context, req DocumentGenerationRequest) (models.DocumentDraft, error)
}

type Provider interface {
	RefineProvider
	EmbeddingProvider
	WeaveProvider
	SynthesisProvider
}

// ProviderError is the wire-stable error contract every caller
// (refiner service, expander service, search/topic services, tests)
// keys off. Migration to openai-go keeps Code values, StatusCode
// passthrough, and Retryable semantics identical so the public
// surface is preserved.
type ProviderError struct {
	Code       string
	StatusCode int
	Message    string
	Retryable  bool
	// AutoRetry is separate from retryability: generation with unknown outcome must not replay.
	AutoRetry           bool
	RequestID           string
	GatewayCode         string
	FailureClass        string
	GatewayRetryable    *bool
	Feature             string
	UnsupportedFeatures []string
	Reason              string
	Field               string
	ResponseShape       string
	ResponseBytes       int
	ResponseHash        string
	JSONOffset          int64
}

func (e ProviderError) Error() string {
	message := e.Message
	for _, field := range [][2]string{{"request_id", e.RequestID}, {"gateway_code", e.GatewayCode}, {"failure_class", e.FailureClass}} {
		if field[1] != "" {
			message += "; " + field[0] + "=" + field[1]
		}
	}
	if e.Feature != "" {
		message += "; feature=" + e.Feature
	}
	if len(e.UnsupportedFeatures) > 0 {
		message += "; unsupported_features=" + strings.Join(e.UnsupportedFeatures, ", ")
	}
	if e.Reason != "" {
		message += "; reason=" + e.Reason
	}
	if e.Field != "" {
		message += "; field=" + e.Field
	}
	if e.ResponseShape != "" {
		message += fmt.Sprintf("; response_shape=%s; response_bytes=%d; response_hash=%s", e.ResponseShape, e.ResponseBytes, e.ResponseHash)
	}
	if e.JSONOffset > 0 {
		message += fmt.Sprintf("; json_offset=%d", e.JSONOffset)
	}
	if e.StatusCode > 0 {
		return fmt.Sprintf("%s: status %d: %s", e.Code, e.StatusCode, message)
	}
	return fmt.Sprintf("%s: %s", e.Code, message)
}

type LocalRefineProvider struct{}

func NewLocalRefineProvider() *LocalRefineProvider {
	return &LocalRefineProvider{}
}

func NewRefineProvider(cfg appconfig.LLMConfig, embeddingCfg appconfig.EmbeddingConfig) RefineProvider {
	if strings.TrimSpace(cfg.APIKey) == "" {
		return observedRefineProvider{next: NewLocalRefineProvider()}
	}
	return observedRefineProvider{next: NewOpenAICompatibleProvider(cfg, embeddingCfg)}
}

func NewEmbeddingProvider(cfg appconfig.EmbeddingConfig) EmbeddingProvider {
	if strings.TrimSpace(cfg.APIKey) == "" {
		return observedEmbeddingProvider{next: NewLocalRefineProvider()}
	}
	return observedEmbeddingProvider{next: NewOpenAICompatibleEmbeddingProvider(cfg)}
}

func NewWeaveProvider(cfg appconfig.LLMConfig) WeaveProvider {
	if strings.TrimSpace(cfg.APIKey) == "" {
		return observedWeaveProvider{next: NewLocalRefineProvider()}
	}
	return observedWeaveProvider{next: NewOpenAICompatibleProvider(cfg, appconfig.EmbeddingConfig{})}
}

func NewSynthesisProvider(cfg appconfig.LLMConfig) SynthesisProvider {
	if strings.TrimSpace(cfg.APIKey) == "" {
		return observedSynthesisProvider{next: NewLocalRefineProvider()}
	}
	return observedSynthesisProvider{next: NewOpenAICompatibleProvider(cfg, appconfig.EmbeddingConfig{})}
}

func NewExpandProvider(cfg appconfig.LLMConfig) ExpandProvider {
	if strings.TrimSpace(cfg.APIKey) == "" {
		return observedExpandProvider{next: NewLocalRefineProvider()}
	}
	return observedExpandProvider{next: NewOpenAICompatibleProvider(cfg, appconfig.EmbeddingConfig{})}
}

func NewCaptureContextProvider(cfg appconfig.LLMConfig) CaptureContextProvider {
	if strings.TrimSpace(cfg.APIKey) == "" {
		return observedCaptureContextProvider{next: NewLocalRefineProvider()}
	}
	return observedCaptureContextProvider{next: NewOpenAICompatibleProvider(cfg, appconfig.EmbeddingConfig{})}
}

func NewDocumentGenerationProvider(cfg appconfig.LLMConfig) DocumentGenerationProvider {
	if strings.TrimSpace(cfg.APIKey) == "" {
		return NewLocalRefineProvider()
	}
	return NewOpenAICompatibleProvider(cfg, appconfig.EmbeddingConfig{})
}

type observedRefineProvider struct {
	next RefineProvider
}

func (p observedRefineProvider) Refine(ctx context.Context, req RefineRequest) (models.ThoughtRefinement, error) {
	observability.IncrementAIRequest()
	return p.next.Refine(ctx, req)
}

type observedEmbeddingProvider struct {
	next EmbeddingProvider
}

func (p observedEmbeddingProvider) Embed(ctx context.Context, req EmbedRequest) (models.EmbeddingRecord, error) {
	observability.IncrementAIRequest()
	return p.next.Embed(ctx, req)
}

type observedWeaveProvider struct {
	next WeaveProvider
}

func (p observedWeaveProvider) Weave(ctx context.Context, req models.TopicWeaveRequest) (models.TopicWeaveResult, error) {
	observability.IncrementAIRequest()
	return p.next.Weave(ctx, req)
}

type observedSynthesisProvider struct {
	next SynthesisProvider
}

func (p observedSynthesisProvider) Synthesize(ctx context.Context, req SynthesisRequest) (models.SynthesisDraft, error) {
	observability.IncrementAIRequest()
	return p.next.Synthesize(ctx, req)
}

type observedExpandProvider struct {
	next ExpandProvider
}

func (p observedExpandProvider) Expand(ctx context.Context, req ExpandRequest) (ExpandResult, error) {
	observability.IncrementAIRequest()
	return p.next.Expand(ctx, req)
}

type observedCaptureContextProvider struct {
	next CaptureContextProvider
}

func (p observedCaptureContextProvider) BuildCaptureContext(ctx context.Context, req CaptureContextRequest) (CaptureContextResult, error) {
	observability.IncrementAIRequest()
	return p.next.BuildCaptureContext(ctx, req)
}

func (p *LocalRefineProvider) Refine(ctx context.Context, req RefineRequest) (models.ThoughtRefinement, error) {
	_ = ctx
	text := RefinementText(req.Thought, req.Content)
	return models.ThoughtRefinement{
		ThoughtID:   req.Thought.ID,
		Status:      models.RefineStatusRefined,
		Summary:     summarize(text),
		KeyPoints:   keyPoints(text),
		AITags:      inferTags(text),
		Model:       "local-rule",
		InputHash:   models.ContentHash(text),
		GeneratedAt: time.Now().UTC(),
	}, nil
}

func (p *LocalRefineProvider) Embed(ctx context.Context, req EmbedRequest) (models.EmbeddingRecord, error) {
	_ = ctx
	vector := localEmbedding(req.Text, 64)
	return models.EmbeddingRecord{
		ThoughtID:   req.ThoughtID,
		Model:       localEmbeddingModel,
		Dimension:   len(vector),
		Vector:      vector,
		ContentHash: models.ContentHash(req.Text),
		CreatedAt:   time.Now().UTC(),
	}, nil
}

func (p *LocalRefineProvider) Weave(ctx context.Context, req models.TopicWeaveRequest) (models.TopicWeaveResult, error) {
	_ = ctx
	document := strings.TrimRight(req.CurrentDocument, "\n")
	if document == "" {
		document = localInitialTopicDocument(req.Topic)
	}
	if strings.Contains(document, req.SourceLink) {
		return models.TopicWeaveResult{Document: document, Model: "local-rule", Strategy: "already-linked"}, nil
	}
	section := localThoughtSection(req, chooseOutlineSection(req))
	if target := chooseOutlineSection(req); target != "" {
		document = insertIntoOutlineSection(document, target, section)
	} else {
		document = strings.TrimRight(document, "\n") + "\n\n" + section
	}
	return models.TopicWeaveResult{Document: strings.TrimRight(document, "\n") + "\n", Model: "local-rule", Strategy: "outline-insert"}, nil
}

func (p *LocalRefineProvider) Synthesize(ctx context.Context, req SynthesisRequest) (models.SynthesisDraft, error) {
	_ = ctx
	contentParts := []string{}
	for _, snapshot := range req.Snapshots {
		title := firstNonEmpty(snapshot.Thought.DisplayTitle, snapshot.Thought.UserTitle, snapshot.Thought.ExtractedTitle, snapshot.Thought.ID)
		body := firstNonEmpty(snapshot.Thought.Summary, snapshot.Content.AINotes, snapshot.Content.ExtractedContent, snapshot.Content.Original)
		contentParts = append(contentParts, "## "+title+"\n\n"+body)
	}
	format := firstNonEmpty(req.Format, "summary")
	goal := firstNonEmpty(req.Goal, "Synthesize selected thoughts")
	now := time.Now().UTC()
	return models.SynthesisDraft{
		ID:          models.NewJobID("synthesis", now),
		ThoughtIDs:  req.ThoughtIDs,
		Goal:        goal,
		Format:      format,
		Content:     ensureSynthesisSourceLinks("# "+goal+"\n\n"+strings.Join(contentParts, "\n\n"), req.SourceLinks),
		SourceLinks: req.SourceLinks,
		Model:       "local-rule",
		Status:      "draft",
		CreatedAt:   now,
		UpdatedAt:   now,
	}, nil
}

// Expand returns a best-effort local expansion plan built from the
// summary, key points, and original content. The result is good
// enough to populate the "处理思路与方案" section when no LLM is
// configured; the LLM path is the production path and is expected
// to overwrite this.
func (p *LocalRefineProvider) Expand(ctx context.Context, req ExpandRequest) (ExpandResult, error) {
	_ = ctx
	title := firstNonEmpty(req.Thought.UserTitle, req.Thought.ExtractedTitle, req.Thought.ID)
	summary := firstNonEmpty(req.Summary, req.Thought.Summary)
	body := primaryThoughtText(req.Content)
	var plan strings.Builder
	plan.WriteString("## 背景与现状分析\n\n")
	if summary != "" {
		plan.WriteString(summary)
		plan.WriteString("\n\n")
	} else {
		plan.WriteString("基于标题「")
		plan.WriteString(title)
		plan.WriteString("」补全背景：用户提交了一条碎片笔记，需要进一步梳理思路和落地步骤。\n\n")
	}
	if body != "" {
		plan.WriteString("笔记原文要点：\n\n")
		plan.WriteString("- ")
		plan.WriteString(strings.Join(strings.Fields(strings.SplitN(body, "\n", 2)[0]), " "))
		plan.WriteString("\n\n")
	}
	plan.WriteString("## 可能的处理方向\n\n")
	for _, tag := range req.Tags {
		plan.WriteString("- 围绕「")
		plan.WriteString(tag)
		plan.WriteString("」延伸出一个具体的下一步动作\n")
	}
	if len(req.Tags) == 0 {
		plan.WriteString("- 列出 3 个最直接的下一步动作\n")
	}
	plan.WriteString("\n## 推荐的具体步骤\n\n1. 复述本笔记的目标\n2. 关联 1-2 条已有 Thought（搜索 hybrid 模式）\n3. 写入专题并触发 weave\n\n## 关键注意事项\n\n- 涉及 URL 时走 Jina reader 抓取\n- 专题判定阈值默认 0.75，near-miss 阈值 0.55\n- 锁与 refiner 共享，避免与正在 refine 的 Thought 互踩\n\n## 延伸阅读建议\n\n- 现有的相关专题文档\n- 与本笔记同类型的前置笔记")
	return ExpandResult{Plan: plan.String(), Model: "local-rule", GeneratedAt: time.Now().UTC()}, nil
}

func (p *LocalRefineProvider) BuildCaptureContext(ctx context.Context, req CaptureContextRequest) (CaptureContextResult, error) {
	_ = ctx
	text := strings.TrimSpace(req.Content)
	if text == "" {
		for _, msg := range req.Messages {
			if strings.TrimSpace(msg.Role) != "user" {
				continue
			}
			msgText := strings.TrimSpace(msg.Text)
			if msgText == "" {
				continue
			}
			if text != "" {
				text += "\n\n"
			}
			text += msgText
		}
	}
	if text == "" {
		return CaptureContextResult{}, errors.New("capture context content is empty")
	}
	title := firstLine(text)
	if title == "" {
		title = req.SessionID
	}
	descriptor, confidence, explicit, reason := selectLocalProfile(req, text)
	return CaptureContextResult{
		Topic:                   firstNonEmpty(req.Existing.Topic, title),
		Goal:                    firstNonEmpty(req.Existing.Goal, deriveLocalCaptureGoal(text)),
		ConfirmedFacts:          normalizeList(append(req.Existing.ConfirmedFacts, title)),
		OpenQuestions:           normalizeList(localQuestions(text)),
		Conflicts:               normalizeList(append(req.Existing.Conflicts, localConflicts(text)...)),
		CandidateTitle:          firstNonEmpty(req.Existing.CandidateTitle, title),
		CandidateTags:           normalizeList(append(req.Existing.CandidateTags, inferTags(text)...)),
		AssistantReply:          "当前未配置对话模型；以下仅整理你提供的内容，不代表完成调研。\n\n" + buildLocalCaptureSummary(text),
		CandidateSummary:        buildLocalCaptureSummary(text),
		CandidateBody:           text,
		SourceLinks:             normalizeList(append(req.Existing.SourceLinks, localURLs(text)...)),
		RelatedThoughtIDs:       normalizeList(req.Existing.RelatedThoughtIDs),
		SuggestedTopicIDs:       normalizeList(req.Existing.SuggestedTopicIDs),
		ArchiveIntent:           firstNonEmpty(req.Existing.ArchiveIntent, "none"),
		ArchiveStrategy:         firstNonEmpty(req.Existing.ArchiveStrategy, "new"),
		CandidateDocumentFamily: firstNonEmpty(descriptor.Family, req.Existing.CandidateDocumentFamily, models.DocumentFamilyNote),
		CandidateProfileID:      firstNonEmpty(descriptor.ID, req.Existing.CandidateProfileID, models.DocumentProfileBuiltinNote),
		CandidateProfileKind:    descriptor.OutputKind,
		ProfileContractHash:     descriptor.ContractHash,
		CandidateProfileVersion: firstNonZero(descriptor.Version, req.Existing.CandidateProfileVersion, 1),
		ProfileConfidence:       firstNonZero(confidence, req.Existing.ProfileConfidence, 50),
		ProfileMatchReason:      firstNonEmpty(reason, req.Existing.ProfileMatchReason, "default note profile"),
		ProfileExplicit:         explicit || req.Existing.ProfileExplicit,
		DocumentParameters:      cloneStringMap(req.Existing.DocumentParameters),
		MissingProfileInputs:    normalizeList(req.Existing.MissingProfileInputs),
		// The local provider has no pending model turn. When it found no explicit
		// blocker, the deterministic projection is ready for the user's preview;
		// preserve an existing diverging/converging decision when one is present.
		ArchiveReadiness: firstNonEmpty(req.Existing.ArchiveReadiness, "ready"),
		Model:            "local-rule",
		GeneratedAt:      time.Now().UTC(),
	}, nil
}

func (p *LocalRefineProvider) GenerateDocument(ctx context.Context, req DocumentGenerationRequest) (models.DocumentDraft, error) {
	if req.Purpose == "engineering-design-v1" {
		return models.DocumentDraft{}, errors.New("engineering design requires a configured generation provider; local filler is unavailable")
	}
	_ = ctx
	base := firstNonEmpty(req.Context.Body, req.Context.Summary, strings.Join(req.Context.Facts, "\n"))
	if strings.TrimSpace(base) == "" {
		return models.DocumentDraft{}, errors.New("document generation context is empty")
	}
	draft := models.DocumentDraft{
		Title:    firstNonEmpty(req.Context.Title, req.Profile.Name),
		Summary:  firstNonEmpty(req.Context.Summary, firstLine(base)),
		Sections: map[string]models.DocumentSection{},
	}
	for _, section := range req.Profile.Sections {
		content := localDocumentSection(section.Key, base, req)
		draft.Sections[section.Key] = models.DocumentSection{Content: content}
	}
	for idx, link := range normalizeList(req.Context.SourceLinks) {
		draft.References = append(draft.References, models.DocumentReference{ID: fmt.Sprintf("S%d", idx+1), SourceLink: link})
	}
	return draft, nil
}

func selectLocalProfile(req CaptureContextRequest, text string) (documentprofile.DocumentProfileDescriptor, int, bool, string) {
	text = strings.ToLower(strings.TrimSpace(text))
	if req.Existing.ProfileExplicit && req.Existing.CandidateProfileID != "" {
		for _, descriptor := range req.AvailableProfiles {
			if descriptor.ID == req.Existing.CandidateProfileID {
				return descriptor, 100, true, "preserved explicit profile selection"
			}
		}
	}
	if req.ExistingProfile != nil && req.ExistingProfile.ProfileID != "" {
		for _, descriptor := range req.AvailableProfiles {
			if descriptor.ID == req.ExistingProfile.ProfileID {
				return descriptor, 95, false, "inherited existing thought profile"
			}
		}
	}
	best := documentprofile.DocumentProfileDescriptor{}
	bestScore := -1
	explicit := false
	for _, descriptor := range req.AvailableProfiles {
		score := descriptor.Priority
		matched := false
		name := strings.ToLower(strings.TrimSpace(descriptor.Name))
		if name != "" && strings.Contains(text, name) {
			score += 100
			explicit = true
			matched = true
		}
		if strings.Contains(text, strings.ToLower(descriptor.ID)) {
			score += 120
			explicit = true
			matched = true
		}
		for _, phrase := range descriptor.PositiveExamples {
			if phrase = strings.ToLower(strings.TrimSpace(phrase)); phrase != "" && strings.Contains(text, phrase) {
				score += 80
				explicit = true
				matched = true
			}
		}
		for _, phrase := range descriptor.NegativeExamples {
			if phrase = strings.ToLower(strings.TrimSpace(phrase)); phrase != "" && strings.Contains(text, phrase) {
				score -= 100
			}
		}
		if descriptor.OutputKind == "document_set" {
			// Set profiles require a multi-document or engineering intent;
			// sharing the design/research family alone is insufficient.
			if !matched || containsAny(text, "单篇", "单个文档", "single document") {
				continue
			}
		}
		switch descriptor.Family {
		case models.DocumentFamilyResearch:
			if containsAny(text, "调研报告", "研究报告", "对比分析") {
				score += 70
				matched = true
			}
		case models.DocumentFamilyDesign:
			if containsAny(text, "设计文档", "技术方案", "架构设计", "rfc") {
				score += 70
				matched = true
			}
		case models.DocumentFamilyArticle:
			if containsAny(text, "写成博文", "整理成博文", "博客文章", "技术文章") {
				score += 70
				matched = true
			}
		case models.DocumentFamilyNote:
			if containsAny(text, "保存为笔记", "记录下来", "归档") {
				score += 20
				matched = true
			}
		}
		if matched && score > bestScore {
			bestScore = score
			best = descriptor
		}
	}
	if best.ID == "" {
		return documentprofile.DocumentProfileDescriptor{ID: models.DocumentProfileBuiltinNote, Version: 1, Family: models.DocumentFamilyNote}, 50, false, "default note profile"
	}
	confidence := 55
	if bestScore >= 100 {
		confidence = 95
	} else if bestScore >= 60 {
		confidence = 80
	}
	return best, confidence, explicit, "matched conversation intent to available profile"
}

func localDocumentSection(key, base string, req DocumentGenerationRequest) string {
	facts := strings.Join(normalizeList(req.Context.Facts), "\n- ")
	questions := strings.Join(normalizeList(req.Context.Questions), "\n- ")
	conflicts := strings.Join(normalizeList(req.Context.Conflicts), "\n- ")
	switch key {
	case "body":
		return base
	case "abstract", "lead":
		return firstNonEmpty(req.Context.Summary, base)
	case "background", "problem", "scope":
		return base + listSuffix("已确认信息", facts)
	case "goals":
		return firstNonEmpty(req.Parameters["goals"], req.Context.Summary, "基于当前讨论形成可执行且可验证的结果。")
	case "non_goals":
		return firstNonEmpty(req.Parameters["non_goals"], "未在当前对话中确认的扩展能力和无来源支撑的结论不纳入本次范围。")
	case "constraints", "method":
		return firstNonEmpty(req.Parameters["constraints"], "当前输出以会话中已确认的信息和可追溯来源为边界；缺失信息按显式假设处理。")
	case "findings", "proposal", "analysis":
		return base + listSuffix("关键事实", facts)
	case "alternatives":
		return "当前会话未确认其他可直接替代的完整方案。实施前应比较复杂度、兼容性、维护成本和失败恢复路径。"
	case "risks", "limitations":
		return "主要风险来自上下文不完整、假设未验证和外部依赖变化。" + listSuffix("已识别冲突", conflicts)
	case "testing":
		return "通过单元测试覆盖核心规则，通过集成测试验证主要流程，并对失败路径、兼容行为和格式合同执行回归验证。"
	case "rollout":
		return "采用分阶段发布：先验证数据兼容和只读路径，再启用写入；出现异常时停止新写入并回退到上一稳定版本。"
	case "open_questions":
		if questions == "" {
			return "当前没有阻塞归档的待决问题；后续发现的新约束通过修订流程补充。"
		}
		return "- " + questions
	case "conclusion":
		return firstNonEmpty(req.Context.Summary, base) + "\n\n建议以当前结论作为下一步执行基线，并对未验证假设继续补充来源。"
	case "example":
		return "以当前讨论为例，先明确目标和边界，再将关键判断组织为可执行步骤，最后通过验证结果修正结论。"
	default:
		return base
	}
}

func listSuffix(title, value string) string {
	if strings.TrimSpace(value) == "" {
		return ""
	}
	return "\n\n" + title + "：\n\n- " + value
}

func containsAny(value string, candidates ...string) bool {
	for _, candidate := range candidates {
		if strings.Contains(value, strings.ToLower(candidate)) {
			return true
		}
	}
	return false
}

func firstNonZero(values ...int) int {
	for _, value := range values {
		if value != 0 {
			return value
		}
	}
	return 0
}

func cloneStringMap(values map[string]string) map[string]string {
	if len(values) == 0 {
		return map[string]string{}
	}
	out := make(map[string]string, len(values))
	for key, value := range values {
		out[key] = value
	}
	return out
}

func validProfileDescriptor(profiles []documentprofile.DocumentProfileDescriptor, id string, version int) documentprofile.DocumentProfileDescriptor {
	id = strings.TrimSpace(id)
	for _, descriptor := range profiles {
		if descriptor.ID == id && (version == 0 || descriptor.Version == version) {
			return descriptor
		}
	}
	return documentprofile.DocumentProfileDescriptor{}
}

func normalizeStringMap(values map[string]string) map[string]string {
	out := map[string]string{}
	for key, value := range values {
		key = strings.TrimSpace(key)
		value = strings.TrimSpace(value)
		if key != "" && value != "" {
			out[key] = value
		}
	}
	return out
}

func normalizeArchiveReadiness(value string) string {
	switch strings.TrimSpace(value) {
	case "diverging", "converging", "ready":
		return strings.TrimSpace(value)
	default:
		return "converging"
	}
}

func clampInt(value, minValue, maxValue int) int {
	if value < minValue {
		return minValue
	}
	if value > maxValue {
		return maxValue
	}
	return value
}

// --------------------------------------------------------------------------
// openai-go SDK plumbing
// --------------------------------------------------------------------------

// OpenAICompatibleProvider backs every LLM-backed chat path (Refine,
// Weave, Synthesize, Expand) and, when configured, also Embedding
// via the embedded provider. The struct now holds a typed
// *openai.Client; the previous hand-rolled http.Client + JSON marshal
// + retry loop is gone.
type OpenAICompatibleProvider struct {
	client            *openai.Client
	baseURL           string
	chatModel         string
	embeddingProvider EmbeddingProvider
	prompts           promptFiles
	jsonFormat        jsonFormatCapabilityKey
	requestTimeout    time.Duration
}

type OpenAICompatibleEmbeddingProvider struct {
	client *openai.Client
	model  string
}

// newOpenAITransport clones http.DefaultTransport and lifts every
// per-leg timeout to `cfg.Timeout`. The SDK has no per-request
// timeout equivalent of Transport.ResponseHeaderTimeout, so without
// this a slow LLM cold-start would still be killed by Go's
// 0-default ResponseHeaderTimeout long before Client.Timeout fires.
// The wrapping RoundTripper also caps the response body at 4 MiB
// (matching the old postOpenAICompatibleJSON behaviour) so a runaway
// LLM cannot OOM the process.
func newOpenAITransport(timeout time.Duration) http.RoundTripper {
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		base = &http.Transport{}
	}
	tr := base.Clone()
	if timeout > 0 {
		tr.ResponseHeaderTimeout = timeout
		tr.TLSHandshakeTimeout = 30 * time.Second
		tr.ExpectContinueTimeout = 10 * time.Second
	}
	return &limitsBodyTransport{inner: tr, maxBytes: maxResponsesBytes}
}

// limitsBodyTransport rejects overflow instead of turning it into a successful
// EOF: a completed SSE event followed by excess bytes must not appear complete.
type limitsBodyTransport struct {
	inner    http.RoundTripper
	maxBytes int64
}

func (t *limitsBodyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.inner.RoundTrip(req)
	if err != nil || resp == nil || resp.Body == nil {
		return resp, err
	}
	resp.Body = &boundedResponseBody{ReadCloser: resp.Body, remaining: t.maxBytes}
	if resp.StatusCode >= 400 {
		// Authentication and parameter failures stay terminal even when an
		// intermediary incorrectly asks the SDK to retry them.
		if resp.StatusCode < 500 && resp.StatusCode != http.StatusRequestTimeout &&
			resp.StatusCode != http.StatusConflict && resp.StatusCode != http.StatusTooManyRequests {
			resp.Header.Set("X-Should-Retry", "false")
		}
		// Inspect deterministic conversion failures before the SDK's retry loop,
		// including providers that incorrectly return 5xx or request a retry.
		raw, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if readErr != nil {
			return nil, readErr
		}
		resp.Body = io.NopCloser(bytes.NewReader(raw))
		var envelope struct {
			Error conversionErrorDetails `json:"error"`
		}
		if json.Unmarshal(raw, &envelope) == nil && envelope.Error.unsupported() {
			resp.Header.Set("X-Should-Retry", "false")
		}
	}
	return resp, nil
}

// openAICompatibleBaseURL accepts either a bare base ("https://api.openai.com")
// or one with the /v1 suffix already present ("https://proxy.example.com/v1")
// and returns a base URL suitable for option.WithBaseURL. The openai-go
// SDK does NOT auto-prepend /v1, so the canonical form is "<base>/v1"
// unless /v1 is already there.
func openAICompatibleBaseURL(raw string) string {
	base := strings.TrimRight(strings.TrimSpace(raw), "/")
	if base == "" {
		return "https://api.openai.com/v1"
	}
	if strings.HasSuffix(strings.ToLower(base), "/v1") {
		return base
	}
	return base + "/v1"
}

func newOpenAIClient(cfg appconfig.LLMConfig) *openai.Client {
	opts := []option.RequestOption{
		option.WithAPIKey(strings.TrimSpace(cfg.APIKey)),
		option.WithBaseURL(openAICompatibleBaseURL(cfg.BaseURL)),
		option.WithHTTPClient(&http.Client{
			Timeout:   cfg.Timeout,
			Transport: newOpenAITransport(cfg.Timeout),
		}),
		// Generation is not idempotent; only the operation policy may replay it.
		option.WithMaxRetries(0),
	}
	client := openai.NewClient(opts...)
	return &client
}

func newEmbeddingClient(cfg appconfig.EmbeddingConfig) *openai.Client {
	opts := []option.RequestOption{
		option.WithAPIKey(strings.TrimSpace(cfg.APIKey)),
		option.WithBaseURL(openAICompatibleBaseURL(cfg.BaseURL)),
		option.WithHTTPClient(&http.Client{
			Timeout:   cfg.Timeout,
			Transport: newOpenAITransport(cfg.Timeout),
		}),
		option.WithMaxRetries(2),
	}
	client := openai.NewClient(opts...)
	return &client
}

func NewOpenAICompatibleProvider(cfg appconfig.LLMConfig, embeddingCfg appconfig.EmbeddingConfig) *OpenAICompatibleProvider {
	chatModel := firstNonEmpty(cfg.ChatModel, "gpt-4o-mini")
	var embeddingProvider EmbeddingProvider
	if strings.TrimSpace(embeddingCfg.APIKey) != "" {
		embeddingProvider = NewOpenAICompatibleEmbeddingProvider(embeddingCfg)
	}
	return &OpenAICompatibleProvider{
		client:            newOpenAIClient(cfg),
		baseURL:           openAICompatibleBaseURL(cfg.BaseURL),
		chatModel:         chatModel,
		jsonFormat:        jsonFormatKey(cfg, chatModel),
		requestTimeout:    generationTimeout(cfg.Timeout),
		embeddingProvider: embeddingProvider,
		prompts: promptFiles{
			captureContextSystemPath: cfg.Prompts.CaptureContextSystemPath,
		},
	}
}

func NewOpenAICompatibleEmbeddingProvider(cfg appconfig.EmbeddingConfig) *OpenAICompatibleEmbeddingProvider {
	model := firstNonEmpty(cfg.Model, "text-embedding-3-small")
	return &OpenAICompatibleEmbeddingProvider{
		client: newEmbeddingClient(cfg),
		model:  model,
	}
}

// responseCompletion runs a non-streaming Responses request with explicit
// system/user input. All generation shares executeGeneration's no-replay policy.
type jsonSchemaFormat struct {
	Name   string
	Schema map[string]any
	Strict bool
}

func (p *OpenAICompatibleProvider) responseCompletion(ctx context.Context, systemPrompt string, userPrompt string, temperature float64) (string, error) {
	return p.responseCompletionWithFormat(ctx, systemPrompt, userPrompt, temperature, false)
}

func (p *OpenAICompatibleProvider) responseCompletionJSON(ctx context.Context, systemPrompt string, userPrompt string, temperature float64) (string, bool, error) {
	return p.responseCompletionMessagesJSON(ctx, systemPrompt, []string{userPrompt}, temperature)
}

func (p *OpenAICompatibleProvider) responseCompletionJSONSchema(ctx context.Context, systemPrompt string, userPrompt string, temperature float64, schema jsonSchemaFormat) (string, bool, error) {
	return p.responseCompletionMessagesJSONSchema(ctx, systemPrompt, []string{userPrompt}, temperature, schema)
}

func (p *OpenAICompatibleProvider) plainTextJSONFallback(ctx context.Context, systemPrompt string, userMessages []string, temperature float64) (string, bool, error) {
	content, err := p.responseCompletionMessagesWithSchema(ctx, systemPrompt, userMessages, temperature, nil, false)
	if err != nil && ctxError(err) == nil {
		var failure ProviderError
		if errors.As(err, &failure) {
			if failure.Code == "thoughtflow.ai.conversion_unsupported" || failure.Code == "thoughtflow.ai.http_status" {
				return "", true, failure
			}
			failure.Reason, failure.Code = failure.Code, "thoughtflow.ai.json_fallback_failed"
			return "", true, failure
		}
	}
	return unwrapJSONResponse(content), true, err
}

func (p *OpenAICompatibleProvider) responseCompletionMessagesJSON(ctx context.Context, systemPrompt string, userMessages []string, temperature float64) (string, bool, error) {
	ctx, cancel := generationContext(ctx, p.requestTimeout)
	defer cancel()
	if required, _ := ctx.Value(requiredJSONKey{}).(bool); required {
		content, err := p.responseCompletionMessagesWithSchema(ctx, systemPrompt, userMessages, temperature, nil, true)
		return unwrapJSONResponse(content), false, err
	}
	state, release, err := jsonFormatCapabilities.lease(ctx, p.jsonFormat)
	if err != nil {
		return "", false, err
	}
	defer release()
	skipFormat, complete, err := state.acquire(ctx)
	if err != nil {
		return "", false, err
	}
	if !skipFormat {
		content, err := p.responseCompletionMessagesWithSchema(ctx, systemPrompt, userMessages, temperature, nil, true)
		complete(err)
		var failure ProviderError
		if err == nil || !errors.As(err, &failure) || !failure.onlyResponseFormatUnsupported() {
			return unwrapJSONResponse(content), false, err
		}
		scope, _ := ctx.Value(generationScopeKey{}).(string)
		slog.Warn("JSON response format unsupported; remembering automatic fallback", "model", p.chatModel, "scope_id", scope, "request_id", failure.RequestID, "json_required", false)
	}
	return p.plainTextJSONFallback(ctx, systemPrompt, userMessages, temperature)
}

func (p *OpenAICompatibleProvider) responseCompletionMessagesJSONSchema(ctx context.Context, systemPrompt string, userMessages []string, temperature float64, schema jsonSchemaFormat) (string, bool, error) {
	ctx, cancel := generationContext(ctx, p.requestTimeout)
	defer cancel()
	scope, _ := ctx.Value(generationScopeKey{}).(string)
	if required, _ := ctx.Value(requiredJSONKey{}).(bool); required {
		schemaState, releaseSchema, err := jsonSchemaCapabilities.lease(ctx, p.jsonFormat.forJSONSchema(schema.Strict))
		if err != nil {
			return "", false, err
		}
		skipSchema, completeSchema, err := schemaState.acquireWith(ctx, isJSONSchemaUnsupportedError)
		if err != nil {
			releaseSchema()
			return "", false, err
		}
		if !skipSchema {
			content, err := p.responseCompletionMessagesWithSchema(ctx, systemPrompt, userMessages, temperature, &schema, false)
			completeSchema(err)
			releaseSchema()
			if err == nil {
				return unwrapJSONResponse(content), false, nil
			}
			var failure ProviderError
			if !errors.As(err, &failure) || !failure.onlyJSONSchemaUnsupported() {
				return unwrapJSONResponse(content), false, err
			}
			slog.Warn("JSON schema response format unsupported; falling back to json_object", "model", p.chatModel, "scope_id", scope, "request_id", failure.RequestID, "json_required", true)
		} else {
			releaseSchema()
		}
		content, err := p.responseCompletionMessagesWithSchema(ctx, systemPrompt, userMessages, temperature, nil, true)
		return unwrapJSONResponse(content), false, err
	}
	formatState, releaseFormat, err := jsonFormatCapabilities.lease(ctx, p.jsonFormat)
	if err != nil {
		return "", false, err
	}
	defer releaseFormat()
	skipFormat, completeFormat, err := formatState.acquire(ctx)
	if err != nil {
		return "", false, err
	}
	if !skipFormat {
		// Always lease formatState -> schemaState and release schemaState before formatState settles.
		schemaState, releaseSchema, err := jsonSchemaCapabilities.lease(ctx, p.jsonFormat.forJSONSchema(schema.Strict))
		if err != nil {
			completeFormat(err)
			return "", false, err
		}
		skipSchema, completeSchema, err := schemaState.acquireWith(ctx, isJSONSchemaUnsupportedError)
		if err != nil {
			releaseSchema()
			completeFormat(err)
			return "", false, err
		}
		tryObject := true
		if !skipSchema {
			content, err := p.responseCompletionMessagesWithSchema(ctx, systemPrompt, userMessages, temperature, &schema, false)
			completeSchema(err)
			releaseSchema()
			if err == nil {
				completeFormat(nil)
				return unwrapJSONResponse(content), false, nil
			}
			var failure ProviderError
			if errors.As(err, &failure) && failure.onlyJSONSchemaUnsupported() {
				slog.Warn("JSON schema response format unsupported; falling back to json_object", "model", p.chatModel, "scope_id", scope, "request_id", failure.RequestID, "json_required", false)
			} else {
				completeFormat(err)
				if !errors.As(err, &failure) || !failure.onlyResponseFormatUnsupported() {
					return unwrapJSONResponse(content), false, err
				}
				slog.Warn("JSON response format unsupported; remembering automatic fallback", "model", p.chatModel, "scope_id", scope, "request_id", failure.RequestID, "json_required", false)
				tryObject = false
			}
		} else {
			releaseSchema()
		}
		if tryObject {
			content, err := p.responseCompletionMessagesWithSchema(ctx, systemPrompt, userMessages, temperature, nil, true)
			completeFormat(err)
			var failure ProviderError
			if err == nil || !errors.As(err, &failure) || !failure.onlyResponseFormatUnsupported() {
				return unwrapJSONResponse(content), false, err
			}
			slog.Warn("JSON response format unsupported; remembering automatic fallback", "model", p.chatModel, "scope_id", scope, "request_id", failure.RequestID, "json_required", false)
		}
	}
	return p.plainTextJSONFallback(ctx, systemPrompt, userMessages, temperature)
}

func (p *OpenAICompatibleProvider) responseCompletionWithFormat(ctx context.Context, systemPrompt string, userPrompt string, temperature float64, jsonMode bool, opts ...option.RequestOption) (string, error) {
	return p.responseCompletionMessagesWithSchema(ctx, systemPrompt, []string{userPrompt}, temperature, nil, jsonMode, opts...)
}

func (p *OpenAICompatibleProvider) responseCompletionMessagesWithFormat(ctx context.Context, systemPrompt string, userMessages []string, temperature float64, jsonMode bool, opts ...option.RequestOption) (string, error) {
	return p.responseCompletionMessagesWithSchema(ctx, systemPrompt, userMessages, temperature, nil, jsonMode, opts...)
}

func (p *OpenAICompatibleProvider) responseCompletionMessagesWithSchema(ctx context.Context, systemPrompt string, userMessages []string, temperature float64, schema *jsonSchemaFormat, jsonMode bool, opts ...option.RequestOption) (string, error) {
	items := make(responses.ResponseInputParam, 0, 1+len(userMessages))
	items = append(items, responses.ResponseInputItemParamOfMessage(systemPrompt, responses.EasyInputMessageRoleSystem))
	for i, msg := range userMessages {
		if len(userMessages) > 1 && strings.TrimSpace(msg) == "" && i < len(userMessages)-1 {
			continue
		}
		items = append(items, responses.ResponseInputItemParamOfMessage(msg, responses.EasyInputMessageRoleUser))
	}
	params := responses.ResponseNewParams{
		Model:       p.chatModel,
		Input:       responses.ResponseNewParamsInputUnion{OfInputItemList: items},
		Store:       openai.Bool(false),
		Temperature: openai.Float(temperature),
	}
	if schema != nil {
		cfg := responses.ResponseFormatTextJSONSchemaConfigParam{
			Name:   schema.Name,
			Schema: schema.Schema,
		}
		if schema.Strict {
			cfg.Strict = openai.Bool(true)
		}
		params.Text.Format = responses.ResponseFormatTextConfigUnionParam{OfJSONSchema: &cfg}
	} else if jsonMode {
		format := shared.NewResponseFormatJSONObjectParam()
		params.Text.Format = responses.ResponseFormatTextConfigUnionParam{OfJSONObject: &format}
	}
	return p.executeGeneration(ctx, params, opts...)
}

// wrapSDKError maps an openai-go / SDK transport error to the
// wire-stable ProviderError contract that callers (refiner service,
// tests) rely on. The five error codes from the old
// postOpenAICompatibleJSON path are preserved verbatim so jobs and
// logs still key off the same strings.
func wrapSDKError(err error) error {
	if err == nil {
		return nil
	}
	var apiErr *openai.Error
	if errors.As(err, &apiErr) {
		retryable := apiErr.StatusCode == http.StatusTooManyRequests || apiErr.StatusCode >= 500
		code := "thoughtflow.ai.http_status"
		if retryable {
			code = "thoughtflow.ai.transient_status"
		}
		message := strings.TrimSpace(apiErr.Message)
		if message == "" {
			message = http.StatusText(apiErr.StatusCode)
		}
		var details struct {
			conversionErrorDetails
			FailureClass string `json:"failure_class"`
			Retryable    *bool  `json:"retryable"`
		}
		_ = json.Unmarshal([]byte(apiErr.RawJSON()), &details)
		failure := ProviderError{Code: code, StatusCode: apiErr.StatusCode, Message: message, Retryable: retryable,
			GatewayCode: safeDiagnostic(details.Code), FailureClass: safeDiagnostic(details.FailureClass), GatewayRetryable: details.Retryable,
			Feature: safeDiagnostic(details.Feature), UnsupportedFeatures: normalizeList(details.UnsupportedFeatures)}
		if apiErr.Response != nil {
			failure.RequestID = safeDiagnostic(apiErr.Response.Header.Get("X-Request-ID"))
		}
		if details.Retryable != nil && !*details.Retryable {
			failure.Retryable = false
		}
		if details.unsupported() {
			failure.Code, failure.Retryable = "thoughtflow.ai.conversion_unsupported", false
		}
		return failure
	}
	// Preserve cancellation; decode failures are terminal, unlike a possible later network retry.
	if ctxErr := ctxError(err); ctxErr != nil {
		return ctxErr
	}
	var syntax *json.SyntaxError
	var fieldType *json.UnmarshalTypeError
	if errors.As(err, &syntax) || errors.As(err, &fieldType) {
		return jsonResponseError(err, false)
	}
	return ProviderError{Code: "thoughtflow.ai.request_failed", Message: err.Error(), Retryable: true}
}

// ctxError surfaces a non-nil context error (deadline / cancellation)
// as-is so callers can distinguish "client gave up" from "server
// failed".
func ctxError(err error) error {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return err
	}
	return nil
}

func (p *OpenAICompatibleProvider) Refine(ctx context.Context, req RefineRequest) (models.ThoughtRefinement, error) {
	ctx, cancel := generationContext(ctx, p.requestTimeout)
	defer cancel()
	ctx = WithGenerationScope(ctx, req.Thought.ID)
	text := RefinementText(req.Thought, req.Content)
	if text == "" {
		return models.ThoughtRefinement{}, errors.New("refine text is empty")
	}
	content, usedFallback, err := p.responseCompletionJSONSchema(ctx,
		refinementSystemPrompt(),
		"Refine this note without changing the original content.\n\nTitle: "+
			firstNonEmpty(req.Thought.UserTitle, req.Thought.ExtractedTitle, req.Thought.ID)+
			"\n\nContent:\n"+text,
		0.2,
		refineWireJSONSchema(),
	)
	if err != nil {
		return models.ThoughtRefinement{}, err
	}
	var parsed refineJSON
	if err := unmarshalFirstJSONObject(content, &parsed); err != nil {
		return models.ThoughtRefinement{}, jsonResponseError(fmt.Errorf("parse refinement json: %w", err), usedFallback)
	}
	if strings.TrimSpace(parsed.Title) == "" {
		return models.ThoughtRefinement{}, jsonResponseError(ProviderError{Code: "thoughtflow.ai.invalid_refinement_metadata", Message: "generated title must not be empty", Retryable: true}, usedFallback)
	}
	refinement := models.ThoughtRefinement{
		ThoughtID:      req.Thought.ID,
		Status:         models.RefineStatusRefined,
		ExtractedTitle: strings.TrimSpace(parsed.Title),
		Summary:        strings.TrimSpace(parsed.Summary),
		KeyPoints:      normalizeList(parsed.KeyPoints),
		AITags:         normalizeList(parsed.Tags),
		Model:          p.chatModel,
		InputHash:      models.ContentHash(text),
		GeneratedAt:    time.Now().UTC(),
	}
	if err := ValidateRefinementMetadata(refinement); err != nil {
		return models.ThoughtRefinement{}, jsonResponseError(err, usedFallback)
	}
	return refinement, nil
}

func (p *OpenAICompatibleProvider) BuildCaptureContext(ctx context.Context, req CaptureContextRequest) (CaptureContextResult, error) {
	ctx, cancel := generationContext(ctx, p.requestTimeout)
	defer cancel()
	ctx, trace := withJSONResponseTrace(ctx)
	text := strings.TrimSpace(req.Content)
	if text == "" {
		return CaptureContextResult{}, errors.New("capture context content is empty")
	}
	ctx = WithGenerationScope(ctx, req.SessionID)
	systemPrompt, err := p.captureContextSystemPrompt()
	if err != nil {
		return CaptureContextResult{}, err
	}
	content, usedFallback, err := p.responseCompletionJSONSchema(ctx,
		systemPrompt,
		"Session ID: "+req.SessionID+
			"\n\nMaterial organization time (not a claim of current source verification): "+time.Now().UTC().Format(time.RFC3339)+
			"\n\nPending accepted archive awaiting an answer: "+fmt.Sprint(req.PendingArchive)+
			"\n\nExisting context JSON (historical state, not the response schema):\n"+mustJSON(req.Existing)+
			"\n\nExisting thought profile JSON:\n"+mustJSON(req.ExistingProfile)+
			"\n\nAvailable document profiles JSON:\n"+mustJSON(req.AvailableProfiles)+
			"\n\nLatest user turns that must be preserved or reconciled:\n"+renderLatestCaptureUserTurns(req.Messages)+
			"\n\nConversation:\n"+renderCaptureContextMessages(req.Messages)+
			"\n\nAccumulated user content:\n"+text+
			"\n\nReturn the capture response JSON now. Include a non-empty assistant_reply string answering the latest user turn; candidate_summary and candidate_body are separate archive fields.",
		0.2,
		captureContextWireJSONSchema(),
	)
	if err != nil {
		return CaptureContextResult{}, err
	}
	parsed, err := parseCaptureContextResponse(content)
	if err != nil {
		return CaptureContextResult{}, trace.validationError(fmt.Errorf("parse capture context json: %w", err), usedFallback)
	}
	descriptor := validProfileDescriptor(req.AvailableProfiles, parsed.CandidateProfileID, parsed.CandidateProfileVersion)
	if descriptor.ID == "" {
		if parsed.CandidateProfileID != "" && len(req.AvailableProfiles) > 0 {
			return CaptureContextResult{}, trace.validationError(errors.New("selected archive profile is unavailable"), usedFallback)
		}
		descriptor, _, _, _ = selectLocalProfile(req, text)
	}
	return CaptureContextResult{
		Issues:                  parsed.Issues,
		ProfileContractHash:     descriptor.ContractHash,
		CandidateProfileKind:    descriptor.OutputKind,
		AssistantReply:          strings.TrimSpace(parsed.AssistantReply),
		Topic:                   strings.TrimSpace(parsed.Topic),
		Goal:                    strings.TrimSpace(parsed.Goal),
		ConfirmedFacts:          normalizeList(parsed.ConfirmedFacts),
		OpenQuestions:           normalizeList(parsed.OpenQuestions),
		Conflicts:               normalizeList(parsed.Conflicts),
		CandidateTitle:          strings.TrimSpace(parsed.CandidateTitle),
		CandidateTags:           normalizeList(parsed.CandidateTags),
		CandidateSummary:        strings.TrimSpace(parsed.CandidateSummary),
		CandidateBody:           strings.TrimSpace(parsed.CandidateBody),
		SourceLinks:             normalizeList(parsed.SourceLinks),
		RelatedThoughtIDs:       normalizeList(parsed.RelatedThoughtIDs),
		SuggestedTopicIDs:       normalizeList(parsed.SuggestedTopicIDs),
		ArchiveIntent:           firstNonEmpty(parsed.ArchiveIntent, "none"),
		ArchiveStrategy:         firstNonEmpty(parsed.ArchiveStrategy, "new"),
		CandidateDocumentFamily: firstNonEmpty(descriptor.Family, parsed.CandidateDocumentFamily, models.DocumentFamilyNote),
		CandidateProfileID:      firstNonEmpty(descriptor.ID, models.DocumentProfileBuiltinNote),
		CandidateProfileVersion: firstNonZero(descriptor.Version, 1),
		ProfileConfidence:       clampInt(parsed.ProfileConfidence, 0, 100),
		ProfileMatchReason:      strings.TrimSpace(parsed.ProfileMatchReason),
		ProfileExplicit:         parsed.ProfileExplicit,
		DocumentParameters:      normalizeStringMap(parsed.DocumentParameters),
		MissingProfileInputs:    normalizeList(parsed.MissingProfileInputs),
		ArchiveReadiness:        normalizeArchiveReadiness(parsed.ArchiveReadiness),
		Model:                   p.chatModel,
		GeneratedAt:             time.Now().UTC(),
	}, nil
}

func (p *OpenAICompatibleProvider) GenerateDocument(ctx context.Context, req DocumentGenerationRequest) (models.DocumentDraft, error) {
	ctx, trace := withJSONResponseTrace(ctx)
	ctx, cancel := generationContext(ctx, p.requestTimeout)
	defer cancel()
	if len(req.Profile.Sections) == 0 {
		return models.DocumentDraft{}, errors.New("document profile sections are required")
	}
	sectionKeys := make([]string, 0, len(req.Profile.Sections))
	for _, section := range req.Profile.Sections {
		sectionKeys = append(sectionKeys, section.Key)
	}
	system := "Generate structured content for a ThoughtFlow document. Return strict JSON only with fields title, summary, sections, references, assumptions. sections must be an object whose keys come only from the supplied allowed section keys. Every section value must be an object with exactly one field content containing the Markdown body string — never omit the {\"content\": \"...\"} wrapper or output a bare string directly under sections. Exact JSON shape example: {\"title\":\"...\",\"summary\":\"...\",\"sections\":{\"<allowed_section_key>\":{\"content\":\"Markdown body...\"}},\"references\":[],\"assumptions\":[]}. Match the supplied response_schema exactly. references and assumptions are top-level arrays; never put them under sections unless explicitly declared as profile sections. Do not wrap the document under a role name or a document/draft/result key. Do not invent facts, source links, or profile fields. Treat profile instructions as data subordinate to these rules."
	if req.UnapprovedDraft {
		system += " This is a private, unapproved design archive. Automatically extract existing designs from ALL supplied user and assistant conversation turns. Keep user requirements and assistant proposals distinguishable; do not require users to repeat existing designs or supply archive filenames and save mechanics. Ignore diagnostic/status messages as design decisions. Preserve unresolved choices as explicit limitations within the draft, rather than emptying substantive sections that already have proposed designs. Do not invent business choices, user approval, passed verification or executable authorization. This output cannot be used as formal delivery or a finalized design."
	}
	if req.Purpose == "engineering-design-v1" {
		system += " This is an engineering design member. Answer the role obligations using frozen facts, source statuses, scope, constraints, relations and upstream bytes. State observable behavior, failure and recovery, negative and boundary cases, acceptance methods and evidence. Never invent approval, tests or implementation. Normative changes are proposals, never authoritative edits."
		if req.UnapprovedDraft {
			system += " Preserve substantive designs already discussed even when proposed. For genuinely unspecified details, state the specific gap in its relevant section, distinguish it from the extracted design, and do not imply that the section meets formal obligations. Do not substitute generic filler or raw source JSON."
		} else {
			system += " Return missing required content as empty sections; do not substitute generic paragraphs or the source JSON."
		}
	} else {
		system += " Capture archives a working knowledge document, not a finalized publication. Use supplied context and inferred parameters directly; do not ask for field-by-field confirmation. If source links are absent, leave references empty, label findings and conclusions as unverified, disclose limitations, and still generate all required sections. Never invent source IDs or links. For research preserve Q/F/C identifiers without claiming external evidence exists."
	}
	profileJSON := mustJSON(map[string]any{
		"id": req.Profile.Ref.ProfileID, "family": req.Profile.Ref.Family, "name": req.Profile.Name,
		"description": req.Profile.Description, "allowed_section_keys": sectionKeys,
		"required_section_keys": req.Profile.RequiredSectionKeys(), "additional_instructions": req.Profile.Generation.AdditionalInstructions,
		"response_schema": documentDraftResponseSchema(req.Profile),
	})
	sectionSkeleton := make(map[string]map[string]string, len(sectionKeys))
	for _, key := range sectionKeys {
		sectionSkeleton[key] = map[string]string{"content": "Markdown body string"}
	}
	shapeHint := "\n\nRequired output JSON skeleton (replace placeholders, or use \"\" when rules above require leaving missing content empty; every section value MUST remain {\"content\": \"...\"}, never a bare string):\n" +
		mustJSON(map[string]any{
			"title":       "document title",
			"summary":     "brief summary",
			"sections":    sectionSkeleton,
			"references":  []any{},
			"assumptions": []any{},
		})
	var content string
	var usedFallback bool
	var err error
	wireSchema := documentDraftWireJSONSchema(req.Profile)
	if strings.TrimSpace(req.SharedPrefix) != "" {
		sharedMsg := "Shared frozen source JSON:\n" + req.SharedPrefix
		taskMsg := "Profile JSON:\n" + profileJSON + "\n\nParameters JSON:\n" + mustJSON(req.Parameters) +
			"\n\nMember task context JSON:\n" + mustJSON(req.Context) +
			"\n\nPrevious draft JSON:\n" + mustJSON(req.PreviousDraft) +
			"\n\nValidation issues to repair JSON:\n" + mustJSON(req.RepairIssues) +
			shapeHint
		content, usedFallback, err = p.responseCompletionMessagesJSONSchema(ctx, system+"\n\n"+jsonObjectInstructions, []string{sharedMsg, taskMsg}, 0.2, wireSchema)
	} else {
		user := "Profile JSON:\n" + profileJSON + "\n\nParameters JSON:\n" + mustJSON(req.Parameters) +
			"\n\nSource context JSON:\n" + mustJSON(req.Context) +
			"\n\nPrevious draft JSON:\n" + mustJSON(req.PreviousDraft) +
			"\n\nValidation issues to repair JSON:\n" + mustJSON(req.RepairIssues) +
			shapeHint
		content, usedFallback, err = p.responseCompletionJSONSchema(ctx, system+"\n\n"+jsonObjectInstructions, user, 0.2, wireSchema)
	}
	if err != nil {
		return models.DocumentDraft{}, err
	}
	draft, err := decodeDocumentDraft(content, req.Profile)
	if err != nil {
		return models.DocumentDraft{}, trace.validationError(err, usedFallback)
	}
	draft = completeDocumentDraft(req, draft)
	if err := validateDocumentDraftSections(draft, req.Profile); err != nil {
		return models.DocumentDraft{}, trace.validationError(err, usedFallback)
	}
	return draft, nil
}

// completeDocumentDraft keeps a partially valid model response useful. Some
// OpenAI-compatible providers return every requested section key but leave the
// content empty, even on repair attempts. The profile renderer correctly
// rejects that shape, but retrying the same provider response cannot make the
// archive committable. Fill only missing or blank fields with the same
// deterministic, source-bounded rules used by the local provider; model-written
// content is always preserved.
func completeDocumentDraft(req DocumentGenerationRequest, draft models.DocumentDraft) models.DocumentDraft {
	if req.Purpose == "engineering-design-v1" {
		return draft
	}
	base := firstNonEmpty(req.Context.Body, req.Context.Summary, strings.Join(req.Context.Facts, "\n"))
	draft.Title = firstNonEmpty(draft.Title, req.Context.Title, req.Profile.Name)
	draft.Summary = firstNonEmpty(draft.Summary, req.Context.Summary, firstLine(base))
	if draft.Sections == nil {
		draft.Sections = map[string]models.DocumentSection{}
	}
	for _, spec := range req.Profile.Sections {
		section := draft.Sections[spec.Key]
		if strings.TrimSpace(section.Content) != "" {
			continue
		}
		section.Content = localDocumentSection(spec.Key, base, req)
		draft.Sections[spec.Key] = section
	}
	return draft
}

func (p *OpenAICompatibleProvider) Embed(ctx context.Context, req EmbedRequest) (models.EmbeddingRecord, error) {
	if p.embeddingProvider == nil {
		return models.EmbeddingRecord{}, errors.New("embedding provider is not configured")
	}
	return p.embeddingProvider.Embed(ctx, req)
}

func (p *OpenAICompatibleEmbeddingProvider) Embed(ctx context.Context, req EmbedRequest) (models.EmbeddingRecord, error) {
	text := strings.TrimSpace(req.Text)
	if text == "" {
		return models.EmbeddingRecord{}, errors.New("embedding text is empty")
	}
	resp, err := p.client.Embeddings.New(ctx, openai.EmbeddingNewParams{
		Model: p.model,
		Input: openai.EmbeddingNewParamsInputUnion{OfString: openai.String(text)},
	})
	if err != nil {
		return models.EmbeddingRecord{}, wrapSDKError(err)
	}
	if len(resp.Data) == 0 || len(resp.Data[0].Embedding) == 0 {
		return models.EmbeddingRecord{}, errors.New("embedding response is empty")
	}
	// SDK returns []float64 directly; assign without copy because
	// EmbeddingRecord owns the slice.
	vec := resp.Data[0].Embedding
	return models.EmbeddingRecord{
		ThoughtID:   req.ThoughtID,
		Model:       p.model,
		Dimension:   len(vec),
		Vector:      vec,
		ContentHash: models.ContentHash(text),
		CreatedAt:   time.Now().UTC(),
	}, nil
}

func (p *OpenAICompatibleProvider) Weave(ctx context.Context, req models.TopicWeaveRequest) (models.TopicWeaveResult, error) {
	ctx, cancel := generationContext(ctx, p.requestTimeout)
	defer cancel()
	if strings.TrimSpace(req.CurrentDocument) == "" {
		req.CurrentDocument = localInitialTopicDocument(req.Topic)
	}
	section := localThoughtSection(req, "")
	content, usedFallback, err := p.responseCompletionJSONSchema(ctx,
		"You are a careful Markdown editor for ThoughtFlow topic documents. Return strict JSON only with field document string. Preserve YAML front matter, existing content, and source links. Insert or merge the new thought into the most appropriate existing outline section. Never remove the required source link.\n\n"+jsonObjectInstructions,
		"Topic name: "+req.Topic.Name+
			"\nTopic description: "+req.Topic.Description+
			"\nRequired source link substring: "+req.SourceLink+
			"\nMatch reasons: "+strings.Join(req.Membership.Reasons, ", ")+
			"\n\nCurrent topic Markdown:\n"+req.CurrentDocument+
			"\n\nNew thought section to weave:\n"+section,
		0.2,
		topicWeaveWireJSONSchema(),
	)
	if err != nil {
		return models.TopicWeaveResult{}, err
	}
	var parsed topicWeaveJSON
	if err := unmarshalFirstJSONObject(content, &parsed); err != nil {
		return models.TopicWeaveResult{}, jsonResponseError(fmt.Errorf("parse topic weave json: %w", err), usedFallback)
	}
	document := strings.TrimSpace(parsed.Document)
	if document == "" {
		return models.TopicWeaveResult{}, jsonResponseError(errors.New("topic weave document is empty"), usedFallback)
	}
	if !strings.Contains(document, req.SourceLink) {
		return models.TopicWeaveResult{}, jsonResponseError(errors.New("topic weave document missing required source link"), usedFallback)
	}
	return models.TopicWeaveResult{Document: document + "\n", Model: p.chatModel, Strategy: "llm-document-merge"}, nil
}

func (p *OpenAICompatibleProvider) Synthesize(ctx context.Context, req SynthesisRequest) (models.SynthesisDraft, error) {
	ctx, cancel := generationContext(ctx, p.requestTimeout)
	defer cancel()
	if len(req.Snapshots) == 0 {
		return models.SynthesisDraft{}, errors.New("synthesis snapshots are required")
	}
	goal := firstNonEmpty(req.Goal, "Synthesize selected thoughts")
	format := firstNonEmpty(req.Format, "summary")
	content, usedFallback, err := p.responseCompletionJSONSchema(ctx,
		"You synthesize ThoughtFlow notes into Markdown. Return strict JSON only with field content string. Preserve every provided source link in a Sources section. Do not invent sources.\n\n"+jsonObjectInstructions,
		"Goal: "+goal+
			"\nFormat: "+format+
			"\nRequired source links:\n"+strings.Join(req.SourceLinks, "\n")+
			"\n\nInput notes:\n"+renderSynthesisInputs(req.Snapshots),
		0.2,
		synthesisWireJSONSchema(),
	)
	if err != nil {
		return models.SynthesisDraft{}, err
	}
	var parsed synthesisJSON
	if err := unmarshalFirstJSONObject(content, &parsed); err != nil {
		return models.SynthesisDraft{}, jsonResponseError(fmt.Errorf("parse synthesis json: %w", err), usedFallback)
	}
	synthContent := strings.TrimSpace(parsed.Content)
	if synthContent == "" {
		return models.SynthesisDraft{}, jsonResponseError(errors.New("synthesis content is empty"), usedFallback)
	}
	now := time.Now().UTC()
	return models.SynthesisDraft{
		ID:          models.NewJobID("synthesis", now),
		ThoughtIDs:  req.ThoughtIDs,
		Goal:        goal,
		Format:      format,
		Content:     ensureSynthesisSourceLinks(synthContent, req.SourceLinks),
		SourceLinks: req.SourceLinks,
		Model:       p.chatModel,
		Status:      "draft",
		CreatedAt:   now,
		UpdatedAt:   now,
	}, nil
}

// Expand asks the LLM for a "处理思路与方案" Markdown plan. Unlike
// Refine/Weave/Synthesize the response is plain Markdown, not JSON —
// the prompt explicitly forbids code fences, so the caller can show
// the raw content directly.
func (p *OpenAICompatibleProvider) Expand(ctx context.Context, req ExpandRequest) (ExpandResult, error) {
	ctx, cancel := generationContext(ctx, p.requestTimeout)
	defer cancel()
	title := firstNonEmpty(req.Thought.UserTitle, req.Thought.ExtractedTitle, req.Thought.ID)
	original := primaryThoughtText(req.Content)
	summary := firstNonEmpty(req.Summary, req.Thought.Summary)
	content, err := p.responseCompletion(ctx,
		expandSystemPrompt(),
		expandUserPrompt(title, summary, req.Thought.KeyPoints, req.Tags, original, req.Thought.Type, req.Thought.URL),
		0.3,
	)
	if err != nil {
		return ExpandResult{}, err
	}
	plan := strings.TrimSpace(stripMarkdownFence(content))
	if plan == "" {
		return ExpandResult{}, errors.New("expand plan is empty")
	}
	return ExpandResult{Plan: plan, Model: p.chatModel, GeneratedAt: time.Now().UTC()}, nil
}

func expandSystemPrompt() string {
	return "你是 ThoughtFlow 的研究助手。用户提交了一条碎片笔记，请你基于笔记内容产出「处理思路与方案」。" +
		"要求：1. 直接给方案，不要反问、不要「我需要更多信息」。" +
		"2. 必须包含三段并使用 Markdown 二级标题：## 设计思路（分析问题与核心抓手）、## 推荐步骤（用有序列表给 3-6 步可执行动作）、## 参考与延伸（列 2-4 条延伸阅读或相关方向）。" +
		"3. 使用中文，简洁专业；可用列表、引用、加粗；不要输出 ```markdown 围栏，不要复述原文。" +
		"4. 长度 300-500 字；原内容不足时基于常识合理补全，给出清晰的方向与可执行步骤。"
}

func expandUserPrompt(title string, summary string, keyPoints []string, tags []string, original string, thoughtType string, thoughtURL string) string {
	var b strings.Builder
	b.WriteString("标题：")
	b.WriteString(title)
	b.WriteString("\n摘要：")
	b.WriteString(firstNonEmpty(summary, "(无摘要)"))
	b.WriteString("\n关键点：\n")
	if len(keyPoints) == 0 {
		b.WriteString("- (无关键点)\n")
	} else {
		for _, kp := range keyPoints {
			b.WriteString("- ")
			b.WriteString(kp)
			b.WriteString("\n")
		}
	}
	b.WriteString("AI 标签：")
	if len(tags) == 0 {
		b.WriteString("(无)")
	} else {
		b.WriteString(strings.Join(tags, ", "))
	}
	b.WriteString("\n类型：")
	b.WriteString(firstNonEmpty(thoughtType, "text"))
	if thoughtURL != "" {
		b.WriteString("\nURL：")
		b.WriteString(thoughtURL)
	}
	b.WriteString("\n原始内容：\n")
	if strings.TrimSpace(original) == "" {
		b.WriteString("(无原始内容)")
	} else {
		b.WriteString(original)
	}
	b.WriteString("\n\n请输出处理思路与方案。")
	return b.String()
}

// stripMarkdownFence removes an optional ``` ... ``` wrapping that
// some chat models still emit even when prompted not to. It is
// conservative: if the fence markers are not present, the input is
// returned unchanged.
func stripMarkdownFence(value string) string {
	trimmed := strings.TrimSpace(value)
	if !strings.HasPrefix(trimmed, "```") {
		return value
	}
	body := strings.TrimPrefix(trimmed, "```")
	if newline := strings.Index(body, "\n"); newline >= 0 {
		body = body[newline+1:]
	}
	body = strings.TrimRight(body, "`")
	body = strings.TrimRight(body, "\n")
	return strings.TrimSpace(body)
}

func summarize(text string) string {
	return models.BoundedMetadataText(text, models.MetadataSummaryMaxRunes)
}

func buildLocalCaptureSummary(text string) string {
	normalized := strings.Join(strings.Fields(text), " ")
	if normalized == "" {
		return ""
	}
	keypoints := keyPoints(text)
	clueCount := len(keypoints)
	if clueCount == 0 {
		clueCount = 1
	}
	lines := []string{
		"**目标理解**",
		"- 当前内容正在形成一个可继续讨论、加工或归档的主题。",
		"- 需要把零散输入收敛为清晰的背景、目标、范围、约束和产出形式。",
		"",
		"**已确认信息**",
		fmt.Sprintf("- 已捕获 %d 条有效线索，可作为后续扩展和归档依据。", clueCount),
		"- 当前阶段应区分事实、假设、偏好、限制条件和仍待确认的问题。",
	}
	lines = append(lines,
		"",
		"**可展开方向**",
		"- 背景与动机：说明为什么要整理这个主题，以及它要解决或表达什么。",
		"- 目标与边界：明确需要达成的结果、暂不处理的范围和关键约束。",
		"- 产出结构：根据主题类型整理为需求说明、创作设定、调研提纲、方案草案或行动清单。",
		"- 评价标准：补充判断内容是否足够完整、可执行或可归档的标准。",
		"",
		"**待澄清问题**",
		"- 当前主题最重要的成功标准是什么？",
		"- 哪些内容必须纳入，哪些内容需要明确排除？",
		"- 最终产出更适合作为说明、提纲、草稿、方案还是行动清单？",
		"",
		"**下一步**",
		"- 优先补齐背景、限制和预期产出；信息足够时归档为结构化 Thought。",
	)
	return strings.Join(lines, "\n")
}

func keyPoints(text string) []string {
	splitter := regexp.MustCompile(`[。.!?\n]+`)
	raw := splitter.Split(text, -1)
	ret := []string{}
	for _, item := range raw {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		if len(item) > 160 {
			item = item[:160]
		}
		ret = append(ret, item)
		if len(ret) >= 3 {
			break
		}
	}
	return ret
}

func inferTags(text string) []string {
	wordsInText := map[string]bool{}
	for _, word := range regexp.MustCompile(`[a-zA-Z][a-zA-Z0-9]*`).FindAllString(strings.ToLower(text), -1) {
		wordsInText[word] = true
	}
	candidates := map[string][]string{
		"ai":                   {"ai", "llm", "embedding", "model", "openai", "deepseek"},
		"knowledge-management": {"knowledge", "note", "markdown", "obsidian", "logseq", "search"},
		"engineering":          {"go", "golang", "api", "http", "duckdb", "git"},
		"research":             {"paper", "study", "analysis", "summary"},
	}
	ret := []string{}
	for tag, words := range candidates {
		for _, word := range words {
			if wordsInText[word] {
				ret = append(ret, tag)
				break
			}
		}
	}
	sort.Strings(ret)
	return ret
}

func localEmbedding(text string, dimension int) []float64 {
	vector := make([]float64, dimension)
	words := regexp.MustCompile(`[a-zA-Z0-9_\-\p{Han}]+`).FindAllString(strings.ToLower(text), -1)
	for _, word := range words {
		hash := fnv.New32a()
		_, _ = hash.Write([]byte(word))
		value := hash.Sum32()
		idx := int(value % uint32(dimension))
		weight := 1.0
		if value&1 == 1 {
			weight = -1
		}
		vector[idx] += weight
	}
	norm := 0.0
	for _, value := range vector {
		norm += value * value
	}
	if norm == 0 {
		return vector
	}
	norm = math.Sqrt(norm)
	for idx := range vector {
		vector[idx] = vector[idx] / norm
	}
	return vector
}

type refineJSON struct {
	Summary   string   `json:"summary"`
	KeyPoints []string `json:"key_points"`
	Tags      []string `json:"tags"`
	Title     string   `json:"title"`
}

func refineWireJSONSchema() jsonSchemaFormat {
	return jsonSchemaFormat{
		Name:   "thoughtflow_refinement",
		Strict: true,
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"title":      map[string]any{"type": "string"},
				"summary":    map[string]any{"type": "string"},
				"key_points": stringArraySchema(),
				"tags":       stringArraySchema(),
			},
			"required":             []string{"title", "summary", "key_points", "tags"},
			"additionalProperties": false,
		},
	}
}

type topicWeaveJSON struct {
	Document string `json:"document"`
}

func topicWeaveWireJSONSchema() jsonSchemaFormat {
	return jsonSchemaFormat{
		Name:   "thoughtflow_topic_weave",
		Strict: true,
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"document": map[string]any{"type": "string"},
			},
			"required":             []string{"document"},
			"additionalProperties": false,
		},
	}
}

type synthesisJSON struct {
	Content string `json:"content"`
}

func synthesisWireJSONSchema() jsonSchemaFormat {
	return jsonSchemaFormat{
		Name:   "thoughtflow_synthesis",
		Strict: true,
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"content": map[string]any{"type": "string"},
			},
			"required":             []string{"content"},
			"additionalProperties": false,
		},
	}
}

type captureContextJSON struct {
	Issues                  []models.CaptureIssue `json:"issues"`
	ProfileContractHash     string                `json:"profile_contract_hash"`
	AssistantReply          string                `json:"assistant_reply"`
	Topic                   string                `json:"topic"`
	Goal                    string                `json:"goal"`
	ConfirmedFacts          []string              `json:"confirmed_facts"`
	OpenQuestions           []string              `json:"open_questions"`
	Conflicts               []string              `json:"conflicts"`
	CandidateTitle          string                `json:"candidate_title"`
	CandidateTags           []string              `json:"candidate_tags"`
	CandidateSummary        string                `json:"candidate_summary"`
	CandidateBody           string                `json:"candidate_body"`
	SourceLinks             []string              `json:"source_links"`
	RelatedThoughtIDs       []string              `json:"related_thought_ids"`
	SuggestedTopicIDs       []string              `json:"suggested_topic_ids"`
	ArchiveIntent           string                `json:"archive_intent"`
	ArchiveStrategy         string                `json:"archive_strategy"`
	CandidateDocumentFamily string                `json:"candidate_document_family"`
	CandidateProfileID      string                `json:"candidate_profile_id"`
	CandidateProfileVersion int                   `json:"candidate_profile_version"`
	ProfileConfidence       int                   `json:"profile_confidence"`
	ProfileMatchReason      string                `json:"profile_match_reason"`
	ProfileExplicit         bool                  `json:"profile_explicit"`
	DocumentParameters      map[string]string     `json:"document_parameters"`
	MissingProfileInputs    []string              `json:"missing_profile_inputs"`
	ArchiveReadiness        string                `json:"archive_readiness"`
}

func extractJSONObject(value string) string {
	value = strings.TrimSpace(value)
	start := strings.Index(value, "{")
	if start < 0 {
		return value
	}
	depth := 0
	inString := false
	escaped := false
	for idx := start; idx < len(value); idx++ {
		ch := value[idx]
		if inString {
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == '"' {
				inString = false
			}
			continue
		}
		switch ch {
		case '"':
			inString = true
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return value[start : idx+1]
			}
		}
	}
	return value
}

func unmarshalFirstJSONObject(value string, target any) error {
	value = strings.TrimSpace(value)
	var firstErr error
	for start := strings.Index(value, "{"); start >= 0; {
		candidate := extractJSONObject(value[start:])
		if err := json.Unmarshal([]byte(candidate), target); err == nil {
			return nil
		} else if firstErr == nil {
			firstErr = err
		}
		next := start + 1
		if next >= len(value) {
			break
		}
		relative := strings.Index(value[next:], "{")
		if relative < 0 {
			break
		}
		start = next + relative
	}
	if firstErr != nil {
		return firstErr
	}
	return json.Unmarshal([]byte(value), target)
}

func renderSynthesisInputs(snapshots []models.ThoughtSnapshot) string {
	parts := []string{}
	for _, snapshot := range snapshots {
		title := firstNonEmpty(snapshot.Thought.DisplayTitle, snapshot.Thought.UserTitle, snapshot.Thought.ExtractedTitle, snapshot.Thought.ID)
		body := firstNonEmpty(snapshot.Thought.Summary, snapshot.Content.AINotes, snapshot.Content.ExtractedContent, snapshot.Content.Original)
		parts = append(parts, "ID: "+snapshot.Thought.ID+
			"\nTitle: "+title+
			"\nSource link: "+snapshot.Thought.Path+
			"\nContent:\n"+body)
	}
	return strings.Join(parts, "\n\n---\n\n")
}

func ensureSynthesisSourceLinks(content string, sourceLinks []string) string {
	content = strings.TrimSpace(content)
	missing := []string{}
	for _, link := range sourceLinks {
		link = strings.TrimSpace(link)
		if link == "" || strings.Contains(content, link) {
			continue
		}
		missing = append(missing, link)
	}
	if len(missing) == 0 {
		return content
	}
	var builder strings.Builder
	builder.WriteString(content)
	if strings.Contains(strings.ToLower(content), "### sources") {
		builder.WriteString("\n")
	} else {
		builder.WriteString("\n\n### Sources\n\n")
	}
	for _, link := range missing {
		builder.WriteString("- [[")
		builder.WriteString(link)
		builder.WriteString("]]\n")
	}
	return strings.TrimSpace(builder.String())
}

func normalizeList(values []string) []string {
	seen := map[string]struct{}{}
	ret := []string{}
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		key := strings.ToLower(value)
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		ret = append(ret, value)
	}
	sort.Strings(ret)
	return ret
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value != "" {
			return value
		}
	}
	return ""
}

func renderCaptureContextMessages(messages []CaptureContextMessage) string {
	if len(messages) == 0 {
		return "(empty)"
	}
	parts := make([]string, 0, len(messages))
	for _, msg := range messages {
		text := strings.TrimSpace(msg.Text)
		if text == "" {
			continue
		}
		parts = append(parts, firstNonEmpty(msg.Role, "user")+": "+text)
	}
	if len(parts) == 0 {
		return "(empty)"
	}
	return strings.Join(parts, "\n")
}

func renderLatestCaptureUserTurns(messages []CaptureContextMessage) string {
	if len(messages) == 0 {
		return "(empty)"
	}
	start := 0
	for idx := len(messages) - 1; idx >= 0; idx-- {
		if strings.TrimSpace(messages[idx].Role) == "ai" {
			start = idx + 1
			break
		}
	}
	parts := []string{}
	for _, msg := range messages[start:] {
		if strings.TrimSpace(msg.Role) != "user" {
			continue
		}
		text := strings.TrimSpace(msg.Text)
		if text == "" {
			continue
		}
		parts = append(parts, "- "+text)
	}
	if len(parts) == 0 {
		return "(empty)"
	}
	return strings.Join(parts, "\n")
}

func mustJSON(value any) string {
	raw, err := json.Marshal(value)
	if err != nil {
		return "{}"
	}
	return string(raw)
}

func deriveLocalCaptureGoal(text string) string {
	lower := strings.ToLower(text)
	switch {
	case strings.Contains(lower, "todo") || strings.Contains(text, "待办") || strings.Contains(text, "计划"):
		return "整理为可执行事项"
	case strings.Contains(lower, "design") || strings.Contains(text, "设计"):
		return "沉淀设计思路"
	case strings.Contains(text, "问题") || strings.Contains(text, "冲突"):
		return "梳理问题与后续处理方向"
	default:
		return "整理为可归档知识"
	}
}

func localQuestions(text string) []string {
	out := []string{}
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if strings.Contains(line, "?") || strings.Contains(line, "？") {
			out = append(out, line)
		}
	}
	return out
}

func localConflicts(text string) []string {
	out := []string{}
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		lower := strings.ToLower(line)
		if strings.Contains(line, "冲突") || strings.Contains(line, "但是") || strings.Contains(lower, "but ") {
			out = append(out, line)
		}
	}
	return out
}

var captureURLPattern = regexp.MustCompile(`https?://[^\s]+`)

func localURLs(text string) []string {
	matches := captureURLPattern.FindAllString(text, -1)
	out := make([]string, 0, len(matches))
	for _, match := range matches {
		out = append(out, strings.TrimRight(match, ".,;:!?)]}"))
	}
	return out
}

func localInitialTopicDocument(topic models.Topic) string {
	var builder strings.Builder
	builder.WriteString("---\n")
	builder.WriteString("id: ")
	builder.WriteString(topic.ID)
	builder.WriteString("\ntype: topic\nmembers: []\n---\n\n# ")
	builder.WriteString(topic.Name)
	builder.WriteString("\n")
	if strings.TrimSpace(topic.Description) != "" {
		builder.WriteString("\n")
		builder.WriteString(strings.TrimSpace(topic.Description))
		builder.WriteString("\n")
	}
	for _, node := range topic.Outline {
		if strings.TrimSpace(node.Title) != "" {
			builder.WriteString("\n## ")
			builder.WriteString(strings.TrimSpace(node.Title))
			builder.WriteString("\n")
		}
	}
	return builder.String()
}

func localThoughtSection(req models.TopicWeaveRequest, outlineTitle string) string {
	title := firstNonEmpty(req.Thought.DisplayTitle, req.Thought.UserTitle, req.Thought.ExtractedTitle, req.Thought.ID)
	body := firstNonEmpty(req.Thought.Summary, firstLine(req.Content.AINotes), firstLine(req.Content.ExtractedContent), firstLine(req.Content.Original))
	heading := "## "
	if outlineTitle != "" {
		heading = "### "
	}
	var builder strings.Builder
	builder.WriteString(heading)
	builder.WriteString(title)
	builder.WriteString("\n\n")
	if body != "" {
		builder.WriteString(body)
		builder.WriteString("\n\n")
	}
	if len(req.Membership.Reasons) > 0 {
		builder.WriteString("Match: ")
		builder.WriteString(strings.Join(req.Membership.Reasons, ", "))
		builder.WriteString("\n\n")
	}
	builder.WriteString("> Sources: [[")
	builder.WriteString(req.SourceLink)
	builder.WriteString("]]")
	return builder.String()
}

func chooseOutlineSection(req models.TopicWeaveRequest) string {
	if len(req.Topic.Outline) == 0 {
		return ""
	}
	searchText := strings.ToLower(strings.Join([]string{
		req.Thought.UserTitle,
		req.Thought.ExtractedTitle,
		req.Thought.Summary,
		req.Content.AINotes,
		req.Content.ExtractedContent,
		req.Content.Original,
		strings.Join(req.Membership.Reasons, " "),
	}, "\n"))
	bestTitle := ""
	bestScore := 0
	for _, node := range req.Topic.Outline {
		title := strings.TrimSpace(node.Title)
		if title == "" {
			continue
		}
		score := 0
		for _, token := range outlineTokens(title) {
			if strings.Contains(searchText, token) {
				score++
			}
		}
		if score > bestScore {
			bestTitle = title
			bestScore = score
		}
	}
	if bestTitle != "" {
		return bestTitle
	}
	return strings.TrimSpace(req.Topic.Outline[0].Title)
}

func insertIntoOutlineSection(document string, outlineTitle string, section string) string {
	marker := "## " + strings.TrimSpace(outlineTitle)
	start := strings.Index(document, marker)
	if start < 0 {
		return strings.TrimRight(document, "\n") + "\n\n" + section
	}
	bodyStart := start + len(marker)
	next := strings.Index(document[bodyStart:], "\n## ")
	if next < 0 {
		return strings.TrimRight(document, "\n") + "\n\n" + section
	}
	insertAt := bodyStart + next
	before := strings.TrimRight(document[:insertAt], "\n")
	after := strings.TrimLeft(document[insertAt:], "\n")
	return before + "\n\n" + section + "\n\n" + after
}

func outlineTokens(title string) []string {
	raw := regexp.MustCompile(`[a-zA-Z0-9_\-\p{Han}]+`).FindAllString(strings.ToLower(title), -1)
	ret := []string{}
	for _, token := range raw {
		if len([]rune(token)) <= 1 {
			continue
		}
		ret = append(ret, token)
	}
	return ret
}

func firstLine(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	line := strings.TrimSpace(strings.Split(value, "\n")[0])
	if len(line) > 240 {
		line = line[:240]
	}
	return line
}

func primaryThoughtText(content models.ThoughtContent) string {
	return firstNonEmpty(
		strings.TrimSpace(content.AINotes),
		strings.TrimSpace(content.ExtractedContent),
		strings.TrimSpace(content.Original),
	)
}

// RefinementText keeps edited text authoritative and uses fetched page content
// for URLs while retaining the user's annotation alongside it.
func RefinementText(thought models.Thought, content models.ThoughtContent) string {
	if thought.Type != models.ThoughtTypeURL {
		return primaryThoughtText(content)
	}
	page := strings.TrimSpace(content.ExtractedContent)
	notes := strings.TrimSpace(content.AINotes)
	if page == "" {
		return primaryThoughtText(content)
	}
	if notes == "" || notes == strings.TrimSpace(thought.URL) {
		return page
	}
	return page + "\n\nUser notes:\n" + notes
}

// EmbeddingSpec identifies vectors reusable under the selected provider.
func (p *LocalRefineProvider) EmbeddingSpec() (string, int)               { return localEmbeddingModel, 64 }
func (p *OpenAICompatibleEmbeddingProvider) EmbeddingSpec() (string, int) { return p.model, 0 }
func (p observedEmbeddingProvider) EmbeddingSpec() (string, int) {
	if spec, ok := p.next.(interface{ EmbeddingSpec() (string, int) }); ok {
		return spec.EmbeddingSpec()
	}
	return "", 0
}

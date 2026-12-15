package biz

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"thoughtflow/internal/pkg/ai"
	"thoughtflow/internal/pkg/documentprofile"
	"thoughtflow/internal/pkg/models"
	"thoughtflow/internal/pkg/scratchpad"
)

type reorganizedArchiveGenerator struct{ calls int }

func (g *reorganizedArchiveGenerator) GenerateDocument(ctx context.Context, req ai.DocumentGenerationRequest) (models.DocumentDraft, error) {
	g.calls++
	return (automaticResearchGenerator{}).GenerateDocument(ctx, req)
}

func longArchiveSource() string {
	var source strings.Builder
	for i := 0; i < 18; i++ {
		fmt.Fprintf(&source, "## 方案材料 %d\n\n第 %d 项接口约定：企业计划向制造运营下达产品任务，仓储确认物料批次，设备反馈执行状态；该约定必须保留原始编号、数量 %d 和计量单位，不能用一句泛化概括替换。\n\n", i, i, 1000+i)
	}
	return source.String()
}

func TestReorganizedArchivePreservesSourceWithoutAnotherModelCall(t *testing.T) {
	svc, store, capture := archiveFixture(t, "builtin.research-report", 2)
	source := longArchiveSource()
	generator := &reorganizedArchiveGenerator{}
	svc.documentGenerator = generator
	_, err := store.Update("s", func(sp *scratchpad.Scratchpad) error {
		sp.Content = "根据以上内容归档"
		sp.SessionContext.CandidateBody = source
		sp.SessionContext.DocumentParameters = inferredResearchParameters()
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	initial, err := svc.BeginPreview("s", true)
	if err != nil {
		t.Fatal(err)
	}
	if err = svc.PreviewAndArchive(context.Background(), initial); err != nil {
		t.Fatal(err)
	}
	sp, err := store.Get("s")
	if err != nil || sp.Operation.State != "saved" || sp.CommittedThoughtID == "" || generator.calls != 1 {
		t.Fatalf("archive did not finish in one generation: %+v calls=%d err=%v", sp, generator.calls, err)
	}
	thought, err := capture.GetThought(context.Background(), sp.CommittedThoughtID)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(thought.Content.AINotes, "### 会话素材摘录") != 1 {
		t.Fatal("source material missing or duplicated")
	}
	for _, line := range strings.Split(source, "\n") {
		if strings.HasPrefix(line, "第 ") && !strings.Contains(thought.Content.AINotes, line) {
			t.Fatalf("source detail lost: %s", line)
		}
	}
	if !strings.Contains(thought.Content.AINotes, "不表示已取得外部证据") {
		t.Fatal("source copy treated as verified evidence")
	}
	result, err := svc.Commit(context.Background(), "s")
	if err != nil || result.Thought.ID != sp.CommittedThoughtID || generator.calls != 1 {
		t.Fatal("save replay generated again")
	}
}

func TestSourceRetentionStillRejectsUnsafeLinksAndSizeOverflow(t *testing.T) {
	for _, tc := range []struct {
		name   string
		unsafe bool
	}{
		{name: "size overflow"},
		{name: "unsafe link", unsafe: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, store, capture := archiveFixture(t, "builtin.research-report", 2)
			source := longArchiveSource()
			if tc.unsafe {
				source += "\n[private](https://example.org/resource?token=SECRET)"
			} else {
				source = strings.Repeat(source, 60000/len([]rune(source))+1)
			}
			svc.documentGenerator = &reorganizedArchiveGenerator{}
			_, err := store.Update("s", func(sp *scratchpad.Scratchpad) error {
				sp.SessionContext.CandidateBody = source
				sp.SessionContext.DocumentParameters = inferredResearchParameters()
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			sp, err := svc.BeginPreview("s", true)
			if err != nil {
				t.Fatal(err)
			}
			err = svc.PreviewAndArchive(context.Background(), sp)
			sp, readErr := store.Get("s")
			if readErr != nil || sp.CommittedThoughtID != "" || sp.Operation.State == "saved" {
				t.Fatalf("unsafe/oversized source saved: %+v %v", sp, err)
			}
			notes, e := capture.ListThoughts(context.Background())
			if e != nil || len(notes) != 0 {
				t.Fatal("failed content written")
			}
			found := false
			if sp.ArchivePreview != nil {
				for _, issue := range sp.ArchivePreview.Validation.Issues {
					if tc.unsafe {
						found = found || issue.Code == "unsafe_link"
					} else {
						found = found || issue.Code == "thoughtflow.profile.body_too_long" || issue.Code == "body_length"
					}
				}
			}
			if !found {
				t.Fatalf("%s validation lost: source chars=%d err=%v", tc.name, len([]rune(source)), err)
			}
		})
	}
}

func TestSourceRetentionRequiresDeclaredSectionAndRemainsIdempotent(t *testing.T) {
	source := longArchiveSource()
	request := ai.DocumentGenerationRequest{Context: ai.DocumentSourceContext{Body: source}}
	draft := models.DocumentDraft{Sections: map[string]models.DocumentSection{"unknown": {Content: "Reorganized prose"}}}
	if preserveArchiveSource(request, &draft) {
		t.Fatal("created an undeclared appendix")
	}
	request.Profile.Sections = []documentprofile.SectionSpec{{Key: "findings"}}
	draft.Sections = map[string]models.DocumentSection{"findings": {Content: "Reorganized prose"}}
	if archiveSourceCoverageIssue(source, draft.Sections["findings"].Content) == nil {
		t.Fatal("test does not cover failed original coverage")
	}
	if !preserveArchiveSource(request, &draft) || archiveSourceCoverageIssue(source, draft.Sections["findings"].Content) != nil {
		t.Fatal("retained source still fails coverage")
	}
	before := draft.Sections["findings"].Content
	if preserveArchiveSource(request, &draft) || before != draft.Sections["findings"].Content {
		t.Fatal("retained source duplicated")
	}
}

func TestArchiveWarningsDoNotRequestMissingInputs(t *testing.T) {
	for _, tc := range []struct {
		severity string
		want     bool
	}{{"warning", false}, {models.ValidationSeverityError, true}} {
		v := models.ArchiveValidation{Issues: []models.ValidationIssue{{Code: "research_evidence_missing", Severity: tc.severity}, {Code: "thoughtflow.profile.source_content_missing", Severity: models.ValidationSeverityError}}}
		if archiveNeedsInput(v) != tc.want {
			t.Fatalf("severity=%s input state mismatch", tc.severity)
		}
	}
}

type blogPostReorgGenerator struct {
	calls        int
	placeholder  bool
	candidateDoc models.DocumentDraft
}

func (g *blogPostReorgGenerator) GenerateDocument(_ context.Context, _ ai.DocumentGenerationRequest) (models.DocumentDraft, error) {
	g.calls++
	if g.candidateDoc.Title != "" {
		return g.candidateDoc, nil
	}
	bodyText := "### 四类依赖\n\n组织任务时应区分硬依赖与软依赖。\n\n### 动手流程\n\n- 环境：本地 Go 工具链与测试仓库。\n- 输入：需求清单、契约定义与依赖表。\n- 步骤：先冻结契约再并行拆解垂直切片。\n- 预期输出：每项任务都有可判定验收条件。\n- 验证：通过自动化单测与接口检查确认完成。\n- 失败：若出现环或未决待定项，先拆分契约任务或标注负责人与截止日期。"
	if g.placeholder {
		bodyText += "\n\n待补充具体实现章节与 TBD 条目。"
	}
	return models.DocumentDraft{
		Title:   "写给 LLM 的 PRD：从说明书到可执行规格",
		Summary: "给 LLM 用的 PRD 应是可执行规格说明书。",
		Sections: map[string]models.DocumentSection{
			"lead":       {Content: "本文介绍如何编写面向 LLM 的可执行 PRD。"},
			"body":       {Content: bodyText},
			"example":    {Content: "### 订单导出规格示例\n\n通过独立契约与覆盖矩阵把功能拆分为可验收切片（上述示例仅作写法说明，未运行验证）。"},
			"conclusion": {Content: "先冻结编号、契约文件与范围闸门，再按拓扑分层推进开发。"},
		},
	}, nil
}

func blogPostParameters() map[string]string {
	return map[string]string{
		"audience":     "产品经理与工程师",
		"core_message": "给 LLM 用的 PRD 应是可执行规格说明书",
		"purpose":      "团队分享面向 LLM 的 PRD 编写方法",
		"subtype":      "tutorial",
	}
}

func TestReorganizedArchivePreservesSourceWithLiteralPlaceholdersAndMatchingHeadings(t *testing.T) {
	svc, store, capture := archiveFixture(t, "builtin.blog-post", 2)
	generator := &blogPostReorgGenerator{}
	svc.documentGenerator = generator

	var src strings.Builder
	src.WriteString("# 四类依赖\n\n")
	src.WriteString("## 四类依赖\n\n")
	src.WriteString("### 四类依赖\n\n")
	src.WriteString("- 不确定处写 TBD(负责人, 截止日期)：LLM 遇 TBD 会停下来问，也不要遗留 {{template_var}} 或待补充。\n")
	src.WriteString("- 已转义示例保持原样：`TBD` 与 ``TODO`` 不应重复包裹。\n\n")
	src.WriteString("| 类型 | 含义 | 表达 | 是否阻断 |\n")
	src.WriteString("| --- | --- | --- | --- |\n")
	src.WriteString("| 决策依赖 | 需对方先做技术选型 | depends_on + 时间盒 TBD | 是 |\n\n")
	src.WriteString("## 四类依赖\n\n")
	for i := range 24 {
		fmt.Fprintf(&src, "第 %d 条讨论纪要：把需求从模糊描述改写为可执行输入输出与错误码规范，并用独立只读契约解耦多任务并发开发。\n", i)
	}
	source := src.String()

	_, err := store.Update("s", func(sp *scratchpad.Scratchpad) error {
		sp.Content = "按博文归档"
		sp.SessionContext.CandidateTitle = "写给 LLM 的 PRD：从说明书到可执行规格"
		sp.SessionContext.CandidateBody = source
		sp.SessionContext.DocumentParameters = blogPostParameters()
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	initial, err := svc.BeginPreview("s", true)
	if err != nil {
		t.Fatal(err)
	}
	if err = svc.PreviewAndArchive(context.Background(), initial); err != nil {
		t.Fatal(err)
	}
	sp, err := store.Get("s")
	if err != nil || sp.Operation == nil || sp.Operation.State != "saved" || sp.CommittedThoughtID == "" || generator.calls != 1 {
		t.Fatalf("archive with preserved TBD/headings did not finish in one call: op=%+v preview=%+v calls=%d err=%v", sp.Operation, sp.ArchivePreview, generator.calls, err)
	}
	thought, err := capture.GetThought(context.Background(), sp.CommittedThoughtID)
	if err != nil {
		t.Fatal(err)
	}
	notes := thought.Content.AINotes
	if strings.Count(notes, "### 会话素材摘录") != 1 {
		t.Fatalf("expected single preserved excerpt heading, got notes:\n%s", notes)
	}
	if !strings.Contains(notes, "#### 四类依赖") || !strings.Contains(notes, "#### 四类依赖 (2)") {
		t.Fatalf("expected demoted/deduped #### headings in preserved excerpt")
	}
	if !strings.Contains(notes, "`TBD`") || !strings.Contains(notes, "`{{template_var}}`") || !strings.Contains(notes, "`待补充`") {
		t.Fatalf("expected literal placeholders inside excerpt to be wrapped in inline code")
	}
	if strings.Contains(notes, "`` `TBD` ``") || strings.Contains(notes, "````") {
		t.Fatalf("already-quoted code spans were double-wrapped: %s", notes)
	}
}

func TestSourceRetentionStillRejectsUnsafeLinksWithPlaceholderTokensInURL(t *testing.T) {
	svc, store, capture := archiveFixture(t, "builtin.research-report", 2)
	source := longArchiveSource() + "\n[private](https://example.org/TODO?token=SECRET)\n"
	preserved := normalizePreservedArchiveSource(source)
	if !strings.Contains(preserved, "https://example.org/TODO?token=SECRET") || strings.Contains(preserved, "https://example.org/`TODO`") {
		t.Fatalf("link destination URL was unexpectedly rewritten: %s", preserved)
	}
	svc.documentGenerator = &reorganizedArchiveGenerator{}
	if _, err := store.Update("s", func(sp *scratchpad.Scratchpad) error {
		sp.SessionContext.CandidateBody = source
		sp.SessionContext.DocumentParameters = inferredResearchParameters()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	sp, err := svc.BeginPreview("s", true)
	if err != nil {
		t.Fatal(err)
	}
	_ = svc.PreviewAndArchive(context.Background(), sp)
	sp, err = store.Get("s")
	if err != nil || sp.CommittedThoughtID != "" || sp.Operation.State == "saved" {
		t.Fatalf("unsafe link source was unexpectedly saved: %+v err=%v", sp, err)
	}
	notes, listErr := capture.ListThoughts(context.Background())
	if listErr != nil || len(notes) != 0 {
		t.Fatalf("failed content written: %v", listErr)
	}
	foundUnsafe := false
	if sp.ArchivePreview != nil {
		for _, issue := range sp.ArchivePreview.Validation.Issues {
			if issue.Code == "unsafe_link" {
				foundUnsafe = true
			}
		}
	}
	if !foundUnsafe {
		t.Fatalf("expected unsafe_link issue to remain enforced, got %+v", sp.ArchivePreview)
	}
}

func TestGeneratedProsePlaceholdersStillBlocked(t *testing.T) {
	svc, store, capture := archiveFixture(t, "builtin.blog-post", 2)
	generator := &blogPostReorgGenerator{placeholder: true}
	svc.documentGenerator = generator

	if _, err := store.Update("s", func(sp *scratchpad.Scratchpad) error {
		sp.Content = "按博文归档"
		sp.SessionContext.CandidateTitle = "写给 LLM 的 PRD：从说明书到可执行规格"
		sp.SessionContext.CandidateBody = "简短讨论素材，不含任何额外占位符。"
		sp.SessionContext.DocumentParameters = blogPostParameters()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	initial, err := svc.BeginPreview("s", true)
	if err != nil {
		t.Fatal(err)
	}
	_ = svc.PreviewAndArchive(context.Background(), initial)
	sp, err := store.Get("s")
	if err != nil || sp.CommittedThoughtID != "" || sp.Operation == nil || sp.Operation.State != "blocked" {
		t.Fatalf("generated prose placeholders should stay blocked, got op=%+v err=%v", sp.Operation, err)
	}
	notes, listErr := capture.ListThoughts(context.Background())
	if listErr != nil || len(notes) != 0 {
		t.Fatalf("blocked content written: %v", listErr)
	}
	foundPlaceholder := false
	if sp.ArchivePreview != nil {
		for _, issue := range sp.ArchivePreview.Validation.Issues {
			if issue.Code == "placeholder" {
				foundPlaceholder = true
			}
		}
	}
	if !foundPlaceholder {
		t.Fatalf("expected placeholder validation issue, got %+v", sp.ArchivePreview)
	}
}

func TestNormalizePreservedArchiveSourceMarkdownEdgeCases(t *testing.T) {
	var body strings.Builder
	body.WriteString("````markdown\n")
	body.WriteString("```text\n")
	body.WriteString("nested fence TBD should remain untouched\n")
	body.WriteString("```\n")
	body.WriteString("still inside 4-backtick fence TBD\n")
	body.WriteString("````\n\n")
	body.WriteString("Backslash escaped literal: \\`TBD\\` outside fence.\n\n")
	body.WriteString("[ref]: https://example.org/TODO/spec\n\n")
	body.WriteString("Bare URL stays intact: https://example.org/FIXME/path\n\n")
	for i := range 24 {
		fmt.Fprintf(&body, "第 %d 条边界测试说明：确保多级围栏与链接 URL 在摘录保留过程中保持语义与可校验性。\n", i)
	}

	normalized := normalizePreservedArchiveSource(body.String())
	if strings.Contains(normalized, "still inside 4-backtick fence `TBD`") || !strings.Contains(normalized, "still inside 4-backtick fence TBD") {
		t.Fatalf("4-backtick fence was prematurely closed by inner 3-backtick fence:\n%s", normalized)
	}
	if !strings.Contains(normalized, "[ref]: https://example.org/TODO/spec") || strings.Contains(normalized, "https://example.org/`TODO`") {
		t.Fatalf("reference link destination URL was corrupted:\n%s", normalized)
	}
	if !strings.Contains(normalized, "<https://example.org/FIXME/path>") || strings.Contains(normalized, "https://example.org/`FIXME`") {
		t.Fatalf("bare URL was not preserved as valid autolink:\n%s", normalized)
	}
	if !strings.Contains(normalized, "\\``TBD`\\`") && !strings.Contains(normalized, "`TBD`") {
		t.Fatalf("backslash-escaped backtick TBD was not escaped into inline code:\n%s", normalized)
	}

	// End-to-end validation with blog-post v2 passes cleanly with the normalized excerpt.
	svc, store, _ := archiveFixture(t, "builtin.blog-post", 2)
	generator := &blogPostReorgGenerator{}
	svc.documentGenerator = generator
	if _, err := store.Update("s", func(sp *scratchpad.Scratchpad) error {
		sp.Content = "按博文归档"
		sp.SessionContext.CandidateTitle = "写给 LLM 的 PRD：从说明书到可执行规格"
		sp.SessionContext.CandidateBody = body.String()
		sp.SessionContext.DocumentParameters = blogPostParameters()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	initial, err := svc.BeginPreview("s", true)
	if err != nil {
		t.Fatal(err)
	}
	if err = svc.PreviewAndArchive(context.Background(), initial); err != nil {
		t.Fatalf("PreviewAndArchive() error = %v", err)
	}
	sp, err := store.Get("s")
	if err != nil || sp.Operation == nil || sp.Operation.State != "saved" || generator.calls != 1 {
		var docIssues []models.DocumentIssue
		if sp.ArchivePreview != nil && sp.ArchivePreview.Document != nil && sp.ArchivePreview.Document.Report != nil {
			docIssues = sp.ArchivePreview.Document.Report.Issues
		}
		t.Fatalf("edge-case preserved excerpt failed archive: op=%+v docIssues=%+v calls=%d err=%v", sp.Operation, docIssues, generator.calls, err)
	}

	// Reference link carrying a secret query parameter must stay unmodified and still fail with unsafe_link.
	refUnsafe := longArchiveSource() + "\n[ref]: https://example.org/TODO?token=SECRET\n"
	preservedUnsafe := normalizePreservedArchiveSource(refUnsafe)
	if !strings.Contains(preservedUnsafe, "https://example.org/TODO?token=SECRET") {
		t.Fatalf("unsafe reference link URL was modified: %s", preservedUnsafe)
	}
}

package objectlocation_test

import (
	"errors"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"

	"thoughtflow/assets/documentformats"
	"thoughtflow/internal/pkg/documentprofile"
	ds "thoughtflow/internal/pkg/documentset"
	"thoughtflow/internal/pkg/documentsetstore"
	"thoughtflow/internal/pkg/documentstore"
	"thoughtflow/internal/pkg/markdown"
	"thoughtflow/internal/pkg/models"
	"thoughtflow/internal/pkg/objectlocation"
)

func stubLinkUnsupported(t *testing.T) {
	t.Helper()
	restore := objectlocation.SetLinkFileForTest(func(oldname, newname string) error {
		return &os.LinkError{Op: "link", Old: oldname, New: newname, Err: syscall.EOPNOTSUPP}
	})
	t.Cleanup(restore)
}

func TestDocumentStorePutRecordFallbackWhenLinkUnsupported(t *testing.T) {
	stubLinkUnsupported(t)

	root := t.TempDir()
	store := documentstore.New(root)
	unlock := store.Lock("doc-1")
	defer unlock()

	report := models.ValidationReport{
		ReportID:   "v-1",
		DocumentID: "doc-1",
		RevisionID: "r-1",
		Status:     "passed",
	}
	if err := store.PutRecord("doc-1", "reports", report.ReportID, report); err != nil {
		t.Fatalf("PutRecord() error = %v", err)
	}
	got, err := store.Report("doc-1", report.ReportID)
	if err != nil {
		t.Fatalf("Report() error = %v", err)
	}
	if got.ReportID != report.ReportID || got.DocumentID != report.DocumentID || got.Status != "passed" {
		t.Fatalf("unexpected report read back: %+v", got)
	}

	duplicate := report
	duplicate.Status = "failed"
	if err := store.PutRecord("doc-1", "reports", report.ReportID, duplicate); !os.IsExist(err) {
		t.Fatalf("duplicate PutRecord() error = %v, want os.IsExist", err)
	}
	after, err := store.Report("doc-1", report.ReportID)
	if err != nil {
		t.Fatalf("Report() after duplicate error = %v", err)
	}
	if after.Status != "passed" {
		t.Fatalf("duplicate PutRecord() overwrote report status: %+v", after)
	}
}

func TestDocumentSetStoreImmutableFallbackWhenLinkUnsupported(t *testing.T) {
	stubLinkUnsupported(t)

	root := t.TempDir()
	store := documentsetstore.New(root)
	body := "# Shared Immutable Draft\n\nContent.\n"
	member := ds.ArchiveDraftMember{
		Key:      "member-1",
		Filename: "member-1.md",
		Title:    "Member 1",
		Body:     body,
		Hash:     documentstore.Hash([]byte(body)),
	}

	const workers = 6
	errs := make(chan error, workers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			errs <- store.SaveArchiveDraftMember("set-1", "run-1", member)
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent identical SaveArchiveDraftMember() error = %v", err)
		}
	}

	conflictingBody := "# Conflicting Draft\n"
	conflicting := ds.ArchiveDraftMember{
		Key:      "member-1",
		Filename: "member-1.md",
		Title:    "Member 1",
		Body:     conflictingBody,
		Hash:     documentstore.Hash([]byte(conflictingBody)),
	}
	if err := store.SaveArchiveDraftMember("set-1", "run-1", conflicting); !errors.Is(err, ds.ErrConflict) {
		t.Fatalf("conflicting SaveArchiveDraftMember() error = %v, want ds.ErrConflict", err)
	}
}

func TestMarkdownCreateThoughtFallbackWhenLinkUnsupported(t *testing.T) {
	stubLinkUnsupported(t)

	root := t.TempDir()
	const id = "20261215-create-fallback"
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for _, body := range []string{"First input", "Second input"} {
		wg.Add(1)
		go func(body string) {
			defer wg.Done()
			results <- markdown.CreateThought(root, models.Thought{ID: id, UserTitle: body}, models.ThoughtContent{AINotes: body})
		}(body)
	}
	wg.Wait()
	close(results)

	created, exists := 0, 0
	for err := range results {
		if err == nil {
			created++
		} else if errors.Is(err, os.ErrExist) {
			exists++
		} else {
			t.Fatalf("CreateThought() unexpected error = %v", err)
		}
	}
	if created != 1 || exists != 1 {
		t.Fatalf("concurrent CreateThought() outcomes: created=%d exists=%d", created, exists)
	}

	rawBefore, err := markdown.ReadThoughtRaw(root, id)
	if err != nil {
		t.Fatalf("ReadThoughtRaw() error = %v", err)
	}
	if err := markdown.CreateThought(root, models.Thought{ID: id, UserTitle: "Overwrite"}, models.ThoughtContent{AINotes: "Overwrite"}); !errors.Is(err, os.ErrExist) {
		t.Fatalf("repeat CreateThought() error = %v, want os.ErrExist", err)
	}
	rawAfter, err := markdown.ReadThoughtRaw(root, id)
	if err != nil {
		t.Fatalf("ReadThoughtRaw() after repeat error = %v", err)
	}
	if string(rawAfter) != string(rawBefore) {
		t.Fatal("failed CreateThought() altered existing bytes")
	}
}

func TestDocumentProfilePublishFallbackWhenLinkUnsupported(t *testing.T) {
	stubLinkUnsupported(t)

	root := t.TempDir()
	a, err := documentprofile.NewRegistry(root, "", documentprofile.Limits{})
	if err != nil {
		t.Fatalf("NewRegistry(a) error = %v", err)
	}
	b, err := documentprofile.NewRegistry(root, "", documentprofile.Limits{})
	if err != nil {
		t.Fatalf("NewRegistry(b) error = %v", err)
	}

	type outcome struct {
		profile documentprofile.DocumentProfile
		err     error
	}
	results := make(chan outcome, 2)
	start := make(chan struct{})
	for i, registry := range []*documentprofile.Registry{a, b} {
		raw := strings.Replace(documentformats.NoteV1, "builtin.note", "custom.fallback", 1) + strings.Repeat("\nDistinct template content.\n", i)
		go func(reg *documentprofile.Registry, raw string) {
			<-start
			p, err := reg.Publish([]byte(raw))
			results <- outcome{profile: p, err: err}
		}(registry, raw)
	}
	close(start)

	success, conflict := 0, 0
	var winner documentprofile.DocumentProfile
	for range 2 {
		res := <-results
		if res.err == nil {
			success++
			winner = res.profile
		} else if errors.Is(res.err, documentprofile.ErrProfileConflict) {
			conflict++
		} else {
			t.Fatalf("Publish() unexpected error = %v", res.err)
		}
	}
	if success != 1 || conflict != 1 {
		t.Fatalf("Publish() outcomes: success=%d conflict=%d", success, conflict)
	}

	for _, registry := range []*documentprofile.Registry{a, b} {
		registry.Reload()
		if actual, err := registry.Resolve(winner.Ref); err != nil || actual.Ref != winner.Ref {
			t.Fatalf("Resolve() after reload = %+v, err=%v", actual, err)
		}
	}
}

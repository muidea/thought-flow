package markdown

import (
	"os"
	"path/filepath"
	"sync"
	"time"

	"thoughtflow/internal/pkg/documentflow"
	"thoughtflow/internal/pkg/documentstore"
	"thoughtflow/internal/pkg/models"
	"thoughtflow/internal/pkg/objectlocation"
	"thoughtflow/internal/pkg/workspace"
)

const thoughtReadRacyCleanWindow = 25 * time.Millisecond

type thoughtReadCacheEntry struct {
	epoch          uint64
	ownerTopicID   string
	mdPath         string
	mdModTime      time.Time
	mdSize         int64
	locPath        string
	locModTime     time.Time
	locSize        int64
	hasHead        bool
	headPath       string
	headModTime    time.Time
	headSize       int64
	revBodyPath    string
	revBodyModTime time.Time
	revBodySize    int64
	thought        models.Thought
	content        models.ThoughtContent
}

var thoughtReadCaches sync.Map

func thoughtReadCacheForRoot(rootPath string) *sync.Map {
	key, err := filepath.Abs(rootPath)
	if err != nil {
		key = filepath.Clean(rootPath)
	}
	v, _ := thoughtReadCaches.LoadOrStore(key, &sync.Map{})
	return v.(*sync.Map)
}

// InvalidateThoughtReadCache removes a single thought projection cache entry
// after mutations so follow-up reads always see the new workspace state.
func InvalidateThoughtReadCache(rootPath string, thoughtID string) {
	if thoughtID == "" {
		return
	}
	thoughtReadCacheForRoot(rootPath).Delete(thoughtID)
}

func cloneSlice[T any](src []T) []T {
	if src == nil {
		return nil
	}
	dst := make([]T, len(src))
	copy(dst, src)
	return dst
}

func cloneAny(v any) any {
	switch typed := v.(type) {
	case map[string]any:
		return cloneMapAny(typed)
	case []any:
		if typed == nil {
			return nil
		}
		out := make([]any, len(typed))
		for i, item := range typed {
			out[i] = cloneAny(item)
		}
		return out
	case []string:
		return cloneSlice(typed)
	default:
		return v
	}
}

func cloneMapAny(src map[string]any) map[string]any {
	if src == nil {
		return nil
	}
	out := make(map[string]any, len(src))
	for k, v := range src {
		out[k] = cloneAny(v)
	}
	return out
}

func cloneThought(src models.Thought) models.Thought {
	out := src
	if src.DesignDraft != nil {
		draft := *src.DesignDraft
		out.DesignDraft = &draft
	}
	if src.MarkdownImport != nil {
		imported := *src.MarkdownImport
		out.MarkdownImport = &imported
	}
	if src.Document != nil {
		doc := *src.Document
		out.Document = &doc
	}
	if src.DocumentParameters != nil {
		params := make(map[string]string, len(src.DocumentParameters))
		for k, v := range src.DocumentParameters {
			params[k] = v
		}
		out.DocumentParameters = params
	}
	if src.DocumentSources != nil {
		sources := *src.DocumentSources
		sources.Sources = cloneSlice(src.DocumentSources.Sources)
		out.DocumentSources = &sources
	}
	if src.DocumentExpectedGeneration != nil {
		gen := *src.DocumentExpectedGeneration
		out.DocumentExpectedGeneration = &gen
	}
	out.UserTags = cloneSlice(src.UserTags)
	out.AITags = cloneSlice(src.AITags)
	out.TopicIDs = cloneSlice(src.TopicIDs)
	out.KeyPoints = cloneSlice(src.KeyPoints)
	if src.Errors != nil {
		errs := make([]models.ErrorRef, len(src.Errors))
		copy(errs, src.Errors)
		for i := range errs {
			if errs[i].Details != nil {
				errs[i].Details = cloneMapAny(errs[i].Details)
			}
		}
		out.Errors = errs
	}
	out.RelatedThoughtIDs = cloneSlice(src.RelatedThoughtIDs)
	out.SuggestedTopicIDs = cloneSlice(src.SuggestedTopicIDs)
	out.URLFollowups = cloneSlice(src.URLFollowups)
	if src.DocumentProfile != nil {
		profile := *src.DocumentProfile
		out.DocumentProfile = &profile
	}
	return out
}

func lstatRegular(rootPath string, path string) (os.FileInfo, bool) {
	if err := workspace.EnsureNoSymlinks(rootPath, path); err != nil {
		return nil, false
	}
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSymlink != 0 {
		return nil, false
	}
	return info, true
}

func matchesLstat(rootPath string, path string, wantModTime time.Time, wantSize int64) bool {
	info, ok := lstatRegular(rootPath, path)
	if !ok {
		return false
	}
	return info.ModTime().Equal(wantModTime) && info.Size() == wantSize
}

func lookupThoughtReadCache(rootPath string, thoughtID string) (models.Thought, models.ThoughtContent, bool) {
	flow := documentflow.For(rootPath)
	r := objectlocation.For(rootPath)
	if r.Fault != nil || flow.Store.Fault != nil {
		return models.Thought{}, models.ThoughtContent{}, false
	}
	cache := thoughtReadCacheForRoot(rootPath)
	rawEntry, ok := cache.Load(thoughtID)
	if !ok {
		return models.Thought{}, models.ThoughtContent{}, false
	}
	entry, ok := rawEntry.(*thoughtReadCacheEntry)
	if !ok || entry.epoch != r.Epoch() {
		cache.Delete(thoughtID)
		return models.Thought{}, models.ThoughtContent{}, false
	}
	if entry.ownerTopicID != "" {
		if err := r.CheckTopicActive(entry.ownerTopicID); err != nil {
			cache.Delete(thoughtID)
			return models.Thought{}, models.ThoughtContent{}, false
		}
	}
	if !matchesLstat(rootPath, entry.mdPath, entry.mdModTime, entry.mdSize) {
		cache.Delete(thoughtID)
		return models.Thought{}, models.ThoughtContent{}, false
	}
	if !matchesLstat(rootPath, entry.locPath, entry.locModTime, entry.locSize) {
		cache.Delete(thoughtID)
		return models.Thought{}, models.ThoughtContent{}, false
	}
	if entry.hasHead {
		if !matchesLstat(rootPath, entry.headPath, entry.headModTime, entry.headSize) {
			cache.Delete(thoughtID)
			return models.Thought{}, models.ThoughtContent{}, false
		}
		if entry.revBodyPath != "" && !matchesLstat(rootPath, entry.revBodyPath, entry.revBodyModTime, entry.revBodySize) {
			cache.Delete(thoughtID)
			return models.Thought{}, models.ThoughtContent{}, false
		}
	} else {
		if err := workspace.EnsureNoSymlinks(rootPath, entry.headPath); err != nil {
			cache.Delete(thoughtID)
			return models.Thought{}, models.ThoughtContent{}, false
		}
		if _, err := os.Lstat(entry.headPath); !os.IsNotExist(err) {
			cache.Delete(thoughtID)
			return models.Thought{}, models.ThoughtContent{}, false
		}
	}
	if r.Epoch() != entry.epoch {
		cache.Delete(thoughtID)
		return models.Thought{}, models.ThoughtContent{}, false
	}
	return cloneThought(entry.thought), entry.content, true
}

func storeThoughtReadCache(rootPath string, thoughtID string, location models.ObjectLocation, thought models.Thought, content models.ThoughtContent) {
	flow := documentflow.For(rootPath)
	r := objectlocation.For(rootPath)
	if r.Fault != nil || flow.Store.Fault != nil {
		return
	}
	if location.Lifecycle != "active" || location.DeletedAt != nil || location.ManagedSetID != "" || location.ImportOperationID != "" {
		return
	}
	epoch := r.Epoch()
	mdPath := filepath.Join(rootPath, filepath.FromSlash(location.Placement.ThoughtPath))
	mdInfo, ok := lstatRegular(rootPath, mdPath)
	if !ok || time.Since(mdInfo.ModTime()) < thoughtReadRacyCleanWindow {
		return
	}
	locPath, err := objectlocation.SafePath(rootPath, objectlocation.RecordPath(thoughtID))
	if err != nil {
		return
	}
	locInfo, ok := lstatRegular(rootPath, locPath)
	if !ok || time.Since(locInfo.ModTime()) < thoughtReadRacyCleanWindow {
		return
	}
	entry := &thoughtReadCacheEntry{
		epoch:        epoch,
		ownerTopicID: location.OwnerTopicID,
		mdPath:       mdPath,
		mdModTime:    mdInfo.ModTime(),
		mdSize:       mdInfo.Size(),
		locPath:      locPath,
		locModTime:   locInfo.ModTime(),
		locSize:      locInfo.Size(),
		headPath:     filepath.Join(rootPath, filepath.FromSlash(location.Placement.DocumentRoot), "head.json"),
		thought:      cloneThought(thought),
		content:      content,
	}
	if err := workspace.EnsureNoSymlinks(rootPath, entry.headPath); err != nil {
		return
	}
	headInfo, headErr := os.Lstat(entry.headPath)
	if headErr == nil {
		if headInfo.Mode()&os.ModeSymlink != 0 || time.Since(headInfo.ModTime()) < thoughtReadRacyCleanWindow {
			return
		}
		entry.hasHead = true
		entry.headModTime = headInfo.ModTime()
		entry.headSize = headInfo.Size()
		if thought.Document != nil && documentstore.ValidID(thought.Document.RevisionID) {
			revBodyPath := filepath.Join(rootPath, filepath.FromSlash(location.Placement.DocumentRoot), "revisions", thought.Document.RevisionID, "body.md")
			revInfo, revOK := lstatRegular(rootPath, revBodyPath)
			if !revOK || time.Since(revInfo.ModTime()) < thoughtReadRacyCleanWindow {
				return
			}
			entry.revBodyPath = revBodyPath
			entry.revBodyModTime = revInfo.ModTime()
			entry.revBodySize = revInfo.Size()
		}
	} else if !os.IsNotExist(headErr) {
		return
	}
	if r.Epoch() != epoch {
		return
	}
	thoughtReadCacheForRoot(rootPath).Store(thoughtID, entry)
}

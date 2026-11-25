package contentlibrary

import (
	"context"
	"strings"

	ds "thoughtflow/internal/pkg/documentset"
	"thoughtflow/internal/pkg/documentsetstore"
	"thoughtflow/internal/pkg/documentstore"
	"thoughtflow/internal/pkg/models"
)

// IsManagedSetHost reports whether topic is an internal backing container for
// an auto-generated DocumentSet rather than a user-created topic.
func (s *Store) IsManagedSetHost(topic models.Topic) bool {
	if topic.ManagedDocumentSet {
		return true
	}
	if topic.Mode != models.TopicModeCollection {
		return false
	}
	if ds.OpaqueSetTitle(topic.ID) {
		return true
	}
	if documentstore.ValidID(topic.ID) {
		if _, err := documentsetstore.New(s.Root).Head(topic.ID); err == nil {
			return true
		}
	}
	return false
}

// TopicDisplay projects legacy automatic topic names at the API boundary only.
// Reads never rename directories or rewrite authoritative metadata/generations.
// A user-supplied readable name always takes precedence.
func (s *Store) TopicDisplay(ctx context.Context, topic models.Topic) models.Topic {
	if topic.Mode != models.TopicModeCollection || strings.TrimSpace(topic.Name) != topic.ID || !ds.OpaqueSetTitle(topic.ID) {
		return topic
	}
	if detail, err := s.Detail(ctx, topic.ID, Selection{}); err == nil {
		topic.Name = detail.Title
	} else {
		topic.Name = ds.DisplayTitle(ds.SharedDesign{}, topic.Description, "")
	}
	return topic
}

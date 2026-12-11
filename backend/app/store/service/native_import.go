package service

import (
	"fmt"

	log "github.com/go-pkgz/lgr"

	"github.com/umputun/remark42/backend/app/store"
	"github.com/umputun/remark42/backend/app/store/admin"
)

// nativeCommentBulkEngine is implemented by engines that can write an import batch in one transaction.
type nativeCommentBulkEngine interface {
	MergeSiteComments(siteID string, comments []store.Comment) ([]store.Comment, error)
	ReplaceSiteComments(siteID string, comments []store.Comment) error
}

// MergeImportedComments prepares a native backup batch and inserts only comments whose stable
// (site, post URL, ID) key is absent. Existing comments are not passed to the engine update path and
// are therefore left unchanged. The Bolt implementation commits the whole batch atomically.
func (s *DataStore) MergeImportedComments(siteID string, comments []store.Comment) ([]store.Comment, error) {
	prepared, err := s.prepareImportedComments(comments)
	if err != nil {
		return nil, err
	}

	bulk, ok := s.Engine.(nativeCommentBulkEngine)
	if !ok {
		for i := range prepared {
			if _, e := s.Create(prepared[i]); e != nil {
				return prepared[:i], fmt.Errorf("create imported comment %s: %w", prepared[i].ID, e)
			}
		}
		return prepared, nil
	}

	inserted, err := bulk.MergeSiteComments(siteID, prepared)
	if err != nil {
		return nil, err
	}
	s.afterImportedComments(inserted)
	return inserted, nil
}

// ReplaceImportedComments prepares a native backup batch and replaces the site's comment-derived
// buckets in one transaction. It is used by full restores and URL remaps.
func (s *DataStore) ReplaceImportedComments(siteID string, comments []store.Comment) error {
	prepared, err := s.prepareImportedComments(comments)
	if err != nil {
		return err
	}

	bulk, ok := s.Engine.(nativeCommentBulkEngine)
	if !ok {
		if err := s.DeleteAll(siteID); err != nil {
			return err
		}
		for i := range prepared {
			if _, e := s.Create(prepared[i]); e != nil {
				return fmt.Errorf("create imported comment %s: %w", prepared[i].ID, e)
			}
		}
		return nil
	}

	if err := bulk.ReplaceSiteComments(siteID, prepared); err != nil {
		return err
	}
	s.afterImportedComments(prepared)
	return nil
}

// prepareImportedComments applies the same stored-comment normalization as Create for records marked
// as imports: stable IDs and timestamps are kept, text and user fields are sanitized, and the IP hash
// is normalized. Imported records bypass restricted-word, blocked-author and premoderation checks.
func (s *DataStore) prepareImportedComments(comments []store.Comment) ([]store.Comment, error) {
	prepared := make([]store.Comment, len(comments))
	for i, comment := range comments {
		comment.Imported = true
		comment.User.Blocked = false

		normalized, err := s.prepareNewComment(comment)
		if err != nil {
			return nil, fmt.Errorf("prepare imported comment %s: %w", comment.ID, err)
		}
		if normalized.Deleted {
			normalized.PostTitle = ""
		} else if s.TitleExtractor != nil && normalized.PostTitle == "" {
			title, e := s.TitleExtractor.Get(normalized.Locator.URL)
			if e != nil {
				log.Printf("[WARN] failed to set title, %v", e)
			} else {
				normalized.PostTitle = title
			}
		}
		prepared[i] = normalized
	}
	return prepared, nil
}

// afterImportedComments runs the same image commit and admin event side effects as DataStore.Create
// for the records the bulk transaction actually wrote.
func (s *DataStore) afterImportedComments(comments []store.Comment) {
	for _, comment := range comments {
		s.submitImages(comment)
		if e := s.AdminStore.OnEvent(comment.Locator.SiteID, admin.EvCreate); e != nil {
			log.Printf("[WARN] failed to send create event, %s", e)
		}
	}
}

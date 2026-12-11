package migrator

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"

	log "github.com/go-pkgz/lgr"

	"github.com/umputun/remark42/backend/app/store"
)

// nativeBulkStore is the atomic write path implemented by service.DataStore backed by a transactional
// engine. Stores without it use the small sequential compatibility path below.
type nativeBulkStore interface {
	MergeImportedComments(siteID string, comments []store.Comment) ([]store.Comment, error)
	ReplaceImportedComments(siteID string, comments []store.Comment) error
}

// Import reads a native backup and merges it into siteID by the stable key (locator URL, comment ID).
// Comments already present are skipped and never updated; missing comments are committed as one batch.
// Replaying the same export after a successful import therefore leaves the site unchanged.
func (n *Native) Import(reader io.Reader, siteID string) (size int, err error) {
	return n.importNative(reader, siteID, false)
}

// ImportReplacement restores a native backup as the complete current state of siteID. The comment-derived
// buckets are replaced in one transaction, so a failed import does not leave a mixed old/new site.
// URL remapping uses this path because it changes the locator URL of every record.
func (n *Native) ImportReplacement(reader io.Reader, siteID string) (size int, err error) {
	return n.importNative(reader, siteID, true)
}

func (n *Native) importNative(reader io.Reader, siteID string, replace bool) (int, error) {
	dec := json.NewDecoder(reader)
	head, err := readNativeHead(dec, siteID)
	if err != nil {
		return 0, err
	}

	comments, err := readNativeComments(dec, head, siteID)
	if err != nil {
		return 0, err
	}

	if bulk, ok := n.DataStore.(nativeBulkStore); ok {
		var inserted []store.Comment
		if replace {
			err = bulk.ReplaceImportedComments(siteID, comments)
		} else {
			inserted, err = bulk.MergeImportedComments(siteID, comments)
		}
		if err != nil {
			return 0, fmt.Errorf("native import for site %s failed: %w", siteID, err)
		}

		if err = n.DataStore.SetMetas(siteID, head.meta.Users, head.meta.Posts); err != nil {
			return len(comments), fmt.Errorf("restore metadata for site %s failed: %w", siteID, err)
		}

		if replace {
			log.Printf("[INFO] replaced site %s with %d comments", siteID, len(comments))
		} else {
			log.Printf("[INFO] merged %d comments into site %s: %d inserted, %d already present",
				len(comments), siteID, len(inserted), len(comments)-len(inserted))
		}
		return len(comments), nil
	}

	return n.importNativeSequential(comments, head.meta, siteID, replace)
}

// readNativeComments decodes every comment record before the destination is touched. A syntax, type,
// site or identity error therefore fails the whole import instead of leaving records written earlier.
func readNativeComments(dec *json.Decoder, head nativeHead, siteID string) ([]store.Comment, error) {
	pending := true
	next := func() (json.RawMessage, error) {
		if pending {
			pending = false
			return head.first, head.firstErr
		}
		var rec json.RawMessage
		if err := dec.Decode(&rec); err != nil {
			return nil, err
		}
		return rec, nil
	}

	comments := make([]store.Comment, 0)
	seen := make(map[string]struct{})
	for total := 0; ; total++ {
		rec, err := next()
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, fmt.Errorf("can't decode comment after %d records: %w", total, err)
		}

		var comment store.Comment
		if err = json.Unmarshal(rec, &comment); err != nil {
			return nil, fmt.Errorf("can't decode comment record %d: %w", total+1, err)
		}
		if comment.Locator.SiteID != siteID {
			return nil, fmt.Errorf("comment %s belongs to site %q, not %q", comment.ID, comment.Locator.SiteID, siteID)
		}
		if comment.ID == "" {
			return nil, fmt.Errorf("comment record %d has no stable ID", total+1)
		}

		key := nativeCommentKey(comment.Locator.URL, comment.ID)
		if _, exists := seen[key]; exists {
			return nil, fmt.Errorf("duplicate comment %s on %s in export", comment.ID, comment.Locator.URL)
		}
		seen[key] = struct{}{}

		// Exports made by earlier versions stored the blocked status of the author inside the comment;
		// blocked state belongs to the users metadata and must not mark every imported comment as blocked.
		comment.Imported = true
		comment.User.Blocked = false
		comments = append(comments, comment)
	}
	return comments, nil
}

func nativeCommentKey(postURL, commentID string) string {
	return postURL + "\x00" + commentID
}

// importNativeSequential supports stores that implement only the original nativeStore surface. The
// service and Bolt store use the atomic bulk path; this fallback keeps custom in-memory test stores usable.
func (n *Native) importNativeSequential(comments []store.Comment, m meta, siteID string, replace bool) (int, error) {
	existing := make(map[string]struct{})
	if !replace {
		urls := make(map[string]struct{})
		for _, comment := range comments {
			urls[comment.Locator.URL] = struct{}{}
		}
		for postURL := range urls {
			current, err := n.DataStore.FindRaw(store.Locator{SiteID: siteID, URL: postURL})
			if err != nil {
				return 0, fmt.Errorf("read existing comments for %s: %w", postURL, err)
			}
			for _, comment := range current {
				existing[nativeCommentKey(comment.Locator.URL, comment.ID)] = struct{}{}
			}
		}
	} else if err := n.DataStore.DeleteAll(siteID); err != nil {
		return 0, err
	}

	saved := 0
	for _, comment := range comments {
		key := nativeCommentKey(comment.Locator.URL, comment.ID)
		if _, ok := existing[key]; ok {
			continue
		}
		if _, err := n.DataStore.Create(comment); err != nil {
			return saved, fmt.Errorf("can't write comment %s on %s to store: %w", comment.ID, comment.Locator.URL, err)
		}
		saved++
	}
	if err := n.DataStore.SetMetas(siteID, m.Users, m.Posts); err != nil {
		return saved, fmt.Errorf("restore metadata for site %s failed: %w", siteID, err)
	}
	log.Printf("[INFO] imported %d comments to site %s", saved, siteID)
	return len(comments), nil
}

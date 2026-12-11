package engine

import (
	"fmt"

	"github.com/umputun/remark42/backend/app/store"
	bolt "go.etcd.io/bbolt"
)

// MergeSiteComments inserts comments that do not already exist under their post bucket and comment ID.
// The whole batch runs in one transaction: an error rolls back every inserted comment and index.
// The returned comments are the records actually inserted, in input order.
func (b *BoltDB) MergeSiteComments(siteID string, comments []store.Comment) ([]store.Comment, error) {
	bdb, err := b.db(siteID)
	if err != nil {
		return nil, err
	}

	inserted := make([]store.Comment, 0, len(comments))
	err = bdb.Update(func(tx *bolt.Tx) error {
		for i := range comments {
			comment := comments[i]
			postBkt, txErr := b.makePostBucket(tx, comment.Locator.URL)
			if txErr != nil {
				return txErr
			}
			if postBkt.Get([]byte(comment.ID)) != nil {
				continue
			}
			if writeErr := b.storeCommentInTx(tx, postBkt, comment); writeErr != nil {
				return fmt.Errorf("write comment %s: %w", comment.ID, writeErr)
			}
			inserted = append(inserted, comment)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("merge site comments for %q: %w", siteID, err)
	}
	return inserted, nil
}

// ReplaceSiteComments removes the comment, reference, user and count buckets for the site and writes
// all comments from the backup in one transaction. A failure leaves the previous site state untouched.
func (b *BoltDB) ReplaceSiteComments(siteID string, comments []store.Comment) error {
	bdb, err := b.db(siteID)
	if err != nil {
		return err
	}

	err = bdb.Update(func(tx *bolt.Tx) error {
		if resetErr := resetSiteCommentBuckets(tx); resetErr != nil {
			return resetErr
		}
		for i := range comments {
			comment := comments[i]
			postBkt, txErr := b.makePostBucket(tx, comment.Locator.URL)
			if txErr != nil {
				return txErr
			}
			if postBkt.Get([]byte(comment.ID)) != nil {
				return fmt.Errorf("comment %s already exists", comment.ID)
			}
			if writeErr := b.storeCommentInTx(tx, postBkt, comment); writeErr != nil {
				return fmt.Errorf("write comment %s: %w", comment.ID, writeErr)
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("replace site comments for %q: %w", siteID, err)
	}
	return nil
}

// storeCommentInTx writes a comment and its post, site-time and user indexes and updates the post count.
// The caller owns the write transaction and has already checked the post bucket for a duplicate ID.
func (b *BoltDB) storeCommentInTx(tx *bolt.Tx, postBkt *bolt.Bucket, comment store.Comment) error {
	if err := b.save(postBkt, comment.ID, comment); err != nil {
		return fmt.Errorf("failed to put key %s to bucket %s: %w", comment.ID, comment.Locator.URL, err)
	}

	ref := b.makeRef(comment)
	lastBkt := tx.Bucket([]byte(lastBucketName))
	if lastBkt == nil {
		return fmt.Errorf("no bucket %s", lastBucketName)
	}
	if err := b.putRef(lastBkt, comment.Timestamp, ref); err != nil {
		return fmt.Errorf("can't put reference %s to %s: %w", ref, lastBucketName, err)
	}

	userBkt, err := b.getUserBucket(tx, comment.User.ID)
	if err != nil {
		return fmt.Errorf("can't get bucket %s: %w", comment.User.ID, err)
	}
	if err := b.putRef(userBkt, comment.Timestamp, ref); err != nil {
		return fmt.Errorf("failed to put user comment %s for %s: %w", comment.ID, comment.User.ID, err)
	}

	if _, err := b.setInfo(tx, comment); err != nil {
		return fmt.Errorf("failed to set info for %s: %w", comment.Locator, err)
	}
	return nil
}

// resetSiteCommentBuckets drops and recreates the buckets that hold comment-derived data. Flag buckets
// for blocks, verified users and read-only posts are deliberately left untouched.
func resetSiteCommentBuckets(tx *bolt.Tx) error {
	for _, name := range []string{postsBucketName, lastBucketName, userBucketName, userDetailsBucketName, infoBucketName} {
		if err := tx.DeleteBucket([]byte(name)); err != nil {
			return fmt.Errorf("failed to delete top level bucket %s: %w", name, err)
		}
		if _, err := tx.CreateBucketIfNotExists([]byte(name)); err != nil {
			return fmt.Errorf("failed to create top level bucket %s: %w", name, err)
		}
	}
	return nil
}

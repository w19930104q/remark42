package migrator

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"

	"github.com/umputun/remark42/backend/app/store"
	"github.com/umputun/remark42/backend/app/store/admin"
	"github.com/umputun/remark42/backend/app/store/engine"
	"github.com/umputun/remark42/backend/app/store/service"
)

const migrationSite = "migration-site"

func migrationTestStore(tb testing.TB) *service.DataStore {
	tb.Helper()
	boltStore, err := engine.NewBoltDB(bolt.Options{NoSync: true}, engine.BoltSite{
		SiteID:   migrationSite,
		FileName: filepath.Join(tb.TempDir(), "migration.db"),
	})
	require.NoError(tb, err)
	dataStore := &service.DataStore{
		Engine:     boltStore,
		AdminStore: admin.NewStaticStore("migration-secret", nil, []string{}, ""),
	}
	tb.Cleanup(func() { _ = dataStore.Close() })
	return dataStore
}

// buildMigrationExport creates posts with chained replies, varied timestamps and vote maps, exports
// them through the production Native exporter, and returns the exact bytes an operator would import.
func buildMigrationExport(tb testing.TB, posts, commentsPerPost int) []byte {
	tb.Helper()
	source := migrationTestStore(tb)
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	sequence := 0

	for post := range posts {
		postURL := fmt.Sprintf("https://example.com/post-%03d", post)
		for reply := range commentsPerPost {
			id := fmt.Sprintf("m-%03d-%03d", post, reply)
			parentID := ""
			if reply > 0 {
				parentID = fmt.Sprintf("m-%03d-%03d", post, reply-1)
			}

			votes := make(map[string]bool)
			score := 0
			for voter := range (reply + 1) % 17 {
				up := voter%5 != 0
				votes[fmt.Sprintf("voter-%03d-%03d-%02d", post, reply, voter)] = up
				if up {
					score++
				} else {
					score--
				}
			}

			comment := store.Comment{
				ID:        id,
				ParentID:  parentID,
				Text:      fmt.Sprintf("<p>post %d comment %d</p>", post, reply),
				User:      store.User{ID: fmt.Sprintf("user-%03d", post), Name: fmt.Sprintf("User %d", post)},
				Locator:   store.Locator{SiteID: migrationSite, URL: postURL},
				Score:     score,
				Votes:     votes,
				Timestamp: base.Add(time.Duration(sequence) * time.Second),
				Imported:  true,
			}
			_, err := source.Create(comment)
			require.NoError(tb, err)
			sequence++
		}
	}

	var export bytes.Buffer
	count, err := (&Native{DataStore: source}).Export(&export, migrationSite)
	require.NoError(tb, err)
	require.Equal(tb, posts*commentsPerPost, count)
	return export.Bytes()
}

func decodeNativeExportComments(t *testing.T, data []byte) []store.Comment {
	t.Helper()
	decoder := json.NewDecoder(bytes.NewReader(data))
	var header meta
	require.NoError(t, decoder.Decode(&header))

	var comments []store.Comment
	for {
		var comment store.Comment
		err := decoder.Decode(&comment)
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(t, err)
		comments = append(comments, comment)
	}
	return comments
}

func countMigrationTreeNodes(nodes []*service.Node) int {
	count := 0
	for _, node := range nodes {
		count++
		count += countMigrationTreeNodes(node.Replies)
	}
	return count
}

func TestNative_MigrationFidelityAndIdempotentReplay(t *testing.T) {
	const posts, perPost = 100, 5
	export := buildMigrationExport(t, posts, perPost)
	expected := decodeNativeExportComments(t, export)
	require.Len(t, expected, posts*perPost)

	destination := migrationTestStore(t)
	importer := &Native{DataStore: destination}

	size, err := importer.Import(bytes.NewReader(export), migrationSite)
	require.NoError(t, err)
	assert.Equal(t, posts*perPost, size)

	storedBeforeReplay := make(map[string]store.Comment, len(expected))
	for _, want := range expected {
		got, getErr := destination.Engine.Get(engine.GetRequest{Locator: want.Locator, CommentID: want.ID})
		require.NoError(t, getErr)
		assert.Equal(t, want, got, "comment %s keeps all exported fields", want.ID)
		storedBeforeReplay[nativeCommentKey(want.Locator.URL, want.ID)] = got
	}

	for post := range posts {
		postURL := fmt.Sprintf("https://example.com/post-%03d", post)
		postComments, findErr := destination.Engine.Find(engine.FindRequest{Locator: store.Locator{SiteID: migrationSite, URL: postURL}, Sort: "time"})
		require.NoError(t, findErr)
		require.Len(t, postComments, perPost)
		tree := service.MakeTree(postComments, "time", 0, "", store.User{}, false)
		assert.Equal(t, perPost, countMigrationTreeNodes(tree.Nodes), "the chained floor structure survives for %s", postURL)
	}

	// Replaying the same file is a no-op for every stored comment.
	size, err = importer.Import(bytes.NewReader(export), migrationSite)
	require.NoError(t, err)
	assert.Equal(t, posts*perPost, size)

	for key, want := range storedBeforeReplay {
		replayed, getErr := destination.Engine.Get(engine.GetRequest{Locator: want.Locator, CommentID: want.ID})
		require.NoError(t, getErr)
		assert.Equal(t, want, replayed, "replay leaves comment %s unchanged", key)
	}

	for post := range posts {
		postURL := fmt.Sprintf("https://example.com/post-%03d", post)
		replayComments, findErr := destination.Engine.Find(engine.FindRequest{Locator: store.Locator{SiteID: migrationSite, URL: postURL}})
		require.NoError(t, findErr)
		assert.Len(t, replayComments, perPost, "replay does not duplicate comments")
	}
}

func TestNative_ImportKeepsExistingCommentUntouched(t *testing.T) {
	destination := migrationTestStore(t)
	locator := store.Locator{SiteID: migrationSite, URL: "https://example.com/keep"}
	originalTime := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	seed := store.Comment{
		ID: "existing-1", ParentID: "", Text: "original text", Score: 42,
		Votes:     map[string]bool{"original-voter": true},
		Timestamp: originalTime, Locator: locator, User: store.User{ID: "original-user", Name: "Original"},
	}
	_, err := destination.Create(seed)
	require.NoError(t, err)

	export := []byte(`{"version":1,"site":"migration-site","users":[],"posts":[]}
{"id":"existing-1","pid":"","text":"changed by replay","score":99,"votes":{"file-voter":false},"time":"2030-01-01T00:00:00Z","locator":{"site":"migration-site","url":"https://example.com/keep"},"user":{"id":"file-user","name":"File User"}}
{"id":"new-1","pid":"existing-1","text":"new reply","score":-1,"votes":{"new-voter":false},"time":"2026-01-01T00:00:00Z","locator":{"site":"migration-site","url":"https://example.com/keep"},"user":{"id":"new-user","name":"New User"}}`)

	size, err := (&Native{DataStore: destination}).Import(bytes.NewReader(export), migrationSite)
	require.NoError(t, err)
	assert.Equal(t, 2, size)

	existing, err := destination.Engine.Get(engine.GetRequest{Locator: locator, CommentID: "existing-1"})
	require.NoError(t, err)
	assert.Equal(t, "original text", existing.Text)
	assert.Equal(t, 42, existing.Score)
	assert.Equal(t, map[string]bool{"original-voter": true}, existing.Votes)
	assert.True(t, existing.Timestamp.Equal(originalTime))
	assert.Equal(t, "original-user", existing.User.ID)

	newComment, err := destination.Engine.Get(engine.GetRequest{Locator: locator, CommentID: "new-1"})
	require.NoError(t, err)
	assert.Equal(t, "existing-1", newComment.ParentID)
	assert.Equal(t, -1, newComment.Score)
	assert.Equal(t, map[string]bool{"new-voter": false}, newComment.Votes)
	assert.True(t, newComment.Timestamp.Equal(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)))

	_, err = (&Native{DataStore: destination}).Import(bytes.NewReader(export), migrationSite)
	require.NoError(t, err)
	existingAfterReplay, err := destination.Engine.Get(engine.GetRequest{Locator: locator, CommentID: "existing-1"})
	require.NoError(t, err)
	assert.Equal(t, existing, existingAfterReplay, "a repeated import does not rewrite an existing comment")

	comments, err := destination.Engine.Find(engine.FindRequest{Locator: locator})
	require.NoError(t, err)
	assert.Len(t, comments, 2)
}

func TestNative_ImportTwentyThousandMeetsBudget(t *testing.T) {
	export := buildMigrationExport(t, 100, 200)
	destination := migrationTestStore(t)

	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)

	start := time.Now()
	size, err := (&Native{DataStore: destination}).Import(bytes.NewReader(export), migrationSite)
	elapsed := time.Since(start)

	runtime.GC()
	var after runtime.MemStats
	runtime.ReadMemStats(&after)

	require.NoError(t, err)
	assert.Equal(t, 20000, size)
	t.Logf("20,000 comments imported in %s; HeapAlloc=%d MiB, Sys=%d MiB",
		elapsed, after.HeapAlloc/1024/1024, after.Sys/1024/1024)
	assert.Less(t, elapsed, 30*time.Second, "the 20k-comment import SLA")
	assert.Less(t, after.HeapAlloc, uint64(256<<20), "heap stays below 256 MiB after GC")

	total := 0
	for post := range 100 {
		postURL := fmt.Sprintf("https://example.com/post-%03d", post)
		comments, err := destination.Engine.Find(engine.FindRequest{Locator: store.Locator{SiteID: migrationSite, URL: postURL}})
		require.NoError(t, err)
		total += len(comments)
	}
	assert.Equal(t, 20000, total)
}

func BenchmarkNativeImportTwentyThousand(b *testing.B) {
	export := buildMigrationExport(b, 100, 200)
	b.ReportAllocs()

	for b.Loop() {
		b.StopTimer()
		destination := migrationTestStore(b)
		b.StartTimer()

		size, err := (&Native{DataStore: destination}).Import(bytes.NewReader(export), migrationSite)
		b.StopTimer()
		require.NoError(b, err)
		require.Equal(b, 20000, size)
		require.NoError(b, destination.Close())
		b.StartTimer()
	}
}

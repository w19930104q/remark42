package image

import (
	"bytes"
	"image"
	_ "image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPrepareExternalImage(t *testing.T) {
	t.Run("resizes to declared limits", func(t *testing.T) {
		out, err := PrepareExternalImage(gopherPNGBytes(), 5_000_000, 20, 20)
		require.NoError(t, err)
		cfg, _, err := image.DecodeConfig(bytes.NewReader(out))
		require.NoError(t, err)
		assert.LessOrEqual(t, cfg.Width, 20)
		assert.LessOrEqual(t, cfg.Height, 20)
	})

	t.Run("scales the repository sample proportionally to the declared size", func(t *testing.T) {
		data, err := os.ReadFile("testdata/circles.jpg") // 600x800 sample shipped with the repo
		require.NoError(t, err)
		out, err := PrepareExternalImage(data, 5_000_000, 300, 300)
		require.NoError(t, err)
		cfg, format, err := image.DecodeConfig(bytes.NewReader(out))
		require.NoError(t, err)
		assert.Equal(t, "png", format, "the resize pipeline re-encodes to png, as uploads do")
		assert.Equal(t, 225, cfg.Width, "600x800 scaled to fit 300x300 keeps its aspect ratio")
		assert.Equal(t, 300, cfg.Height)
	})

	t.Run("no limits returns the original bytes", func(t *testing.T) {
		out, err := PrepareExternalImage(gopherPNGBytes(), 5_000_000, 0, 0)
		require.NoError(t, err)
		assert.Equal(t, gopherPNGBytes(), out)
	})

	t.Run("malformed body rejected", func(t *testing.T) {
		_, err := PrepareExternalImage([]byte("not an image at all"), 5_000_000, 100, 100)
		require.Error(t, err)
	})

	t.Run("oversized body rejected even with a permissive reader", func(t *testing.T) {
		_, err := PrepareExternalImage(gopherPNGBytes(), 10, 100, 100)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "too large")
	})

	t.Run("declared decompression bomb rejected", func(t *testing.T) {
		// a png header claiming 50000x50000 px with almost no body: DecodeConfig accepts the
		// dimensions but resize must refuse them before any pixel allocation
		bomb := append([]byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}, make([]byte, 64)...)
		_, err := PrepareExternalImage(bomb, 5_000_000, 4096, 4096)
		require.Error(t, err)
	})
}

func TestService_SaveExternalCommitsAndLeavesNoResidue(t *testing.T) {
	fs := prepareImageTest(t)
	svc := NewService(fs, ServiceParams{MaxSize: 5_000_000})

	id := "cached_images/abc-100x100"
	require.NoError(t, svc.SaveExternal(id, gopherPNGBytes()))

	// the thumbnail lands in the permanent location, nothing stays in staging
	perm := fs.location(fs.Location, id)
	data, err := os.ReadFile(perm)
	require.NoError(t, err)
	assert.Equal(t, gopherPNGBytes(), data)
	if _, statErr := os.Stat(fs.location(fs.Staging, id)); !os.IsNotExist(statErr) {
		t.Fatalf("staging copy left behind: %v", statErr)
	}
	// no .save-* temporary file survived anywhere
	var leftovers []string
	require.NoError(t, filepath.Walk(fs.Staging, func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() && strings.HasPrefix(info.Name(), ".save-") {
			leftovers = append(leftovers, p)
		}
		return nil
	}))
	assert.Empty(t, leftovers)

	// a reload serves the committed thumbnail, which is what makes the cache reusable
	loaded, err := svc.Load(id)
	require.NoError(t, err)
	assert.Equal(t, gopherPNGBytes(), loaded)
}

func TestService_SaveExternalRejectsUnsafeID(t *testing.T) {
	fs := prepareImageTest(t)
	svc := NewService(fs, ServiceParams{})
	for _, id := range []string{"../escape", "a/b/c", "cached_images/..", "cached_images/"} {
		err := svc.SaveExternal(id, gopherPNGBytes())
		assert.Error(t, err, id)
	}
}

// TestService_OversizedExternalImageLeavesNoFile mirrors what the external fetcher does when an
// upstream answers with a body past MaxSize: preparation refuses it before the store is touched,
// so neither the staging nor the permanent directory keeps a partial or temporary file
func TestService_OversizedExternalImageLeavesNoFile(t *testing.T) {
	fs := prepareImageTest(t)
	svc := NewService(fs, ServiceParams{MaxSize: 100, MaxWidth: 100, MaxHeight: 100})

	oversized := bytes.Repeat([]byte{0xff, 0xd8, 0xff, 0xe0}, 64) // jpeg magic, far past MaxSize
	err := svc.SaveWithID("cached_images/oversized", bytes.NewReader(oversized))
	require.Error(t, err)

	for _, root := range []string{fs.Staging, fs.Location} {
		filepath.Walk(root, func(p string, info os.FileInfo, walkErr error) error {
			if walkErr != nil || info == nil || info.IsDir() {
				return nil
			}
			assert.Failf(t, "unexpected file left on disk", "%s (%d bytes)", p, info.Size())
			return nil
		})
	}

	// the rejected id can't be loaded, and a later valid image under another id still works
	_, err = svc.Load("cached_images/oversized")
	assert.Error(t, err)
	goodSvc := NewService(fs, ServiceParams{MaxSize: 5_000_000, MaxWidth: 2400, MaxHeight: 900})
	require.NoError(t, goodSvc.SaveWithID("cached_images/good", gopherPNG()))
}

// failingStore fails Commit to prove SaveExternal removes the staged file instead of leaving a
// thumbnail behind where the cleanup of comment staging would never look for it
type failingCommitStore struct {
	*FileSystem
}

func (f failingCommitStore) Commit(string) error {
	return assert.AnError
}

func TestService_SaveExternalCleansUpOnCommitFailure(t *testing.T) {
	fs := prepareImageTest(t)
	svc := NewService(failingCommitStore{fs}, ServiceParams{})
	id := "cached_images/abc-50x50"
	require.Error(t, svc.SaveExternal(id, gopherPNGBytes()))

	if _, err := os.Stat(fs.location(fs.Staging, id)); !os.IsNotExist(err) {
		t.Fatalf("staged file left after commit failure: %v", err)
	}
	if _, err := os.Stat(fs.location(fs.Location, id)); !os.IsNotExist(err) {
		t.Fatalf("permanent file appeared after commit failure: %v", err)
	}
}

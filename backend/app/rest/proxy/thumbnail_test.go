package proxy

import (
	"bytes"
	"encoding/base64"
	stdimage "image"
	_ "image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	imgstore "github.com/umputun/remark42/backend/app/store/image"
)

func signedQueryWithSize(encoded, query string) string {
	signed := signedQuery(encoded)
	if query != "" {
		signed += "&" + query
	}
	return signed
}

func TestImage_ThumbnailDeclaredSize(t *testing.T) {
	imageStore := imgstore.StoreMock{
		LoadFunc:   func(string) ([]byte, error) { return nil, nil },
		SaveFunc:   func(string, []byte) error { return nil },
		CommitFunc: func(string) error { return nil },
	}
	ts := startProxy(t, Image{
		CacheExternal: true,
		ImageService:  imgstore.NewService(&imageStore, imgstore.ServiceParams{MaxSize: 5_000_000, MaxWidth: 2400, MaxHeight: 900}),
		Transport:     http.DefaultTransport,
	})
	httpSrv := imgHTTPTestsServer(t)
	defer httpSrv.Close()

	encoded := base64.URLEncoding.EncodeToString([]byte(httpSrv.URL + "/image/img1.png"))
	resp, err := http.Get(ts.URL + "/?" + signedQueryWithSize(encoded, "width=100&height=100"))
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusOK, resp.StatusCode)

	cfg, _, err := stdimage.DecodeConfig(bytes.NewReader(body))
	require.NoError(t, err)
	assert.LessOrEqual(t, cfg.Width, 100)
	assert.LessOrEqual(t, cfg.Height, 100)

	// the thumbnail was cached under a size-specific id and a second request never hits the upstream
	require.NotEmpty(t, imageStore.SaveCalls())
	savedID := imageStore.SaveCalls()[0].ID
	assert.Contains(t, savedID, "-100x100")

	savedID2 := savedID
	imageStore.LoadFunc = func(id string) ([]byte, error) {
		if id == savedID2 {
			return body, nil
		}
		return nil, nil
	}
	upstreamHits := 0
	httpSrv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		upstreamHits++
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(gopherPNGBytes())
	}))
	defer httpSrv2.Close()
	encoded2 := base64.URLEncoding.EncodeToString([]byte(httpSrv2.URL + "/image/img1.png"))

	// different source url, same declared size: its own id misses, so the upstream is used once
	resp2, err := http.Get(ts.URL + "/?" + signedQueryWithSize(encoded2, "width=100&height=100"))
	require.NoError(t, err)
	require.NoError(t, resp2.Body.Close())
	require.Equal(t, http.StatusOK, resp2.StatusCode)
	assert.Equal(t, 1, upstreamHits)

	// the cached id itself is served from the store with no second upstream fetch
	imageStore.LoadFunc = func(id string) ([]byte, error) {
		if id == savedID2 {
			return body, nil
		}
		return nil, nil
	}
	resp3, err := http.Get(ts.URL + "/?" + signedQueryWithSize(encoded, "width=100&height=100"))
	require.NoError(t, err)
	require.NoError(t, resp3.Body.Close())
	assert.Equal(t, http.StatusOK, resp3.StatusCode)
	assert.Equal(t, 1, upstreamHits, "a cached thumbnail needs no upstream fetch")
}

func TestImage_ThumbnailRejectsBadSize(t *testing.T) {
	imageStore := imgstore.StoreMock{
		LoadFunc:   func(string) ([]byte, error) { return nil, nil },
		SaveFunc:   func(string, []byte) error { return nil },
		CommitFunc: func(string) error { return nil },
	}
	ts := startProxy(t, Image{
		ImageService: imgstore.NewService(&imageStore, imgstore.ServiceParams{MaxWidth: 2400, MaxHeight: 900}),
		Transport:    http.DefaultTransport,
	})
	httpSrv := imgHTTPTestsServer(t)
	defer httpSrv.Close()
	encoded := base64.URLEncoding.EncodeToString([]byte(httpSrv.URL + "/image/img1.png"))

	for _, query := range []string{
		"width=abc",
		"height=-5",
		"width=100",            // height missing
		"height=100",           // width missing
		"width=5000&height=10", // beyond the hard cap
		"width=100&height=5000",
	} {
		t.Run(query, func(t *testing.T) {
			resp, err := http.Get(ts.URL + "/?" + signedQueryWithSize(encoded, query))
			require.NoError(t, err)
			_ = resp.Body.Close()
			assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
		})
	}
}

func TestImage_ThumbnailRejectsOversizedImage(t *testing.T) {
	// a body larger than MaxSize is refused before any thumbnail work and nothing is stored
	large := make([]byte, 2000)
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(large)
	}))
	defer httpSrv.Close()

	imageStore := imgstore.StoreMock{
		LoadFunc:   func(string) ([]byte, error) { return nil, nil },
		SaveFunc:   func(string, []byte) error { return nil },
		CommitFunc: func(string) error { return nil },
	}
	ts := startProxy(t, Image{
		CacheExternal: true,
		ImageService:  imgstore.NewService(&imageStore, imgstore.ServiceParams{MaxSize: 1000, MaxWidth: 2400, MaxHeight: 900}),
		Transport:     http.DefaultTransport,
	})
	encoded := base64.URLEncoding.EncodeToString([]byte(httpSrv.URL + "/big.png"))
	resp, err := http.Get(ts.URL + "/?" + signedQueryWithSize(encoded, "width=100&height=100"))
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
	assert.Empty(t, imageStore.SaveCalls(), "a rejected image is never written")
}

func TestThumbCacheID(t *testing.T) {
	assert.Equal(t, "cached_images/a-b", thumbCacheID("cached_images/a-b", 0, 0))
	assert.Equal(t, "cached_images/a-b-100x50", thumbCacheID("cached_images/a-b", 100, 50))
}

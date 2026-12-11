package proxy

import (
	"encoding/base64"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/stretchr/testify/assert"
	"github.com/umputun/remark42/backend/app/store/image"
)

func TestImage_allowedSource(t *testing.T) {
	p := Image{
		AllowedHosts: []string{"example.com", "https://news.example.org:8443/path", "*.cdn.example.net", "self"},
		ownHost:      "remark42.example.com",
	}
	for _, tt := range []struct {
		name    string
		origin  string
		referer string
		allowed bool
	}{
		{name: "no headers", allowed: false},
		{name: "origin of allowed site", origin: "https://example.com/post/1", allowed: true},
		{name: "origin subdomain of allowed site", origin: "https://blog.example.com", allowed: true},
		{name: "origin with port on allowed host", origin: "http://example.com:8080", allowed: true},
		{name: "referer of allowed site", referer: "https://example.com/post/1#x", allowed: true},
		{name: "referer of allowed site with explicit port", referer: "https://news.example.org:8443/s", allowed: true},
		{name: "wildcard cdn entry", origin: "https://img.cdn.example.net", allowed: true},
		{name: "remark42 own origin", origin: "https://remark42.example.com", allowed: true},
		{name: "unicode name in punycode", origin: "https://xn--fsq.com", allowed: false},
		{name: "foreign origin", origin: "https://attacker.example", allowed: false},
		{name: "foreign referer", referer: "https://attacker.example/hotlink", allowed: false},
		{name: "lookalike suffix", origin: "https://notexample.com", allowed: false},
		{name: "malformed header", origin: "::::", allowed: false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r, err := http.NewRequest(http.MethodGet, "https://remark42.example.com/api/v1/img", http.NoBody)
			assert.NoError(t, err)
			if tt.origin != "" {
				r.Header.Set("Origin", tt.origin)
			}
			if tt.referer != "" {
				r.Header.Set("Referer", tt.referer)
			}
			assert.Equal(t, tt.allowed, p.allowedSource(r))
		})
	}
}

func TestImage_allowedSourceDisabledByDefault(t *testing.T) {
	r, err := http.NewRequest(http.MethodGet, "https://remark42.example.com/api/v1/img", http.NoBody)
	assert.NoError(t, err)
	assert.True(t, Image{}.allowedSource(r), "without AllowedHosts every source is allowed")
}

func TestImage_HandlerRefusesForeignSource(t *testing.T) {
	imageStore := image.StoreMock{LoadFunc: func(string) ([]byte, error) { return nil, nil }}
	ts := startProxy(t, Image{
		AllowedHosts: []string{"example.com"},
		ImageService: image.NewService(&imageStore, image.ServiceParams{}),
		Transport:    http.DefaultTransport,
	})
	httpSrv := imgHTTPTestsServer(t)
	defer httpSrv.Close()

	encoded := base64.URLEncoding.EncodeToString([]byte(httpSrv.URL + "/image/img1.png"))

	// a foreign site embedding the signed url gets nothing, and the proxy never fetches for it
	req, err := http.NewRequest(http.MethodGet, ts.URL+"/?"+signedQuery(encoded), http.NoBody)
	require.NoError(t, err)
	req.Header.Set("Referer", "https://attacker.example/page")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	assert.NoError(t, resp.Body.Close())
	assert.Equal(t, http.StatusForbidden, resp.StatusCode)
	assert.Empty(t, imageStore.LoadCalls())

	// a request with no Origin and no Referer is refused too: there is no way to tell its site
	req, err = http.NewRequest(http.MethodGet, ts.URL+"/?"+signedQuery(encoded), http.NoBody)
	require.NoError(t, err)
	resp, err = http.DefaultClient.Do(req)
	require.NoError(t, err)
	assert.NoError(t, resp.Body.Close())
	assert.Equal(t, http.StatusForbidden, resp.StatusCode)

	// the remark42 origin itself is always an allowed source
	req, err = http.NewRequest(http.MethodGet, ts.URL+"/?"+signedQuery(encoded), http.NoBody)
	require.NoError(t, err)
	req.Header.Set("Origin", "https://remark42.example.com")
	resp, err = http.DefaultClient.Do(req)
	require.NoError(t, err)
	assert.NoError(t, resp.Body.Close())
	assert.Equal(t, http.StatusOK, resp.StatusCode)

	// the configured site embedding the very same url is served
	req, err = http.NewRequest(http.MethodGet, ts.URL+"/?"+signedQuery(encoded), http.NoBody)
	require.NoError(t, err)
	req.Header.Set("Referer", "https://example.com/story/42")
	resp, err = http.DefaultClient.Do(req)
	require.NoError(t, err)
	assert.NoError(t, resp.Body.Close())
	assert.Equal(t, http.StatusOK, resp.StatusCode)
}

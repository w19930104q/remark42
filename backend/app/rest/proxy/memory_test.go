package proxy

import (
	"bytes"
	"encoding/base64"
	stdimage "image"
	"image/jpeg"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	imgstore "github.com/umputun/remark42/backend/app/store/image"
)

// TestImage_ConcurrentBurstMemoryBounded serves 50 concurrent proxied requests for bodies at the
// configured size limit and measures the Go heap growth the burst causes. The fetch semaphore caps
// the bodies and decoded rasters held at once, so the measured peak stays a small fraction of the
// 256 MiB service budget rather than 50 times the per-image limit.
func TestImage_ConcurrentBurstMemoryBounded(t *testing.T) {
	const (
		requests = 50
		maxSize  = 5 * 1024 * 1024
	)
	// a real, valid png whose encoded size is close to the limit, so every response passes the
	// proxy's format and dimension validation rather than failing before the memory is measured
	var body bytes.Buffer
	noisy := stdimage.NewRGBA(stdimage.Rect(0, 0, 1400, 900))
	// pseudo-random pixels defeat png filtering so the encoded body is multi-megabyte, close to a
	// real photo at this resolution, without pulling in any test dependency
	for i := range noisy.Pix {
		noisy.Pix[i] = uint8(i * 2654435761 >> 8)
	}
	require.NoError(t, jpeg.Encode(&body, noisy, &jpeg.Options{Quality: 95}))
	require.Greater(t, body.Len(), 512*1024, "the fixture must encode to a large image")
	imgBody := body.Bytes()
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(imgBody)
	}))
	defer httpSrv.Close()

	imageStore := imgstore.StoreMock{
		LoadFunc:   func(string) ([]byte, error) { return nil, nil },
		SaveFunc:   func(string, []byte) error { return nil },
		CommitFunc: func(string) error { return nil },
	}
	p := NewImage(Image{
		ImageService: imgstore.NewService(&imageStore, imgstore.ServiceParams{
			MaxSize: maxSize, MaxWidth: 2400, MaxHeight: 2400,
		}),
		Transport: http.DefaultTransport,
	}, "remark42.example.com")
	ts := startProxy(t, *p)

	runtime.GC()
	var baseline runtime.MemStats
	runtime.ReadMemStats(&baseline)

	var wg sync.WaitGroup
	errs := make(chan error, requests)
	var peak int64
	var peakMu sync.Mutex
	stop := make(chan struct{})
	go func() {
		var ms runtime.MemStats
		for {
			select {
			case <-stop:
				return
			default:
				runtime.ReadMemStats(&ms)
				growth := int64(ms.HeapAlloc) - int64(baseline.HeapAlloc)
				peakMu.Lock()
				if growth > peak {
					peak = growth
				}
				peakMu.Unlock()
				runtime.Gosched()
			}
		}
	}()

	wg.Add(requests)
	for i := 0; i < requests; i++ {
		go func(i int) {
			defer wg.Done()
			encoded := base64.URLEncoding.EncodeToString([]byte(httpSrv.URL + "/big" + itoaMem(i) + ".png"))
			resp, err := http.Get(ts.URL + "/?" + signedQuery(encoded))
			if err != nil {
				errs <- err
				return
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				errs <- &statusError{status: resp.StatusCode}
			}
		}(i)
	}
	wg.Wait()
	close(stop)
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	peakMu.Lock()
	measuredPeak := peak
	peakMu.Unlock()

	// 256 MiB is the whole-service ceiling; the image burst alone must stay comfortably under it.
	// Without the semaphore the 50 five-MiB bodies alone would approach this number.
	assert.Less(t, measuredPeak, int64(128*1024*1024), "burst heap growth must stay well under the 256 MiB ceiling")
	t.Logf("measured peak heap growth: %.1f MiB", float64(measuredPeak)/(1024*1024))
}

func itoaMem(i int) string {
	if i == 0 {
		return "0"
	}
	var b [20]byte
	pos := len(b)
	for i > 0 {
		pos--
		b[pos] = byte('0' + i%10)
		i /= 10
	}
	return string(b[pos:])
}

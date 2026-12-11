package proxy

import (
	"bytes"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	imgstore "github.com/umputun/remark42/backend/app/store/image"
)

// TestImage_FetchConcurrencyBounded fires 50 proxy requests at once and checks the number of
// upstream downloads in flight never exceeds the semaphore. Each body is a few KiB, so with the
// bound in place the peak memory of the burst stays a small fraction of the 256 MiB budget.
func TestImage_FetchConcurrencyBounded(t *testing.T) {
	var inFlight, peak int32
	allArrived := make(chan struct{})
	proceed := make(chan struct{})
	var arrived int32
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		cur := atomic.AddInt32(&inFlight, 1)
		for {
			old := atomic.LoadInt32(&peak)
			if cur <= old || atomic.CompareAndSwapInt32(&peak, old, cur) {
				break
			}
		}
		// hold every response until the 50 requests are parked on the semaphore, so the measured
		// peak reflects them all competing at once rather than a fast server answering serially
		if atomic.AddInt32(&arrived, 1) == maxConcurrentFetches {
			close(allArrived)
		}
		<-proceed
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(gopherPNGBytes())
		atomic.AddInt32(&inFlight, -1)
	}))
	defer httpSrv.Close()

	imageStore := imgstore.StoreMock{LoadFunc: func(string) ([]byte, error) { return nil, nil }}
	p := NewImage(Image{
		ImageService: imgstore.NewService(&imageStore, imgstore.ServiceParams{MaxSize: 5_000_000}),
		Transport:    http.DefaultTransport,
		Timeout:      time.Minute,
	}, "remark42.example.com")
	ts := startProxy(t, *p)

	const requests = 50
	var wg sync.WaitGroup
	errs := make(chan error, requests)
	done := make(chan struct{})
	wg.Add(requests)
	for i := 0; i < requests; i++ {
		go func(i int) {
			defer wg.Done()
			encoded := base64.URLEncoding.EncodeToString([]byte(httpSrv.URL + "/img" + strconv.Itoa(i) + ".png"))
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
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-allArrived:
	case <-done:
	}
	close(proceed)
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	assert.LessOrEqual(t, atomic.LoadInt32(&peak), int32(maxConcurrentFetches),
		"no more than %d upstream fetches run at once", maxConcurrentFetches)
}

type statusError struct{ status int }

func (e *statusError) Error() string { return "unexpected status " + strconv.Itoa(e.status) }

// TestImage_ConcurrentSameImageFetchedOnce coalesces a burst of requests for one image: while the
// upstream holds the first response open, the other requests wait on the singleflight and the
// upstream is contacted only once, so the burst neither multiplies outbound traffic nor memory.
func TestImage_ConcurrentSameImageFetchedOnce(t *testing.T) {
	const waiters = 20
	allWaiting := make(chan struct{})
	proceed := make(chan struct{})
	var calls int32
	var waiting int32
	rt := &blockingTransport{
		proceed: proceed,
		onCall:  func() { atomic.AddInt32(&calls, 1) },
		body:    gopherPNGBytes(),
	}

	imageStore := imgstore.StoreMock{
		LoadFunc:   func(string) ([]byte, error) { return nil, nil },
		SaveFunc:   func(string, []byte) error { return nil },
		CommitFunc: func(string) error { return nil },
	}
	p := NewImage(Image{
		Secret:        testSecret,
		CacheExternal: true,
		ImageService:  imgstore.NewService(&imageStore, imgstore.ServiceParams{MaxSize: 5_000_000}),
		Transport:     rt,
		Timeout:       time.Minute,
	}, "remark42.example.com")
	p.flights.onWait = func() {
		if atomic.AddInt32(&waiting, 1) == waiters-1 {
			close(allWaiting)
		}
	}
	ts := httptest.NewServer(http.HandlerFunc(p.Handler))
	t.Cleanup(ts.Close)

	encoded := base64.URLEncoding.EncodeToString([]byte("http://images.example.com/same.png"))
	var wg sync.WaitGroup
	statuses := make(chan int, waiters)
	wg.Add(waiters)
	for i := 0; i < waiters; i++ {
		go func() {
			defer wg.Done()
			resp, err := http.Get(ts.URL + "/?" + signedQuery(encoded))
			if err != nil {
				statuses <- http.StatusInternalServerError
				return
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			statuses <- resp.StatusCode
		}()
	}
	<-allWaiting   // the other waiters-1 calls are parked on the singleflight
	close(proceed) // now the single RoundTrip the coalesced fetch is allowed to run
	wg.Wait()
	close(statuses)
	for status := range statuses {
		assert.Equal(t, http.StatusOK, status)
	}
	assert.Equal(t, int32(1), atomic.LoadInt32(&calls), "the upstream is fetched once for the whole burst")
}

// blockingTransport blocks once all waiters have entered RoundTrip and then answers every call with
// the same image, so a test can prove only one call was made for a coalesced burst
type blockingTransport struct {
	proceed chan struct{}
	onCall  func()
	body    []byte
}

func (rt *blockingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	rt.onCall()
	<-rt.proceed // and only one RoundTrip runs for the whole burst
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"image/png"}},
		Body:       io.NopCloser(bytes.NewReader(rt.body)),
		Request:    req,
	}
	return resp, nil
}

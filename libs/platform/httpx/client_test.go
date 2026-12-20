package httpx

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/raghavvats/distributed-order-fulfillment/libs/platform/reqctx"
)

func testClient(url string, timeout time.Duration, retries int) *Client {
	return New("test", "peer", Config{
		BaseURL: url, Timeout: timeout, MaxRetries: retries,
		BaseBackoff: time.Millisecond, MaxBackoff: 5 * time.Millisecond,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func TestRetriesIdempotentRequestsOnUnavailable(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	resp, err := testClient(srv.URL, time.Second, 2).Do(context.Background(), http.MethodPost, "/x", map[string]int{"a": 1}, Idempotent())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resp.Status != http.StatusOK || calls.Load() != 3 {
		t.Fatalf("status=%d calls=%d", resp.Status, calls.Load())
	}
}

func TestDoesNotRetryNonIdempotentRequests(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	resp, err := testClient(srv.URL, time.Second, 3).Do(context.Background(), http.MethodPost, "/x", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resp.Status != http.StatusServiceUnavailable || calls.Load() != 1 {
		t.Fatalf("status=%d calls=%d", resp.Status, calls.Load())
	}
}

func TestTimeoutIsBoundedAndReported(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		select {
		case <-time.After(500 * time.Millisecond):
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()

	start := time.Now()
	_, err := testClient(srv.URL, 30*time.Millisecond, 1).Do(context.Background(), http.MethodGet, "/slow", nil)
	if !IsTimeout(err) {
		t.Fatalf("expected timeout error, got %v", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("expected 2 attempts, got %d", calls.Load())
	}
	if time.Since(start) > 400*time.Millisecond {
		t.Fatalf("retries were not bounded: %s", time.Since(start))
	}
}

func TestPropagatesRequestMetadata(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(reqctx.HeaderRequestID) != "req-1" || r.Header.Get(reqctx.HeaderUserID) != "u-0001" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if r.Header.Get("Idempotency-Key") != "k1" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	ctx := reqctx.With(context.Background(), &reqctx.Info{RequestID: "req-1", UserID: "u-0001"})
	resp, err := testClient(srv.URL, time.Second, 0).Do(ctx, http.MethodPost, "/", nil, WithHeader("Idempotency-Key", "k1"))
	if err != nil || resp.Status != http.StatusNoContent {
		t.Fatalf("status=%v err=%v", resp, err)
	}
}

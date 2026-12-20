// Package httpx is the outbound HTTP client used for service-to-service
// calls. It applies a per-attempt timeout, bounded retries with jittered
// exponential backoff for idempotent requests, and propagates trace context,
// request ids and user ids.
package httpx

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	"github.com/raghavvats/distributed-order-fulfillment/libs/platform/metrics"
	"github.com/raghavvats/distributed-order-fulfillment/libs/platform/reqctx"
)

type Config struct {
	BaseURL     string
	Timeout     time.Duration // per attempt
	MaxRetries  int           // additional attempts after the first
	BaseBackoff time.Duration
	MaxBackoff  time.Duration
}

type Client struct {
	service string
	peer    string
	cfg     Config
	http    *http.Client
	log     *slog.Logger
}

func New(service, peer string, cfg Config, log *slog.Logger) *Client {
	if cfg.Timeout <= 0 {
		cfg.Timeout = 2 * time.Second
	}
	if cfg.BaseBackoff <= 0 {
		cfg.BaseBackoff = 50 * time.Millisecond
	}
	if cfg.MaxBackoff <= 0 {
		cfg.MaxBackoff = time.Second
	}
	transport := &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		DialContext:         (&net.Dialer{Timeout: 2 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		MaxIdleConns:        100,
		MaxIdleConnsPerHost: 50,
		IdleConnTimeout:     90 * time.Second,
	}
	return &Client{
		service: service,
		peer:    peer,
		cfg:     cfg,
		http: &http.Client{Transport: otelhttp.NewTransport(transport,
			otelhttp.WithSpanNameFormatter(func(_ string, r *http.Request) string {
				return fmt.Sprintf("%s %s %s", peer, r.Method, RouteTemplate(r.URL.Path))
			}))},
		log: log,
	}
}

func (c *Client) Peer() string { return c.peer }

// Response is a fully-read HTTP response.
type Response struct {
	Status int
	Header http.Header
	Body   []byte
}

func (r *Response) OK() bool { return r.Status >= 200 && r.Status < 300 }

// Decode unmarshals the response body into v.
func (r *Response) Decode(v any) error {
	if err := json.Unmarshal(r.Body, v); err != nil {
		return fmt.Errorf("decode response (status %d): %w", r.Status, err)
	}
	return nil
}

// Error describes a call that produced no usable response: a transport
// failure, a timeout, or retryable status codes on every attempt.
type Error struct {
	Peer     string
	Method   string
	Path     string
	Attempts int
	Timeout  bool
	Status   int
	Err      error
}

func (e *Error) Error() string {
	if e.Status != 0 {
		return fmt.Sprintf("%s %s %s: status %d after %d attempt(s)", e.Peer, e.Method, e.Path, e.Status, e.Attempts)
	}
	return fmt.Sprintf("%s %s %s: %v after %d attempt(s)", e.Peer, e.Method, e.Path, e.Err, e.Attempts)
}

func (e *Error) Unwrap() error { return e.Err }

type options struct {
	idempotent bool
	headers    http.Header
}

type Option func(*options)

// Idempotent allows the request to be retried.
func Idempotent() Option { return func(o *options) { o.idempotent = true } }

func WithHeader(k, v string) Option {
	return func(o *options) {
		if v != "" {
			o.headers.Set(k, v)
		}
	}
}

// Do sends a request with a JSON body (when body is non-nil). Non-2xx
// responses are returned as a Response, not an error, unless the status is
// retryable and every attempt failed.
func (c *Client) Do(ctx context.Context, method, path string, body any, opts ...Option) (*Response, error) {
	o := options{headers: http.Header{}}
	if method == http.MethodGet || method == http.MethodHead {
		o.idempotent = true
	}
	for _, opt := range opts {
		opt(&o)
	}

	var payload []byte
	if body != nil {
		var err error
		if raw, ok := body.([]byte); ok {
			payload = raw
		} else if payload, err = json.Marshal(body); err != nil {
			return nil, fmt.Errorf("encode request: %w", err)
		}
	}

	attempts := 1
	if o.idempotent {
		attempts += c.cfg.MaxRetries
	}

	var lastErr *Error
	for attempt := 1; attempt <= attempts; attempt++ {
		resp, err := c.attempt(ctx, method, path, payload, o.headers)
		retryable := false
		switch {
		case err != nil:
			lastErr = &Error{Peer: c.peer, Method: method, Path: path, Attempts: attempt, Err: err, Timeout: isTimeout(err)}
			retryable = ctx.Err() == nil
		case retryableStatus(resp.Status):
			lastErr = &Error{Peer: c.peer, Method: method, Path: path, Attempts: attempt, Status: resp.Status}
			retryable = true
			if attempt == attempts {
				return resp, nil
			}
		default:
			return resp, nil
		}
		if !retryable || attempt == attempts {
			break
		}
		backoff := c.backoff(attempt)
		c.log.WarnContext(ctx, "retrying downstream call",
			"peer", c.peer, "method", method, "path", path,
			"attempt", attempt, "backoff_ms", backoff.Milliseconds(), "error", lastErr.Error())
		select {
		case <-time.After(backoff):
		case <-ctx.Done():
			lastErr.Err = ctx.Err()
			return nil, lastErr
		}
	}
	return nil, lastErr
}

func (c *Client) attempt(ctx context.Context, method, path string, payload []byte, headers http.Header) (*Response, error) {
	actx, cancel := context.WithTimeout(ctx, c.cfg.Timeout)
	defer cancel()

	var rdr io.Reader
	if payload != nil {
		rdr = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(actx, method, c.cfg.BaseURL+path, rdr)
	if err != nil {
		return nil, err
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	if info := reqctx.From(ctx); info != nil {
		if info.RequestID != "" {
			req.Header.Set(reqctx.HeaderRequestID, info.RequestID)
		}
		if info.UserID != "" {
			req.Header.Set(reqctx.HeaderUserID, info.UserID)
		}
	}
	for k, vs := range headers {
		for _, v := range vs {
			req.Header.Set(k, v)
		}
	}

	start := time.Now()
	resp, err := c.http.Do(req)
	if err != nil {
		c.observe(start, outcome(err, 0))
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		c.observe(start, outcome(err, 0))
		return nil, err
	}
	c.observe(start, outcome(nil, resp.StatusCode))
	return &Response{Status: resp.StatusCode, Header: resp.Header, Body: body}, nil
}

func (c *Client) observe(start time.Time, outcome string) {
	metrics.ClientRequests.WithLabelValues(c.service, c.peer, outcome).Inc()
	metrics.ClientDuration.WithLabelValues(c.service, c.peer).Observe(time.Since(start).Seconds())
}

func (c *Client) backoff(attempt int) time.Duration {
	d := c.cfg.BaseBackoff << (attempt - 1)
	if d > c.cfg.MaxBackoff {
		d = c.cfg.MaxBackoff
	}
	// Full jitter in [d/2, d).
	return d/2 + time.Duration(rand.Int64N(int64(d/2)+1))
}

func retryableStatus(code int) bool {
	return code == http.StatusBadGateway || code == http.StatusServiceUnavailable ||
		code == http.StatusGatewayTimeout || code == http.StatusTooManyRequests
}

func isTimeout(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

func outcome(err error, status int) string {
	switch {
	case err != nil && isTimeout(err):
		return "timeout"
	case err != nil:
		return "error"
	case status >= 500:
		return "5xx"
	case status >= 400:
		return "4xx"
	default:
		return "2xx"
	}
}

// IsTimeout reports whether err is an httpx.Error caused by a timeout.
func IsTimeout(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Timeout
}

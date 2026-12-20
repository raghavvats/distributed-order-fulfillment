// Package httpserver provides the router and middleware stack shared by all
// services: request ids, tracing, Prometheus metrics, access logs and
// panic recovery.
package httpserver

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"runtime/debug"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/raghavvats/distributed-order-fulfillment/libs/platform/errtrace"
	"github.com/raghavvats/distributed-order-fulfillment/libs/platform/metrics"
	"github.com/raghavvats/distributed-order-fulfillment/libs/platform/reqctx"
)

// HandlerFunc is an HTTP handler that may return an error. *Error values are
// rendered as client errors; anything else becomes a 500 and is logged with
// its exception type and stack trace.
type HandlerFunc func(w http.ResponseWriter, r *http.Request) error

type Router struct {
	service string
	log     *slog.Logger
	mux     *http.ServeMux
	health  func(r *http.Request) error
}

func NewRouter(service string, log *slog.Logger) *Router {
	return &Router{service: service, log: log, mux: http.NewServeMux()}
}

// SetHealthCheck installs a readiness probe used by /healthz.
func (rt *Router) SetHealthCheck(fn func(r *http.Request) error) { rt.health = fn }

// Handle registers h for a Go 1.22+ mux pattern such as "POST /orders/{id}".
func (rt *Router) Handle(pattern string, h HandlerFunc) {
	rt.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		info := reqctx.From(r.Context())
		if info != nil {
			info.Endpoint = pattern
		}
		span := trace.SpanFromContext(r.Context())
		span.SetName(pattern)
		span.SetAttributes(attribute.String("http.route", pattern))

		defer func() {
			if rec := recover(); rec != nil {
				if info != nil {
					info.Exception = fmt.Sprintf("%T", rec)
					info.Stacktrace = fmt.Sprintf("panic: %v\n\n%s", rec, debug.Stack())
				}
				span.SetStatus(codes.Error, fmt.Sprint(rec))
				writeError(w, NewError(http.StatusInternalServerError, "internal_error", "internal server error"))
			}
		}()

		err := h(w, r)
		if err == nil {
			return
		}
		var apiErr *Error
		if errors.As(err, &apiErr) {
			writeError(w, apiErr)
			if apiErr.Status >= 500 {
				span.SetStatus(codes.Error, apiErr.Message)
			}
			return
		}
		if info != nil {
			info.Exception = errtrace.TypeName(err)
			info.Stacktrace = errtrace.Stack(err, string(debug.Stack()))
		}
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		writeError(w, NewError(http.StatusInternalServerError, "internal_error", "internal server error"))
	})
}

// Handler returns the full middleware chain wrapped around the routes.
func (rt *Router) Handler() http.Handler {
	metricsHandler := promhttp.Handler()
	app := rt.instrument(rt.mux)
	// A plain dispatcher rather than a ServeMux: otelhttp names the server
	// span after r.Pattern, which a catch-all mux would set to "/".
	root := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/metrics":
			metricsHandler.ServeHTTP(w, r)
		case r.Method == http.MethodGet && r.URL.Path == "/healthz":
			if rt.health != nil {
				if err := rt.health(r); err != nil {
					_ = WriteJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "unavailable", "error": err.Error()})
					return
				}
			}
			_ = WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
		default:
			app.ServeHTTP(w, r)
		}
	})

	return otelhttp.NewHandler(root, rt.service,
		otelhttp.WithFilter(func(r *http.Request) bool {
			return r.URL.Path != "/metrics" && r.URL.Path != "/healthz"
		}),
	)
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	if s.status == 0 {
		s.status = code
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(b []byte) (int, error) {
	if s.status == 0 {
		s.status = http.StatusOK
	}
	return s.ResponseWriter.Write(b)
}

func (rt *Router) instrument(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		info := &reqctx.Info{
			RequestID: r.Header.Get(reqctx.HeaderRequestID),
			UserID:    r.Header.Get(reqctx.HeaderUserID),
		}
		if info.RequestID == "" {
			info.RequestID = uuid.NewString()
		}
		w.Header().Set(reqctx.HeaderRequestID, info.RequestID)
		ctx := reqctx.With(r.Context(), info)
		trace.SpanFromContext(ctx).SetAttributes(
			attribute.String("request.id", info.RequestID),
			attribute.String("user.id", info.UserID),
		)

		rec := &statusRecorder{ResponseWriter: w}
		next.ServeHTTP(rec, r.WithContext(ctx))
		if rec.status == 0 {
			rec.status = http.StatusOK
		}
		if info.Endpoint == "" {
			info.Endpoint = "unmatched"
		}

		elapsed := time.Since(start)
		status := strconv.Itoa(rec.status)
		metrics.HTTPRequests.WithLabelValues(rt.service, status).Inc()
		metrics.HTTPDuration.WithLabelValues(rt.service).Observe(elapsed.Seconds())

		level := slog.LevelInfo
		switch {
		case rec.status >= 500:
			level = slog.LevelError
		case rec.status >= 400:
			level = slog.LevelWarn
		}
		attrs := []slog.Attr{
			slog.String("endpoint", info.Endpoint),
			slog.Int("status", rec.status),
			slog.String("method", r.Method),
			slog.String("path", r.URL.Path),
			slog.Float64("duration_ms", float64(elapsed.Microseconds())/1000),
		}
		if info.Exception != "" {
			attrs = append(attrs,
				slog.String("exception", info.Exception),
				slog.String("stacktrace", info.Stacktrace),
			)
		}
		rt.log.LogAttrs(ctx, level, "request completed", attrs...)
	})
}

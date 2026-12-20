// Package logging builds the structured JSON logger shared by all services.
//
// Every line carries the fields ts, service, level, msg, endpoint, status,
// request_id, user_id and trace_id so log pipelines can rely on a fixed shape.
package logging

import (
	"context"
	"log/slog"
	"os"
	"strings"
	"time"

	"go.opentelemetry.io/otel/trace"

	"github.com/raghavvats/distributed-order-fulfillment/libs/platform/reqctx"
)

func New(service, level string) *slog.Logger {
	opts := &slog.HandlerOptions{
		Level: parseLevel(level),
		ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
			if len(groups) > 0 {
				return a
			}
			switch a.Key {
			case slog.TimeKey:
				return slog.String("ts", a.Value.Time().UTC().Format(time.RFC3339Nano))
			case slog.LevelKey:
				lvl, _ := a.Value.Any().(slog.Level)
				return slog.String("level", levelName(lvl))
			case slog.MessageKey:
				return slog.String("msg", a.Value.String())
			}
			return a
		},
	}
	h := slog.NewJSONHandler(os.Stdout, opts)
	return slog.New(&contextHandler{inner: h.WithAttrs([]slog.Attr{slog.String("service", service)})})
}

func parseLevel(s string) slog.Level {
	switch strings.ToLower(s) {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

func levelName(l slog.Level) string {
	switch {
	case l >= slog.LevelError:
		return "error"
	case l >= slog.LevelWarn:
		return "warning"
	case l >= slog.LevelInfo:
		return "info"
	default:
		return "debug"
	}
}

// contextHandler fills in the request-scoped fields from the context and
// guarantees that the standard keys are always present.
type contextHandler struct {
	inner slog.Handler
}

func (h *contextHandler) Enabled(ctx context.Context, l slog.Level) bool {
	return h.inner.Enabled(ctx, l)
}

func (h *contextHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &contextHandler{inner: h.inner.WithAttrs(attrs)}
}

func (h *contextHandler) WithGroup(name string) slog.Handler {
	return &contextHandler{inner: h.inner.WithGroup(name)}
}

func (h *contextHandler) Handle(ctx context.Context, r slog.Record) error {
	present := map[string]bool{}
	r.Attrs(func(a slog.Attr) bool {
		present[a.Key] = true
		return true
	})

	info := reqctx.From(ctx)
	add := func(key string, v slog.Value) {
		if !present[key] {
			r.AddAttrs(slog.Attr{Key: key, Value: v})
		}
	}
	var requestID, userID, endpoint string
	if info != nil {
		requestID, userID, endpoint = info.RequestID, info.UserID, info.Endpoint
	}
	add("endpoint", slog.StringValue(endpoint))
	add("status", slog.AnyValue(nil))
	add("request_id", slog.StringValue(requestID))
	add("user_id", slog.StringValue(userID))

	traceID := ""
	if sc := trace.SpanContextFromContext(ctx); sc.HasTraceID() {
		traceID = sc.TraceID().String()
	}
	add("trace_id", slog.StringValue(traceID))
	return h.inner.Handle(ctx, r)
}

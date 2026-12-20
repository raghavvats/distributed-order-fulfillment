// Package reqctx carries per-request metadata (request id, user id, route)
// through a context so that logs and outbound calls can include it.
package reqctx

import "context"

const (
	HeaderRequestID = "X-Request-ID"
	HeaderUserID    = "X-User-ID"
)

// Info is mutable on purpose: the router fills in Endpoint once a route
// matches, and the error adapter records failures for the access log.
type Info struct {
	RequestID  string
	UserID     string
	Endpoint   string
	Exception  string
	Stacktrace string
}

type ctxKey struct{}

func With(ctx context.Context, info *Info) context.Context {
	return context.WithValue(ctx, ctxKey{}, info)
}

func From(ctx context.Context) *Info {
	if info, ok := ctx.Value(ctxKey{}).(*Info); ok {
		return info
	}
	return nil
}

// Background returns a context for background jobs, tagged with a job
// name in place of an HTTP route.
func Background(ctx context.Context, job string) context.Context {
	return With(ctx, &Info{Endpoint: "job:" + job})
}

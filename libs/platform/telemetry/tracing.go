// Package telemetry configures OpenTelemetry tracing with an OTLP/HTTP
// exporter (Jaeger accepts OTLP natively).
package telemetry

import (
	"context"
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"

	"github.com/raghavvats/distributed-order-fulfillment/libs/platform/config"
)

// InitTracing installs a global tracer provider whose service.name matches
// the service label used in metrics and logs. The returned function flushes
// pending spans.
func InitTracing(ctx context.Context, service, version string) (func(context.Context) error, error) {
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{}, propagation.Baggage{},
	))
	if !config.Bool("OTEL_ENABLED", true) {
		return func(context.Context) error { return nil }, nil
	}

	endpoint := strings.TrimRight(config.String("OTEL_EXPORTER_OTLP_ENDPOINT", "http://jaeger:4318"), "/")
	exp, err := otlptracehttp.New(ctx,
		otlptracehttp.WithEndpointURL(endpoint+"/v1/traces"),
		otlptracehttp.WithTimeout(5*time.Second),
	)
	if err != nil {
		return nil, err
	}
	res := resource.NewSchemaless(
		attribute.String("service.name", service),
		attribute.String("service.version", version),
		attribute.String("deployment.environment", config.String("DEPLOY_ENV", "local")),
	)
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(exp),
		sdktrace.WithResource(res),
		sdktrace.WithSampler(sdktrace.ParentBased(sdktrace.AlwaysSample())),
	)
	otel.SetTracerProvider(tp)
	return tp.Shutdown, nil
}

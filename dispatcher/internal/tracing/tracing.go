// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

package tracing

import (
	"context"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/trace"
)

// Init sets up the OpenTelemetry tracer provider with an OTLP HTTP exporter.
// Configuration is driven by standard OTEL env vars:
//   - OTEL_EXPORTER_OTLP_TRACES_ENDPOINT (e.g. http://alloy:4318/v1/traces)
//   - OTEL_EXPORTER_OTLP_TRACES_PROTOCOL (e.g. http/protobuf)
//   - OTEL_SERVICE_NAME (e.g. comfyui-dispatcher)
//
// Returns a shutdown function that flushes remaining spans.
func Init(ctx context.Context) (shutdown func(context.Context) error, err error) {
	exporter, err := otlptracehttp.New(ctx)
	if err != nil {
		return nil, err
	}

	tp := trace.NewTracerProvider(
		trace.WithBatcher(exporter),
	)

	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.TraceContext{})

	return tp.Shutdown, nil
}

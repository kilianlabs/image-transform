package logging

import (
	"context"
	"regexp"

	"go.opentelemetry.io/otel/attribute"
	otellog "go.opentelemetry.io/otel/log"
	sdklog "go.opentelemetry.io/otel/sdk/log"
)

// Accept opaque upstream IDs and chi's generated hostname/random-counter IDs.
var requestID = regexp.MustCompile(`^([A-Za-z0-9_-]+|[A-Za-z0-9.-]+/[A-Za-z0-9]{10}-[0-9]{6,})$`)

type exportRecords struct{ *sdklog.BatchProcessor }

func (exportRecords) Enabled(_ context.Context, p sdklog.EnabledParameters) bool {
	return p.Severity >= otellog.SeverityInfo
}

// Only service events enter the export queue. In particular, slog.SetDefault
// also receives arbitrary text from packages using the standard log package.
func (p exportRecords) OnEmit(ctx context.Context, r *sdklog.Record) error {
	var serviceEvent bool
	fields := make([]attribute.KeyValue, 0, r.AttributesLen())
	r.WalkAttributes(func(a attribute.KeyValue) bool {
		if exportField(a) {
			fields = append(fields, a)
			if a.Key == "event" {
				serviceEvent = true
			}
		}
		return true
	})
	if !serviceEvent {
		return nil
	}
	r.SetAttributes(fields...)
	return p.BatchProcessor.OnEmit(ctx, r)
}

func exportField(a attribute.KeyValue) bool {
	switch a.Key {
	case "event":
		switch a.Value.AsString() {
		case "service_listening", "service_stopped", "http_request", "image_request_failed":
			return true
		}
	case "request_id":
		id := a.Value.AsString()
		return len(id) <= 128 && requestID.MatchString(id)
	case "path":
		switch a.Value.AsString() {
		case "/api/inspect", "/api/transform", "/api/openapi.json", "/health":
			return true
		}
	case "method":
		switch a.Value.AsString() {
		case "GET", "HEAD", "POST", "PUT", "DELETE", "PATCH", "OPTIONS", "CONNECT", "TRACE":
			return true
		}
	case "operation", "error_type", "proto", "status", "size", "duration_ms":
		return true
	}
	return false
}

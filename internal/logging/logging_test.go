package logging

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/kilianlabs/image-transform/internal/httpapi"
	"github.com/kilianlabs/image-transform/internal/imageproc"
	"github.com/kilianlabs/image-transform/internal/service"
	"go.opentelemetry.io/otel"
	collectorpb "go.opentelemetry.io/proto/slim/otlp/collector/logs/v1"
	commonpb "go.opentelemetry.io/proto/slim/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/slim/otlp/logs/v1"
	"google.golang.org/protobuf/proto"
)

func resetLogging(t *testing.T) {
	t.Helper()
	logger, handler := slog.Default(), otel.GetErrorHandler()
	t.Cleanup(func() {
		slog.SetDefault(logger)
		otel.SetErrorHandler(handler)
	})
	for _, k := range []string{"OTEL_EXPORTER_OTLP_LOGS_ENDPOINT", "OTEL_EXPORTER_OTLP_LOGS_HEADERS", "OTEL_EXPORTER_OTLP_HEADERS"} {
		t.Setenv(k, "")
	}
}

func TestExportOptIn(t *testing.T) {
	resetLogging(t)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://unused.invalid")
	t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "ignored-while-disabled")
	var output bytes.Buffer
	stop, err := Start(&output)
	if err != nil {
		t.Fatal(err)
	}
	slog.Info("Image Transform stopped")
	stop()
	if !strings.Contains(output.String(), `"service":"image-transform"`) {
		t.Fatalf("missing stdout record: %s", &output)
	}
}

func TestInvalidExportSettings(t *testing.T) {
	resetLogging(t)
	for _, tc := range []struct{ endpoint, headers string }{
		{"collector:4318/v1/logs", ""},
		{"https://collector", ""},
		{"http://secret-user@collector/v1/logs", ""},
		{"http://collector/v1/logs?token=secret", ""},
		{"http://collector:65536/v1/logs", ""},
		{"http://collector/v1/logs", "Authorization=secret%0D%0A"},
		{"http://collector/v1/logs", "secret"},
	} {
		t.Setenv("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT", tc.endpoint)
		t.Setenv("OTEL_EXPORTER_OTLP_LOGS_HEADERS", tc.headers)
		if _, err := Start(io.Discard); err == nil || strings.Contains(err.Error(), "secret") {
			t.Fatalf("expected a sanitized configuration error, got %v", err)
		}
	}
}

type failingRunner struct{}

func (failingRunner) Run(context.Context, io.Reader, *imageproc.Options) (*service.Result, error) {
	return nil, errors.New("private-codec-error")
}

func field(attrs []*commonpb.KeyValue, key string) *commonpb.AnyValue {
	for _, attr := range attrs {
		if attr.GetKey() == key {
			return attr.GetValue()
		}
	}
	return nil
}

func TestHTTPLogsReachReceiver(t *testing.T) {
	resetLogging(t)
	var mu sync.Mutex
	var records []*logspb.LogRecord
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/prefix/v1/logs" || r.Header.Get("Content-Type") != "application/x-protobuf" ||
			r.Header.Get("Authorization") != "Bearer abc+123" {
			t.Error("unexpected OTLP request or authentication")
		}
		data, err := io.ReadAll(r.Body)
		if err != nil || bytes.Contains(data, []byte("private-")) {
			t.Error("invalid or unfiltered export")
		}
		var batch collectorpb.ExportLogsServiceRequest
		if err := proto.Unmarshal(data, &batch); err != nil {
			t.Error(err)
		}
		for _, resource := range batch.GetResourceLogs() {
			if field(resource.GetResource().GetAttributes(), "service.name").GetStringValue() != serviceName {
				t.Error("missing service.name")
			}
			for _, scope := range resource.GetScopeLogs() {
				mu.Lock()
				records = append(records, scope.GetLogRecords()...)
				mu.Unlock()
			}
		}
		w.Header().Set("Content-Type", "application/x-protobuf")
	}))
	defer server.Close()
	t.Setenv("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT", server.URL+"/prefix/v1/logs")
	t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "Authorization=fallback")
	t.Setenv("OTEL_EXPORTER_OTLP_LOGS_HEADERS", "Authorization=Bearer%20abc+123")
	var local bytes.Buffer
	stop, err := Start(&local)
	if err != nil {
		t.Fatal(err)
	}
	app := httpapi.New(failingRunner{}, nil)
	req := httptest.NewRequest("POST", "/api/inspect", strings.NewReader("private-body"))
	req.Header.Set("X-Request-ID", "smoke-123")
	req.Header.Set("Authorization", "private-credential")
	req.Header.Set("Content-Type", "application/octet-stream")
	app.Handler.ServeHTTP(httptest.NewRecorder(), req)
	req = httptest.NewRequest("GET", "/private-filename?private-query", nil)
	req.Header.Set("X-Request-ID", "private-email@example.invalid")
	app.Handler.ServeHTTP(httptest.NewRecorder(), req)
	slog.Info("private-library-diagnostic")
	slog.Error("Image Transform stopped", "event", "service_stopped", "error", "private-error")
	stop()

	mu.Lock()
	defer mu.Unlock()
	if !strings.Contains(local.String(), "private-library-diagnostic") || !strings.Contains(local.String(), "smoke-123") {
		t.Fatal("local logs missing")
	}
	if len(records) != 4 {
		t.Fatalf("got %d exported records, want failure, two access records and final shutdown", len(records))
	}
	failure, access := records[0], records[1]
	if field(failure.GetAttributes(), "request_id").GetStringValue() != "smoke-123" ||
		field(failure.GetAttributes(), "operation").GetStringValue() != "inspect" ||
		field(failure.GetAttributes(), "error_type").GetStringValue() != "urn:image-transform:error:internal" {
		t.Errorf("unexpected failure: %v", failure)
	}
	if field(access.GetAttributes(), "request_id").GetStringValue() != "smoke-123" ||
		field(access.GetAttributes(), "event").GetStringValue() != "http_request" ||
		field(access.GetAttributes(), "path").GetStringValue() != "/api/inspect" ||
		field(access.GetAttributes(), "status").GetIntValue() != 500 {
		t.Errorf("unexpected access log: %v", access)
	}
	if records[3].GetBody().GetStringValue() != "Image Transform stopped" {
		t.Errorf("unexpected shutdown record: %v", records[3])
	}
}

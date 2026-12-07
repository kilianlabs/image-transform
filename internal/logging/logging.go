// Package logging configures the service's stdout and OTLP log outputs.
package logging

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/contrib/bridges/otelslog"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploghttp"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	"go.opentelemetry.io/otel/sdk/resource"
	"golang.org/x/net/http/httpguts"
)

const serviceName = "image-transform"
const exportTimeout = 3 * time.Second

// Start installs the process logger and returns a bounded shutdown flush.
func Start(stdout io.Writer) (func(), error) {
	local := slog.New(slog.NewJSONHandler(stdout, nil)).With("service", serviceName)
	slog.SetDefault(local)
	endpoint := os.Getenv("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT")
	if endpoint == "" {
		return func() {}, nil
	}
	u, err := url.Parse(endpoint)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" ||
		u.Path == "" || u.User != nil || strings.ContainsAny(endpoint, "?#") {
		return nil, errors.New("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT must be a full HTTP(S) logs URL without credentials, query or fragment")
	}
	if port := u.Port(); port != "" {
		if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
			return nil, errors.New("invalid OTEL_EXPORTER_OTLP_LOGS_ENDPOINT port")
		}
	}
	headers, err := exportHeaders()
	if err != nil {
		return nil, err
	}
	// Exporter errors can include the receiver's response. Report them locally
	// without feeding diagnostics or echoed credentials back to the receiver.
	otel.SetErrorHandler(otel.ErrorHandlerFunc(func(error) { local.Warn("OTLP log export error") }))
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	client := &http.Client{
		Transport: transport,
		Timeout:   exportTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	exporter, err := otlploghttp.New(context.Background(),
		otlploghttp.WithEndpointURL(endpoint), otlploghttp.WithHeaders(headers),
		otlploghttp.WithHTTPClient(client), otlploghttp.WithMaxResponseSize(64<<10),
		otlploghttp.WithRetry(otlploghttp.RetryConfig{
			Enabled: true, InitialInterval: 200 * time.Millisecond, MaxInterval: time.Second, MaxElapsedTime: exportTimeout,
		}),
	)
	if err != nil {
		return nil, errors.New("cannot initialize OTLP log export")
	}
	batch := sdklog.NewBatchProcessor(exporter, sdklog.WithMaxQueueSize(1024),
		sdklog.WithExportMaxBatchSize(64), sdklog.WithExportTimeout(exportTimeout))
	provider := sdklog.NewLoggerProvider(
		sdklog.WithResource(resource.NewSchemaless(attribute.String("service.name", serviceName))),
		sdklog.WithProcessor(exportRecords{batch}),
	)
	remote := otelslog.NewHandler(serviceName, otelslog.WithLoggerProvider(provider))
	slog.SetDefault(slog.New(slog.NewMultiHandler(local.Handler(), remote)))
	return func() {
		ctx, cancel := context.WithTimeout(context.Background(), exportTimeout)
		defer cancel()
		if err := provider.Shutdown(ctx); err != nil {
			local.Warn("OTLP log delivery incomplete at shutdown")
		}
		transport.CloseIdleConnections()
	}, nil
}

func exportHeaders() (map[string]string, error) {
	raw := os.Getenv("OTEL_EXPORTER_OTLP_LOGS_HEADERS")
	if raw == "" {
		raw = os.Getenv("OTEL_EXPORTER_OTLP_HEADERS")
	}
	headers := make(map[string]string)
	if raw == "" {
		return headers, nil
	}
	for pair := range strings.SplitSeq(raw, ",") {
		key, value, ok := strings.Cut(pair, "=")
		key = strings.TrimSpace(key)
		value, err := url.PathUnescape(strings.TrimSpace(value))
		if !ok || err != nil || !httpguts.ValidHeaderFieldName(key) || !httpguts.ValidHeaderFieldValue(value) {
			return nil, errors.New("invalid OTLP export headers")
		}
		headers[http.CanonicalHeaderKey(key)] = value
	}
	return headers, nil
}

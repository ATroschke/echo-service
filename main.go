package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"math/big"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/exporters/prometheus"
	otelmetric "go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.26.0"
	"go.opentelemetry.io/otel/trace"
)

const serviceName = "echo-service"

var (
	tracer          trace.Tracer
	meter           otelmetric.Meter
	logger          *slog.Logger
	requestCounter  otelmetric.Int64Counter
	computeDuration otelmetric.Float64Histogram
)

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer cancel()

	logger = slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)

	shutdown, err := initTelemetry(ctx)
	if err != nil {
		logger.Error("failed to init telemetry", "error", err)
		os.Exit(1)
	}
	defer shutdown(context.Background())

	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", handleHealth)
	mux.HandleFunc("GET /echo", handleEcho)
	mux.HandleFunc("GET /fibonacci", handleFibonacci)
	mux.HandleFunc("GET /prime", handlePrime)
	mux.HandleFunc("GET /matrix", handleMatrix)
	mux.Handle("GET /metrics", promhttp.Handler())

	handler := otelhttp.NewHandler(mux, "server",
		otelhttp.WithMessageEvents(otelhttp.ReadEvents, otelhttp.WriteEvents),
	)

	srv := &http.Server{
		Addr:    ":8080",
		Handler: handler,
	}

	go func() {
		logger.Info("starting echo-service", "addr", ":8080")
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logger.Error("server error", "error", err)
		}
	}()

	<-ctx.Done()
	logger.Info("shutting down")
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer shutdownCancel()
	srv.Shutdown(shutdownCtx)
}

func initTelemetry(ctx context.Context) (func(context.Context) error, error) {
	res, err := resource.New(ctx,
		resource.WithAttributes(
			semconv.ServiceName(serviceName),
			semconv.ServiceVersion("1.0.0"),
		),
	)
	if err != nil {
		return nil, err
	}

	// Traces -> Tempo via OTLP gRPC
	tempoEndpoint := os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT")
	if tempoEndpoint == "" {
		tempoEndpoint = "tempo.monitoring:4317"
	}
	traceExporter, err := otlptracegrpc.New(ctx,
		otlptracegrpc.WithEndpoint(tempoEndpoint),
		otlptracegrpc.WithInsecure(),
	)
	if err != nil {
		return nil, err
	}
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(traceExporter),
		sdktrace.WithResource(res),
	)
	otel.SetTracerProvider(tp)
	tracer = tp.Tracer(serviceName)

	// Metrics -> Prometheus scrape
	promExporter, err := prometheus.New()
	if err != nil {
		return nil, err
	}
	mp := metric.NewMeterProvider(
		metric.WithReader(promExporter),
		metric.WithResource(res),
	)
	otel.SetMeterProvider(mp)
	meter = mp.Meter(serviceName)

	requestCounter, _ = meter.Int64Counter("echo_requests_total",
		otelmetric.WithDescription("Total requests by endpoint"),
	)
	computeDuration, _ = meter.Float64Histogram("echo_compute_duration_seconds",
		otelmetric.WithDescription("Compute duration by operation"),
	)

	return func(ctx context.Context) error {
		tp.Shutdown(ctx)
		mp.Shutdown(ctx)
		return nil
	}, nil
}

func handleHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

func handleEcho(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	_, span := tracer.Start(ctx, "echo")
	defer span.End()

	requestCounter.Add(ctx, 1, otelmetric.WithAttributes(attribute.String("endpoint", "echo")))
	logger.InfoContext(ctx, "echo request", "remote", r.RemoteAddr, "host", r.Host)

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"method":  r.Method,
		"path":    r.URL.Path,
		"headers": r.Header,
		"query":   r.URL.Query(),
		"host":    r.Host,
		"remote":  r.RemoteAddr,
		"time":    time.Now().UTC().Format(time.RFC3339),
	})
}

func handleFibonacci(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ctx, span := tracer.Start(ctx, "fibonacci")
	defer span.End()

	n, _ := strconv.Atoi(r.URL.Query().Get("n"))
	if n < 0 || n > 10000 {
		n = 10
	}
	span.SetAttributes(attribute.Int("fibonacci.n", n))
	requestCounter.Add(ctx, 1, otelmetric.WithAttributes(attribute.String("endpoint", "fibonacci")))

	start := time.Now()
	a, b := big.NewInt(0), big.NewInt(1)
	for i := 2; i <= n; i++ {
		a.Add(a, b)
		a, b = b, a
	}
	result := b
	duration := time.Since(start).Seconds()

	computeDuration.Record(ctx, duration, otelmetric.WithAttributes(attribute.String("operation", "fibonacci")))
	logger.InfoContext(ctx, "fibonacci computed", "n", n, "duration_ms", duration*1000)

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"n":           n,
		"result":      result.String(),
		"duration_ms": duration * 1000,
	})
}

func handlePrime(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ctx, span := tracer.Start(ctx, "prime-check")
	defer span.End()

	n, _ := strconv.ParseInt(r.URL.Query().Get("n"), 10, 64)
	if n < 2 {
		n = 7
	}
	span.SetAttributes(attribute.Int64("prime.n", n))
	requestCounter.Add(ctx, 1, otelmetric.WithAttributes(attribute.String("endpoint", "prime")))

	start := time.Now()
	isPrime := big.NewInt(n).ProbablyPrime(20)
	duration := time.Since(start).Seconds()

	computeDuration.Record(ctx, duration, otelmetric.WithAttributes(attribute.String("operation", "prime")))
	logger.InfoContext(ctx, "prime check", "n", n, "is_prime", isPrime, "duration_ms", duration*1000)

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"n":           n,
		"is_prime":    isPrime,
		"duration_ms": duration * 1000,
	})
}

func handleMatrix(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ctx, span := tracer.Start(ctx, "matrix-multiply")
	defer span.End()

	size, _ := strconv.Atoi(r.URL.Query().Get("size"))
	if size < 2 || size > 500 {
		size = 100
	}
	span.SetAttributes(attribute.Int("matrix.size", size))
	requestCounter.Add(ctx, 1, otelmetric.WithAttributes(attribute.String("endpoint", "matrix")))

	start := time.Now()
	a := make([][]float64, size)
	b := make([][]float64, size)
	c := make([][]float64, size)
	for i := range a {
		a[i] = make([]float64, size)
		b[i] = make([]float64, size)
		c[i] = make([]float64, size)
		for j := range a[i] {
			a[i][j] = float64(i+j) * 0.1
			b[i][j] = float64(i*j+1) * 0.1
		}
	}
	for i := 0; i < size; i++ {
		for j := 0; j < size; j++ {
			sum := 0.0
			for k := 0; k < size; k++ {
				sum += a[i][k] * b[k][j]
			}
			c[i][j] = sum
		}
	}
	checksum := 0.0
	for i := range c {
		for j := range c[i] {
			checksum += c[i][j]
		}
	}
	duration := time.Since(start).Seconds()

	computeDuration.Record(ctx, duration, otelmetric.WithAttributes(attribute.String("operation", "matrix")))
	logger.InfoContext(ctx, "matrix multiply", "size", size, "duration_ms", duration*1000)

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"size":        size,
		"checksum":    checksum,
		"duration_ms": duration * 1000,
	})
}

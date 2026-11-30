package storage

import (
	"context"
	"errors"
	"log/slog"
	"time"

	storagev1 "github.com/aegis/aegis/pkg/proto/generated/storage/v1"
	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type Metrics struct {
	requests  *prometheus.CounterVec
	errors    *prometheus.CounterVec
	duration  *prometheus.HistogramVec
	bytes     *prometheus.CounterVec
	inFlight  prometheus.Gauge
	statsDesc []*prometheus.Desc
	store     Store
}

func NewMetrics(registerer prometheus.Registerer, store Store) (*Metrics, error) {
	if registerer == nil || store == nil {
		return nil, errors.New("Prometheus registerer and storage store are required")
	}
	metrics := &Metrics{
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "aegis",
			Subsystem: "storage",
			Name:      "requests_total",
			Help:      "Total storage RPC requests by method and gRPC status.",
		}, []string{"method", "code"}),
		errors: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "aegis",
			Subsystem: "storage",
			Name:      "request_errors_total",
			Help:      "Total failed storage RPC requests by method.",
		}, []string{"method"}),
		duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: "aegis",
			Subsystem: "storage",
			Name:      "request_duration_seconds",
			Help:      "Storage RPC request duration in seconds.",
			Buckets:   prometheus.DefBuckets,
		}, []string{"method"}),
		bytes: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "aegis",
			Subsystem: "storage",
			Name:      "bytes_transferred_total",
			Help:      "Shard payload bytes transferred by storage RPC and direction.",
		}, []string{"method", "direction"}),
		inFlight: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: "aegis",
			Subsystem: "storage",
			Name:      "in_flight_requests",
			Help:      "Storage RPC requests currently being handled.",
		}),
		store: store,
		statsDesc: []*prometheus.Desc{
			prometheus.NewDesc("aegis_storage_shards", "Number of stored shards.", nil, nil),
			prometheus.NewDesc("aegis_storage_bytes", "Bytes of shard data stored.", nil, nil),
			prometheus.NewDesc("aegis_storage_available_bytes", "Available bytes on the storage backend.", nil, nil),
			prometheus.NewDesc("aegis_storage_used_bytes", "Bytes used by the storage backend.", nil, nil),
		},
	}
	collectors := []prometheus.Collector{
		metrics.requests,
		metrics.errors,
		metrics.duration,
		metrics.bytes,
		metrics.inFlight,
		metrics,
	}
	registered := make([]prometheus.Collector, 0, len(collectors))
	for _, collector := range collectors {
		if err := registerer.Register(collector); err != nil {
			for _, prior := range registered {
				registerer.Unregister(prior)
			}
			return nil, err
		}
		registered = append(registered, collector)
	}
	return metrics, nil
}

func (m *Metrics) Describe(ch chan<- *prometheus.Desc) {
	for _, descriptor := range m.statsDesc {
		ch <- descriptor
	}
}

func (m *Metrics) Collect(ch chan<- prometheus.Metric) {
	stats := m.store.Stats()
	values := []float64{
		float64(stats.TotalShards),
		float64(stats.TotalBytes),
		float64(stats.AvailableBytes),
		float64(stats.UsedBytes),
	}
	for index, value := range values {
		ch <- prometheus.MustNewConstMetric(m.statsDesc[index], prometheus.GaugeValue, value)
	}
}

func (m *Metrics) observe(method string, started time.Time, err error) {
	code := status.Code(err).String()
	m.requests.WithLabelValues(method, code).Inc()
	if err != nil {
		m.errors.WithLabelValues(method).Inc()
	}
	m.duration.WithLabelValues(method).Observe(time.Since(started).Seconds())
}

func (m *Metrics) recordBytes(method, direction string, size int64) {
	if size > 0 {
		m.bytes.WithLabelValues(method, direction).Add(float64(size))
	}
}

func receivedBytes(request any) int64 {
	if put, ok := request.(*storagev1.PutRequest); ok {
		return int64(len(put.GetData()))
	}
	return 0
}

func sentBytes(response any) int64 {
	if get, ok := response.(*storagev1.GetResponse); ok {
		return int64(len(get.GetData()))
	}
	return 0
}

type requestLimiter struct {
	active  chan struct{}
	queued  chan struct{}
	timeout time.Duration
}

func newRequestLimiter(maxConcurrent, maxQueued int) *requestLimiter {
	return &requestLimiter{
		active:  make(chan struct{}, maxConcurrent),
		queued:  make(chan struct{}, maxConcurrent+maxQueued),
		timeout: 30 * time.Second,
	}
}

func (l *requestLimiter) acquire(ctx context.Context) (func(), error) {
	select {
	case l.queued <- struct{}{}:
	default:
		return nil, status.Error(codes.ResourceExhausted, "storage request queue is full")
	}

	timer := time.NewTimer(l.timeout)
	defer timer.Stop()
	select {
	case l.active <- struct{}{}:
		return func() {
			<-l.active
			<-l.queued
		}, nil
	case <-ctx.Done():
		<-l.queued
		return nil, status.FromContextError(ctx.Err()).Err()
	case <-timer.C:
		<-l.queued
		return nil, status.Error(codes.ResourceExhausted, "storage request timed out waiting for capacity")
	}
}

func unaryInterceptor(metrics *Metrics, logger *slog.Logger, limiter *requestLimiter) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, request any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		release, err := limiter.acquire(ctx)
		if err != nil {
			metrics.observe(info.FullMethod, time.Now(), err)
			return nil, err
		}
		defer release()
		metrics.inFlight.Inc()
		defer metrics.inFlight.Dec()
		started := time.Now()
		response, err := handler(ctx, request)
		metrics.recordBytes(info.FullMethod, "received", receivedBytes(request))
		metrics.recordBytes(info.FullMethod, "sent", sentBytes(response))
		metrics.observe(info.FullMethod, started, err)
		logger.Info("storage RPC completed", "method", info.FullMethod, "code", status.Code(err), "duration", time.Since(started))
		return response, err
	}
}

func streamInterceptor(metrics *Metrics, logger *slog.Logger, limiter *requestLimiter) grpc.StreamServerInterceptor {
	return func(server any, stream grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		release, err := limiter.acquire(stream.Context())
		if err != nil {
			metrics.observe(info.FullMethod, time.Now(), err)
			return err
		}
		defer release()
		metrics.inFlight.Inc()
		defer metrics.inFlight.Dec()
		started := time.Now()
		err = handler(server, stream)
		metrics.observe(info.FullMethod, started, err)
		logger.Info("storage RPC completed", "method", info.FullMethod, "code", status.Code(err), "duration", time.Since(started))
		return err
	}
}

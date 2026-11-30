package storage

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	storagev1 "github.com/aegis/aegis/pkg/proto/generated/storage/v1"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"
)

const (
	defaultGRPCAddress    = ":9001"
	defaultMetricsAddress = ":9102"
	defaultStoragePath    = "/var/lib/aegis/storage"
	maxShardMessageBytes  = 64 << 20
)

type Config struct {
	Backend        string
	FilesystemPath string
	BoltPath       string
	S3             S3Config
	GRPCAddress    string
	MetricsAddress string
	MaxConcurrent  int
	MaxQueued      int
	MTLS           bool
	CertFile       string
	KeyFile        string
	CAFile         string
}

type Server struct {
	storagev1.UnimplementedShardStoreServer
	store Store
}

func NewServer(store Store) (*Server, error) {
	if store == nil {
		return nil, errors.New("storage store is required")
	}
	return &Server{store: store}, nil
}

func (s *Server) Put(ctx context.Context, request *storagev1.PutRequest) (*storagev1.PutResponse, error) {
	if err := s.store.Put(ctx, request.GetShardId(), request.GetData()); err != nil {
		return nil, storageError(err)
	}
	return &storagev1.PutResponse{Success: true, StoredBytes: int64(len(request.GetData()))}, nil
}

func (s *Server) Get(ctx context.Context, request *storagev1.GetRequest) (*storagev1.GetResponse, error) {
	data, err := s.store.Get(ctx, request.GetShardId())
	if err != nil {
		return nil, storageError(err)
	}
	return &storagev1.GetResponse{Data: data, Success: true}, nil
}

func (s *Server) Delete(ctx context.Context, request *storagev1.DeleteRequest) (*storagev1.DeleteResponse, error) {
	if err := s.store.Delete(ctx, request.GetShardId()); err != nil {
		return nil, storageError(err)
	}
	return &storagev1.DeleteResponse{Success: true}, nil
}

func (s *Server) List(request *storagev1.ListRequest, stream grpc.ServerStreamingServer[storagev1.ListResponse]) error {
	if request.GetLimit() < 0 {
		return status.Error(codes.InvalidArgument, "list limit cannot be negative")
	}
	shards, err := s.store.List(stream.Context(), request.GetPrefix())
	if err != nil {
		return storageError(err)
	}
	limit := int(request.GetLimit())
	for index, shard := range shards {
		if limit > 0 && index >= limit {
			break
		}
		if err := stream.Send(&storagev1.ListResponse{
			ShardId:   shard.ID,
			Size:      shard.Size,
			CreatedAt: shard.CreatedAt.Unix(),
		}); err != nil {
			return fmt.Errorf("send shard listing: %w", err)
		}
	}
	return nil
}

func (s *Server) Health(ctx context.Context, _ *storagev1.HealthRequest) (*storagev1.HealthResponse, error) {
	if checker, ok := s.store.(storeHealthChecker); ok {
		if err := checker.Check(ctx); err != nil {
			return nil, status.Error(codes.Unavailable, err.Error())
		}
	}
	stats := s.store.Stats()
	return &storagev1.HealthResponse{
		Healthy:     true,
		TotalShards: stats.TotalShards,
		TotalBytes:  stats.TotalBytes,
	}, nil
}

func storageError(err error) error {
	switch {
	case errors.Is(err, ErrInvalidID):
		return status.Error(codes.InvalidArgument, err.Error())
	case errors.Is(err, ErrNotFound):
		return status.Error(codes.NotFound, err.Error())
	case errors.Is(err, errInvalidRecord):
		return status.Error(codes.DataLoss, err.Error())
	case errors.Is(err, context.Canceled):
		return status.Error(codes.Canceled, err.Error())
	case errors.Is(err, context.DeadlineExceeded):
		return status.Error(codes.DeadlineExceeded, err.Error())
	default:
		return status.Error(codes.Internal, err.Error())
	}
}

func NewGRPCServer(store Store, config Config, registerer prometheus.Registerer, logger *slog.Logger) (*grpc.Server, *Metrics, error) {
	service, err := NewServer(store)
	if err != nil {
		return nil, nil, err
	}
	if config.MaxConcurrent <= 0 {
		config.MaxConcurrent = 64
	}
	if config.MaxQueued < 0 {
		return nil, nil, errors.New("maximum queued requests cannot be negative")
	}
	if logger == nil {
		logger = slog.Default()
	}
	if registerer == nil {
		registerer = prometheus.NewRegistry()
	}
	metrics, err := NewMetrics(registerer, store)
	if err != nil {
		return nil, nil, fmt.Errorf("create storage metrics: %w", err)
	}

	limiter := newRequestLimiter(config.MaxConcurrent, config.MaxQueued)
	serverOptions := []grpc.ServerOption{
		grpc.MaxRecvMsgSize(maxShardMessageBytes),
		grpc.MaxSendMsgSize(maxShardMessageBytes),
		grpc.ChainUnaryInterceptor(unaryInterceptor(metrics, logger, limiter)),
		grpc.ChainStreamInterceptor(streamInterceptor(metrics, logger, limiter)),
	}
	if config.MTLS {
		tlsCredentials, err := loadTLSCredentials(config.CertFile, config.KeyFile, config.CAFile)
		if err != nil {
			return nil, nil, err
		}
		serverOptions = append(serverOptions, grpc.Creds(tlsCredentials))
	}

	server := grpc.NewServer(serverOptions...)
	storagev1.RegisterShardStoreServer(server, service)
	return server, metrics, nil
}

func loadTLSCredentials(certFile, keyFile, caFile string) (credentials.TransportCredentials, error) {
	if certFile == "" || keyFile == "" || caFile == "" {
		return nil, errors.New("mTLS requires server certificate, key, and client CA files")
	}
	certificate, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, fmt.Errorf("load storage TLS key pair: %w", err)
	}
	caPEM, err := os.ReadFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("read storage client CA: %w", err)
	}
	clientCAs := x509.NewCertPool()
	if !clientCAs.AppendCertsFromPEM(caPEM) {
		return nil, errors.New("storage client CA file contains no valid certificates")
	}
	serverTLS := &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{certificate},
		ClientCAs:    clientCAs,
		ClientAuth:   tls.RequireAndVerifyClientCert,
		VerifyConnection: func(state tls.ConnectionState) error {
			if len(state.VerifiedChains) == 0 || len(state.PeerCertificates) == 0 {
				return errors.New("client certificate was not verified")
			}
			for _, identity := range state.PeerCertificates[0].URIs {
				if identity.Scheme == "spiffe" && identity.Host != "" && strings.Trim(identity.Path, "/") != "" {
					return nil
				}
			}
			return errors.New("client certificate must contain a SPIFFE identity")
		},
	}
	return credentials.NewTLS(serverTLS), nil
}

func ConfigFromEnv() (Config, error) {
	config := Config{
		Backend:        envString("AEGIS_STORAGE_BACKEND", "filesystem"),
		FilesystemPath: envString("AEGIS_STORAGE_PATH", defaultStoragePath),
		BoltPath:       envString("AEGIS_STORAGE_BOLT_PATH", filepath.Join(defaultStoragePath, "metadata.db")),
		S3: S3Config{
			Endpoint: os.Getenv("AEGIS_STORAGE_S3_ENDPOINT"),
			Bucket:   os.Getenv("AEGIS_STORAGE_S3_BUCKET"),
			Region:   os.Getenv("AEGIS_STORAGE_S3_REGION"),
		},
		GRPCAddress:    envString("AEGIS_STORAGE_GRPC_ADDRESS", defaultGRPCAddress),
		MetricsAddress: envString("AEGIS_STORAGE_METRICS_ADDRESS", defaultMetricsAddress),
		CertFile:       envString("AEGIS_STORAGE_CERT_FILE", "/etc/aegis/certs/storage.crt"),
		KeyFile:        envString("AEGIS_STORAGE_KEY_FILE", "/etc/aegis/certs/storage.key"),
		CAFile:         envString("AEGIS_STORAGE_CA_FILE", "/etc/aegis/certs/ca.crt"),
		MaxConcurrent:  64,
		MaxQueued:      128,
		MTLS:           true,
	}
	if value := os.Getenv("AEGIS_STORAGE_MTLS"); value != "" {
		enabled, err := strconv.ParseBool(value)
		if err != nil {
			return Config{}, fmt.Errorf("parse AEGIS_STORAGE_MTLS: %w", err)
		}
		config.MTLS = enabled
	}
	if value := os.Getenv("AEGIS_STORAGE_MAX_CONCURRENT"); value != "" {
		maxConcurrent, err := strconv.Atoi(value)
		if err != nil || maxConcurrent <= 0 {
			return Config{}, errors.New("AEGIS_STORAGE_MAX_CONCURRENT must be a positive integer")
		}
		config.MaxConcurrent = maxConcurrent
	}
	if value := os.Getenv("AEGIS_STORAGE_MAX_QUEUED"); value != "" {
		maxQueued, err := strconv.Atoi(value)
		if err != nil || maxQueued < 0 {
			return Config{}, errors.New("AEGIS_STORAGE_MAX_QUEUED must be a non-negative integer")
		}
		config.MaxQueued = maxQueued
	}
	return config, nil
}

func envString(name, defaultValue string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return defaultValue
}

func openStore(ctx context.Context, config Config) (Store, error) {
	switch config.Backend {
	case "filesystem":
		return NewFilesystemStore(config.FilesystemPath)
	case "bolt":
		return NewBoltStore(config.BoltPath)
	case "s3":
		return NewS3Store(ctx, config.S3)
	default:
		return nil, fmt.Errorf("unsupported storage backend %q", config.Backend)
	}
}

func Run(ctx context.Context, config Config) error {
	if config.GRPCAddress == "" || config.MetricsAddress == "" {
		return errors.New("gRPC and metrics listen addresses are required")
	}
	logger := slog.Default()
	store, err := openStore(ctx, config)
	if err != nil {
		return err
	}
	registry := prometheus.NewRegistry()
	server, _, err := NewGRPCServer(store, config, registry, logger)
	if err != nil {
		if closer, ok := store.(interface{ Close() error }); ok {
			if closeErr := closer.Close(); closeErr != nil {
				return errors.Join(err, closeErr)
			}
		}
		return err
	}
	runErr := serve(ctx, server, config, logger, registry, store)
	if closer, ok := store.(interface{ Close() error }); ok {
		if closeErr := closer.Close(); closeErr != nil {
			return errors.Join(runErr, closeErr)
		}
	}
	return runErr
}

func serve(
	ctx context.Context,
	grpcServer *grpc.Server,
	config Config,
	logger *slog.Logger,
	registry *prometheus.Registry,
	store Store,
) error {
	listener, err := net.Listen("tcp", config.GRPCAddress)
	if err != nil {
		return fmt.Errorf("listen for storage gRPC: %w", err)
	}
	metricsMux := http.NewServeMux()
	metricsMux.Handle("/metrics", promhttp.HandlerFor(registry, promhttp.HandlerOpts{}))
	metricsMux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	metricsMux.HandleFunc("GET /readyz", func(w http.ResponseWriter, request *http.Request) {
		if checker, ok := store.(storeHealthChecker); ok {
			if err := checker.Check(request.Context()); err != nil {
				http.Error(w, "storage backend is unavailable", http.StatusServiceUnavailable)
				return
			}
		}
		w.WriteHeader(http.StatusOK)
	})
	metricsServer := &http.Server{
		Addr:              config.MetricsAddress,
		Handler:           metricsMux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	grpcErrors := make(chan error, 1)
	httpErrors := make(chan error, 1)
	go func() { grpcErrors <- grpcServer.Serve(listener) }()
	go func() { httpErrors <- metricsServer.ListenAndServe() }()
	logger.Info("storage node started", "grpc_address", listener.Addr().String(), "metrics_address", config.MetricsAddress)

	shutdown := func() error {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		httpErr := metricsServer.Shutdown(shutdownCtx)
		grpcStopped := make(chan struct{})
		go func() {
			grpcServer.GracefulStop()
			close(grpcStopped)
		}()
		select {
		case <-grpcStopped:
		case <-shutdownCtx.Done():
			grpcServer.Stop()
		}
		return httpErr
	}

	select {
	case err := <-grpcErrors:
		if closeErr := metricsServer.Close(); closeErr != nil {
			return errors.Join(fmt.Errorf("serve storage gRPC: %w", err), closeErr)
		}
		if errors.Is(err, grpc.ErrServerStopped) {
			return nil
		}
		return fmt.Errorf("serve storage gRPC: %w", err)
	case err := <-httpErrors:
		grpcServer.Stop()
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return fmt.Errorf("serve storage metrics: %w", err)
	case <-ctx.Done():
		if err := shutdown(); err != nil {
			return fmt.Errorf("shut down storage metrics: %w", err)
		}
		if err := <-grpcErrors; !errors.Is(err, grpc.ErrServerStopped) {
			return fmt.Errorf("stop storage gRPC server: %w", err)
		}
		if err := <-httpErrors; !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("stop storage metrics server: %w", err)
		}
		logger.Info("storage node stopped")
		return nil
	}
}

func RunWithSignals(config Config) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return Run(ctx, config)
}

package storage

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	storagev1 "github.com/aegis/aegis/pkg/proto/generated/storage/v1"
	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

func testClient(t *testing.T, store Store, config Config) (storagev1.ShardStoreClient, func()) {
	client, cleanup, _ := testClientWithRegistry(t, store, config)
	return client, cleanup
}

func testClientWithRegistry(
	t *testing.T,
	store Store,
	config Config,
) (storagev1.ShardStoreClient, func(), *prometheus.Registry) {
	t.Helper()
	config.MaxConcurrent = 16
	config.MaxQueued = 32
	registry := prometheus.NewRegistry()
	server, _, err := NewGRPCServer(store, config, registry, nil)
	if err != nil {
		t.Fatal(err)
	}
	listener := bufconn.Listen(1 << 20)
	go func() {
		if err := server.Serve(listener); err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			t.Errorf("serve test gRPC server: %v", err)
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	connection, err := grpc.DialContext(ctx, "passthrough:///bufnet",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
			return listener.Dial()
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(maxShardMessageBytes)),
		grpc.WithBlock(),
	)
	cancel()
	if err != nil {
		server.Stop()
		t.Fatal(err)
	}
	return storagev1.NewShardStoreClient(connection), func() {
		if err := connection.Close(); err != nil {
			t.Errorf("close test gRPC connection: %v", err)
		}
		server.Stop()
		if err := listener.Close(); err != nil {
			t.Errorf("close test gRPC listener: %v", err)
		}
	}, registry
}

func TestFilesystemStoreGRPCRoundTripListDeleteAndHealth(t *testing.T) {
	store, err := NewFilesystemStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	client, cleanup := testClient(t, store, Config{})
	defer cleanup()
	ctx := context.Background()

	for _, entry := range []struct {
		id   string
		data []byte
	}{
		{id: "alpha-1", data: []byte("first shard")},
		{id: "alpha-2", data: []byte("second shard")},
		{id: "beta-1", data: []byte("other shard")},
	} {
		response, err := client.Put(ctx, &storagev1.PutRequest{ShardId: entry.id, Data: entry.data, VerifyChecksum: true})
		if err != nil || !response.GetSuccess() || response.GetStoredBytes() != int64(len(entry.data)) {
			t.Fatalf("Put(%q) = (%v, %v)", entry.id, response, err)
		}
	}

	response, err := client.Get(ctx, &storagev1.GetRequest{ShardId: "alpha-1", VerifyChecksum: true})
	if err != nil || !response.GetSuccess() || string(response.GetData()) != "first shard" {
		t.Fatalf("Get(alpha-1) = (%v, %v)", response, err)
	}

	stream, err := client.List(ctx, &storagev1.ListRequest{Prefix: "alpha-", Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	listed, err := stream.Recv()
	if err != nil || listed.GetShardId() != "alpha-1" {
		t.Fatalf("List first item = (%v, %v)", listed, err)
	}
	if _, err := stream.Recv(); err == nil {
		t.Fatal("List returned more entries than the requested limit")
	}

	health, err := client.Health(ctx, &storagev1.HealthRequest{})
	if err != nil || !health.GetHealthy() || health.GetTotalShards() != 3 {
		t.Fatalf("Health() = (%v, %v)", health, err)
	}

	deleted, err := client.Delete(ctx, &storagev1.DeleteRequest{ShardId: "alpha-1"})
	if err != nil || !deleted.GetSuccess() {
		t.Fatalf("Delete() = (%v, %v)", deleted, err)
	}
	_, err = client.Get(ctx, &storagev1.GetRequest{ShardId: "alpha-1"})
	if status.Code(err).String() != "NotFound" {
		t.Fatalf("Get after delete status = %v, want NotFound", status.Code(err))
	}
}

func TestFilesystemStoreDetectsCorruption(t *testing.T) {
	store, err := NewFilesystemStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Put(context.Background(), "corrupt", []byte("original data")); err != nil {
		t.Fatal(err)
	}
	path := store.shardPath("corrupt")
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	record, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	record[len(record)-1] ^= 0xff
	if _, err := file.WriteAt(record, 0); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}

	client, cleanup := testClient(t, store, Config{})
	defer cleanup()
	_, err = client.Get(context.Background(), &storagev1.GetRequest{ShardId: "corrupt", VerifyChecksum: true})
	if status.Code(err).String() != "DataLoss" {
		t.Fatalf("Get corrupted shard status = %v, want DataLoss", status.Code(err))
	}
}

func TestFilesystemStoreConcurrentAndLargeShards(t *testing.T) {
	store, err := NewFilesystemStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	client, cleanup := testClient(t, store, Config{})
	defer cleanup()

	var waitGroup sync.WaitGroup
	errorsFound := make(chan error, 16)
	for index := 0; index < 16; index++ {
		waitGroup.Add(1)
		go func(index int) {
			defer waitGroup.Done()
			id := fmt.Sprintf("concurrent-%d", index)
			data := []byte(id)
			if _, err := client.Put(context.Background(), &storagev1.PutRequest{ShardId: id, Data: data}); err != nil {
				errorsFound <- err
				return
			}
			response, err := client.Get(context.Background(), &storagev1.GetRequest{ShardId: id})
			if err != nil {
				errorsFound <- err
				return
			}
			if string(response.GetData()) != string(data) {
				errorsFound <- fmt.Errorf("shard %q contents differ", id)
			}
		}(index)
	}
	waitGroup.Wait()
	close(errorsFound)
	for err := range errorsFound {
		t.Error(err)
	}

	largeData := make([]byte, 50<<20)
	if _, err := rand.Read(largeData); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Put(context.Background(), &storagev1.PutRequest{ShardId: "large-shard", Data: largeData}); err != nil {
		t.Fatalf("Put 50 MiB shard: %v", err)
	}
	response, err := client.Get(context.Background(), &storagev1.GetRequest{ShardId: "large-shard"})
	if err != nil {
		t.Fatalf("Get 50 MiB shard: %v", err)
	}
	if !bytes.Equal(response.GetData(), largeData) {
		t.Fatal("50 MiB shard contents differ")
	}
}

func TestBoltStorePersistsAndVerifiesChecksum(t *testing.T) {
	path := filepath.Join(t.TempDir(), "storage.db")
	store, err := NewBoltStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Put(context.Background(), "persisted", []byte("bolt data")); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = NewBoltStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := store.Close(); err != nil {
			t.Errorf("close BoltDB store: %v", err)
		}
	}()
	data, err := store.Get(context.Background(), "persisted")
	if err != nil || string(data) != "bolt data" {
		t.Fatalf("Get persisted shard = (%q, %v)", data, err)
	}
}

func TestStorageMetricsExportRequestsAndCapacity(t *testing.T) {
	store, err := NewFilesystemStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	client, cleanup, registry := testClientWithRegistry(t, store, Config{})
	defer cleanup()
	if _, err := client.Put(context.Background(), &storagev1.PutRequest{
		ShardId: "metric-shard",
		Data:    []byte("metric data"),
	}); err != nil {
		t.Fatal(err)
	}
	families, err := registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	names := make(map[string]bool, len(families))
	for _, family := range families {
		names[family.GetName()] = true
	}
	for _, name := range []string{
		"aegis_storage_requests_total",
		"aegis_storage_request_duration_seconds",
		"aegis_storage_bytes_transferred_total",
		"aegis_storage_shards",
		"aegis_storage_bytes",
		"aegis_storage_available_bytes",
		"aegis_storage_used_bytes",
	} {
		if !names[name] {
			t.Errorf("Prometheus metric %q was not exported", name)
		}
	}
	var transferred int64
	for _, family := range families {
		if family.GetName() != "aegis_storage_bytes_transferred_total" {
			continue
		}
		for _, metric := range family.GetMetric() {
			labels := make(map[string]string, len(metric.GetLabel()))
			for _, label := range metric.GetLabel() {
				labels[label.GetName()] = label.GetValue()
			}
			if labels["method"] == storagev1.ShardStore_Put_FullMethodName && labels["direction"] == "received" {
				transferred = int64(metric.GetCounter().GetValue())
			}
		}
	}
	if transferred != int64(len("metric data")) {
		t.Fatalf("received-byte metric = %d, want %d", transferred, len("metric data"))
	}
}

func TestS3StoreWithConfiguredEndpoint(t *testing.T) {
	endpoint := os.Getenv("AEGIS_TEST_S3_ENDPOINT")
	bucket := os.Getenv("AEGIS_TEST_S3_BUCKET")
	if endpoint == "" || bucket == "" {
		t.Skip("set AEGIS_TEST_S3_ENDPOINT and AEGIS_TEST_S3_BUCKET to run the MinIO integration test")
	}
	store, err := NewS3Store(context.Background(), S3Config{
		Endpoint: endpoint,
		Bucket:   bucket,
		Region:   envString("AEGIS_TEST_S3_REGION", "us-east-1"),
	})
	if err != nil {
		t.Fatal(err)
	}
	shardID := fmt.Sprintf("integration-%d", time.Now().UnixNano())
	expected := []byte("S3-compatible storage integration")
	if err := store.Put(context.Background(), shardID, expected); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := store.Delete(context.Background(), shardID); err != nil {
			t.Errorf("delete integration shard: %v", err)
		}
	}()
	actual, err := store.Get(context.Background(), shardID)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(actual, expected) {
		t.Fatal("S3-compatible shard contents differ")
	}
}

func TestMTLSRequiresSPIFFEClientCertificate(t *testing.T) {
	caCert, caKey, caPEM := createTestCA(t)
	serverCert := createTestCertificate(t, caCert, caKey, true, nil)
	clientCert := createTestCertificate(t, caCert, caKey, false, []string{"spiffe://aegis.test/storage/client"})
	dir := t.TempDir()
	certFile := filepath.Join(dir, "server.crt")
	keyFile := filepath.Join(dir, "server.key")
	caFile := filepath.Join(dir, "ca.crt")
	writeCertificatePair(t, certFile, keyFile, serverCert)
	if err := os.WriteFile(caFile, caPEM, 0o600); err != nil {
		t.Fatal(err)
	}

	store, err := NewFilesystemStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	server, _, err := NewGRPCServer(store, Config{
		MTLS:     true,
		CertFile: certFile,
		KeyFile:  keyFile,
		CAFile:   caFile,
	}, prometheus.NewRegistry(), nil)
	if err != nil {
		t.Fatal(err)
	}
	listener := bufconn.Listen(1 << 20)
	go func() {
		if err := server.Serve(listener); err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			t.Errorf("serve mTLS test server: %v", err)
		}
	}()
	defer server.Stop()
	defer listener.Close()

	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(caPEM) {
		t.Fatal("could not load test CA")
	}
	dial := func(certificate []tls.Certificate) (*grpc.ClientConn, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		return grpc.DialContext(ctx, "passthrough:///bufnet",
			grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
				return listener.Dial()
			}),
			grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{
				RootCAs:      roots,
				ServerName:   "localhost",
				Certificates: certificate,
				MinVersion:   tls.VersionTLS12,
			})),
			grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(maxShardMessageBytes)),
			grpc.WithBlock(),
		)
	}
	withoutClientCertificate, err := dial(nil)
	if err == nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_, healthErr := storagev1.NewShardStoreClient(withoutClientCertificate).Health(
			ctx, &storagev1.HealthRequest{},
		)
		cancel()
		_ = withoutClientCertificate.Close()
		if healthErr == nil {
			t.Fatal("Health succeeded without a client certificate")
		}
	}

	otherCA, otherCAKey, _ := createTestCA(t)
	untrustedCertificate := createTestCertificate(t, otherCA, otherCAKey, false, []string{
		"spiffe://untrusted.test/storage/client",
	})
	untrustedConnection, err := dial([]tls.Certificate{untrustedCertificate})
	if err == nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_, healthErr := storagev1.NewShardStoreClient(untrustedConnection).Health(
			ctx, &storagev1.HealthRequest{},
		)
		cancel()
		_ = untrustedConnection.Close()
		if healthErr == nil {
			t.Fatal("Health succeeded with a client certificate from an untrusted CA")
		}
	}

	withClientCertificate, err := dial([]tls.Certificate{clientCert})
	if err != nil {
		t.Fatalf("dial with SPIFFE client certificate: %v", err)
	}
	defer withClientCertificate.Close()
	if _, err := storagev1.NewShardStoreClient(withClientCertificate).Health(
		context.Background(), &storagev1.HealthRequest{},
	); err != nil {
		t.Fatalf("Health with SPIFFE client certificate: %v", err)
	}
}

func createTestCA(t *testing.T) (*x509.Certificate, *ecdsa.PrivateKey, []byte) {
	t.Helper()
	privateKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "AEGIS test CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &privateKey.PublicKey, privateKey)
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return certificate, privateKey, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func createTestCertificate(
	t *testing.T,
	caCert *x509.Certificate,
	caKey *ecdsa.PrivateKey,
	isServer bool,
	spiffeIDs []string,
) tls.Certificate {
	t.Helper()
	privateKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "AEGIS test endpoint"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageDigitalSignature,
	}
	if isServer {
		template.DNSNames = []string{"localhost"}
		template.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
	} else {
		template.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
		for _, identity := range spiffeIDs {
			parsed, err := url.Parse(identity)
			if err != nil {
				t.Fatal(err)
			}
			template.URIs = append(template.URIs, parsed)
		}
	}
	der, err := x509.CreateCertificate(rand.Reader, template, caCert, &privateKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	privateKeyDER, err := x509.MarshalPKCS8PrivateKey(privateKey)
	if err != nil {
		t.Fatal(err)
	}
	certificatePEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privateKeyDER})
	certificate, err := tls.X509KeyPair(certificatePEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	return certificate
}

func writeCertificatePair(t *testing.T, certFile, keyFile string, pair tls.Certificate) {
	t.Helper()
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: pair.Certificate[0]}), 0o600); err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(pair.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
}

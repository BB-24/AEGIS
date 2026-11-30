# Storage node

The storage node exposes the `aegis.storage.v1.ShardStore` gRPC service on
`:9001` and Prometheus metrics plus HTTP health probes on `:9102`.

## Configuration

Set these environment variables to configure the process:

| Variable | Default | Description |
| --- | --- | --- |
| `AEGIS_STORAGE_BACKEND` | `filesystem` | `filesystem`, `s3`, or `bolt` |
| `AEGIS_STORAGE_PATH` | `/var/lib/aegis/storage` | Filesystem backend directory |
| `AEGIS_STORAGE_BOLT_PATH` | `/var/lib/aegis/storage/metadata.db` | BoltDB backend file |
| `AEGIS_STORAGE_GRPC_ADDRESS` | `:9001` | gRPC listen address |
| `AEGIS_STORAGE_METRICS_ADDRESS` | `:9102` | Metrics and health listen address |
| `AEGIS_STORAGE_MTLS` | `true` | Require verified client certificates |
| `AEGIS_STORAGE_CERT_FILE` | `/etc/aegis/certs/storage.crt` | Server certificate |
| `AEGIS_STORAGE_KEY_FILE` | `/etc/aegis/certs/storage.key` | Server private key |
| `AEGIS_STORAGE_CA_FILE` | `/etc/aegis/certs/ca.crt` | CA used to verify clients |
| `AEGIS_STORAGE_MAX_CONCURRENT` | `64` | Maximum active RPCs |
| `AEGIS_STORAGE_MAX_QUEUED` | `128` | Maximum queued RPCs |
| `AEGIS_STORAGE_S3_ENDPOINT` | — | Optional S3-compatible endpoint |
| `AEGIS_STORAGE_S3_BUCKET` | — | S3 bucket name |
| `AEGIS_STORAGE_S3_REGION` | — | AWS/S3 region |

TLS client certificates must chain to the configured CA and contain a SPIFFE
URI SAN. Set `AEGIS_STORAGE_MTLS=false` only for local development and tests.
The S3 backend uses the standard AWS credential provider chain and supports
S3-compatible services such as MinIO.

Each stored record includes a CRC32C checksum and creation timestamp. Reads
validate the checksum before returning data. Shard IDs are treated as opaque
keys; filesystem names are encoded to prevent path traversal.

## Metrics and health

The `/metrics` endpoint exports:

- `aegis_storage_requests_total` and `aegis_storage_request_errors_total`
- `aegis_storage_request_duration_seconds` and
  `aegis_storage_bytes_transferred_total`
- `aegis_storage_in_flight_requests`
- `aegis_storage_shards`, `aegis_storage_bytes`,
  `aegis_storage_available_bytes`, and `aegis_storage_used_bytes`

`/healthz` and `/readyz` return HTTP 200 while the metrics listener is running.
The gRPC `Health` method reports backend shard and byte counts.

## Operations

Use the configured filesystem or BoltDB volume as persistent storage. Mount
the server certificate, private key, and client CA into `/etc/aegis/certs`
when mTLS is enabled. Terminate the process with SIGTERM to stop accepting new
connections and drain active RPCs; the server forces shutdown after ten seconds.

The storage image is built from `deploy/docker/Dockerfile.storage` with
`docker build -f deploy/docker/Dockerfile.storage -t aegis-storage .`.
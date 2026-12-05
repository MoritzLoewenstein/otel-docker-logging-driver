A Docker Logging Driver plugin that forwards container logs to an OpenTelemetry (OTLP) Logs endpoint.

## When to use it

This is a Linux/amd64, best-effort forwarder for container stdout/stderr. It is useful
when applications cannot emit OTLP themselves and a local OpenTelemetry Collector is
available. Use the Collector for routing, filtering, authentication to remote backends,
and persistent export queues.

The driver batches logs in memory; it does not spool them to disk or replay Docker's
local log cache after an export failure. Queue overflow, prolonged outages, or plugin
restarts can lose logs. A Collector's persistent queue only protects records it has
already received. For loss-sensitive workloads, prefer a Collector filelog pipeline
reading Docker's rotated local logs with persisted offsets and a persistent export queue.

Other limits to account for:

- Docker splits long lines into partial messages; the driver exports each part separately.
- Bodies remain strings (JSON is not parsed), and every stderr message is classified as
  error severity regardless of the application's own level.
- Container metadata uses `docker.*` log attributes, not standard container resource
  attributes. Labels are opt-in and may contain sensitive or high-cardinality values.
- The packaged scratch root filesystem has no system CA bundle or certificate mounts.
  Do not assume the certificate path settings below are usable without changing the
  plugin packaging. The examples use plaintext loopback delivery to a local Collector.
- The plugin itself cannot serve `ReadLogs`. On Docker versions with dual logging,
  `docker logs` uses Docker's local cache unless that cache is disabled.

## Development checks

`go test -race ./...` runs the Go tests, including HTTP/protobuf wire delivery to a local
test server. Docker integration tests are opt-in: `just test-e2e` builds and enables the
managed plugin and checks gRPC and HTTP delivery to a real Collector. They require a
Docker daemon with managed-plugin support, Docker Compose, and `just`; they modify the
local `:dev` plugin and bind ports 4317 and 4318. CI runs both suites.

## Install and configure gRPC logs endpoint

The `host` permission is required to use host level networking.

```bash
docker plugin install --disable --grant-all-permissions moritzloewenstein/otel-docker-logging-driver
docker plugin set moritzloewenstein/otel-docker-logging-driver \
  OTEL_EXPORTER_OTLP_LOGS_ENDPOINT=http://localhost:4317 \
  OTEL_EXPORTER_OTLP_LOGS_PROTOCOL=grpc \
  OTEL_EXPORTER_OTLP_LOGS_INSECURE=true
docker plugin enable moritzloewenstein/otel-docker-logging-driver
```

## Install and configure http logs endpoint

The `host` permission is required to use host level networking.

```bash
docker plugin install --disable --grant-all-permissions moritzloewenstein/otel-docker-logging-driver
docker plugin set moritzloewenstein/otel-docker-logging-driver \
  OTEL_EXPORTER_OTLP_LOGS_ENDPOINT=http://localhost:4318 \
  OTEL_EXPORTER_OTLP_LOGS_PROTOCOL=http \
  OTEL_EXPORTER_OTLP_LOGS_INSECURE=true
docker plugin enable moritzloewenstein/otel-docker-logging-driver
```

## Use globally

In `/etc/docker/daemon.json`:

```json
{
  "log-driver": "moritzloewenstein/otel-docker-logging-driver:latest",
  "log-opts": {
    "include-labels": "true"
  }
}
```

## Use per docker compose

```yml
logging:
  driver: moritzloewenstein/otel-docker-logging-driver:latest
  options:
    include-labels: "true"
```

## Per docker container

```bash
docker run --log-driver=moritzloewenstein/otel-docker-logging-driver:latest --log-opt include-labels=true nginx
```

## Configuration

Plugin-level options (set via `docker plugin set`), defined in [plugin/config.json](plugin/config.json):

- `OTEL_EXPORTER_OTLP_LOGS_ENDPOINT` – OTLP logs endpoint (e.g., `http://localhost:4317` or `http://localhost:4318`).
- `OTEL_EXPORTER_OTLP_LOGS_PROTOCOL` – `grpc` or `http/protobuf`. Default is `grpc` for backward compatibility.
- `OTEL_EXPORTER_OTLP_LOGS_INSECURE` – set `true` to disable TLS when using `http`.
- `OTEL_EXPORTER_OTLP_LOGS_HEADERS` – comma-separated headers, `k=v,k2=v2`.
- `OTEL_EXPORTER_OTLP_LOGS_COMPRESSION` – compression setting for gRPC (e.g., `gzip`).
- TLS (file-based certificates, gRPC only):

  - `OTEL_EXPORTER_OTLP_LOGS_CERTIFICATE` – path to CA certificate PEM file enabling TLS. If unset, the generic `OTEL_EXPORTER_OTLP_CERTIFICATE` is used as a fallback. TLS creds are applied only when a CA certificate is provided (see the implementation in [internal/otelx/otel.go](internal/otelx/otel.go#L95-L114)).
  - `OTEL_EXPORTER_OTLP_LOGS_CLIENT_CERTIFICATE` – optional path to client certificate PEM for mTLS.
  - `OTEL_EXPORTER_OTLP_LOGS_CLIENT_KEY` – optional path to client private key PEM for mTLS.

Per-container options (set via `--log-opt` or compose `logging.options`), implemented in [internal/driver/driver.go](internal/driver/driver.go#L172-L187):

- `include-labels` – `true|1|yes` to include container labels as `docker.label.<key>` attributes.
- Note: endpoint/headers overrides per container are not yet supported; the driver logs a warning if provided.

The plugin server exposes a Unix socket named `otel-logs` when started by Docker Plugin runtime.

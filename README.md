A Docker Logging Driver plugin that forwards container logs to an OpenTelemetry (OTLP) Logs endpoint.

## When to use it

This is a Linux/amd64, best-effort forwarder for container stdout/stderr. It is useful
when applications cannot emit OTLP themselves and a local OpenTelemetry Collector is
available. Use the Collector for routing, filtering, authentication to remote backends,
and persistent export queues.

By default the driver batches logs in memory; it does not spool them to disk or replay
Docker's local log cache after an export failure. Queue overflow, prolonged outages, or
plugin restarts can lose logs. Opt-in durable delivery is described below; it still has
bounded capacity and storage-lifetime limits. A Collector's persistent queue only protects records it has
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

## Optional durability and delivery metrics

All new options default to empty: the existing SDK batch processor, no disk writes,
and no metrics listener. These options require a build containing the durability
feature; they are not present in the previously published maintenance release.

- `OTEL_DOCKER_SPOOL_DIR` – opt into a persistent, fsynced bbolt queue at this plugin-local directory.
- `OTEL_DOCKER_QUEUE_SIZE` – maximum queued records, including the in-flight batch; default 2048 in opt-in mode.
- `OTEL_DOCKER_SPOOL_MAX_BYTES` – maximum logical encoded bytes queued; default 67108864 (64 MiB). Requires a spool directory.
- `OTEL_DOCKER_RETRY_INTERVAL` – delay between failed export calls; default `1s`. Exporters also perform their own retries, with a 30-second per-call timeout. Requires a spool directory.
- `OTEL_DOCKER_METRICS_ADDR` – optional Prometheus `/metrics` HTTP listener, e.g. `127.0.0.1:9090`. No authentication or TLS; host networking means binding `:9090` exposes it on the host's interfaces. Prefer loopback and a local scraper.

For example, on a disabled plugin built from this branch:

```bash
docker plugin set moritzloewenstein/otel-docker-logging-driver \
  OTEL_DOCKER_SPOOL_DIR=/var/lib/otel-logs \
  OTEL_DOCKER_QUEUE_SIZE=8192 \
  OTEL_DOCKER_SPOOL_MAX_BYTES=67108864 \
  OTEL_DOCKER_RETRY_INTERVAL=1s \
  OTEL_DOCKER_METRICS_ADDR=127.0.0.1:9090
```

With a spool enabled, each accepted record is committed before FIFO processing
continues. A single worker exports in order, retries failures indefinitely (including
permanent errors), and deletes records only after the exporter reports success.
Restart replays queued records without requiring a new application log. A failed
acknowledgement write also retains the records for retry. Delivery is **at-least-once**:
an ambiguous acknowledgement or a crash after receiver acceptance can duplicate logs.
A permanently rejected record/batch can hold up the queue; alert on errors/backlog.
Capacity exhaustion drops the **newest** record, not previously accepted records.

The queue survives disable/enable of the same managed plugin, but its root filesystem
is **not a host bind mount**: removal, upgrade/replacement, or loss of Docker's data
directory can destroy it. Drain the queue before those operations. No new mount
permission is requested. For stronger storage lifetime guarantees, customize the
manifest with a persistent host mount and separately verify the upgrade procedure.
The byte limit is logical payload size, not the database file's size; bbolt retains
reusable pages and has filesystem overhead. Reserve additional disk space and monitor
the host filesystem. Logs on disk are not encrypted. Disk/fsync latency backpressures
the FIFO; Docker non-blocking logging can drop earlier, before the driver sees a record.

Setting only queue size and/or metrics uses an observable **memory-only** queue,
not durable delivery. It drops newest on overflow and discards a batch after the
exporter's retries fail. All-empty settings retain the original SDK queue behavior.
Invalid numeric/duration settings, an already-open/corrupt spool, reduced limits below
the existing backlog, or a metrics bind failure stop startup rather than silently
falling back to memory. The spool format is versioned; future incompatible versions
must be drained or explicitly migrated. Replay preserves retained attributes, resource,
scope, body, timestamps, and severity; the SDK's diagnostic dropped-attribute count is
not reconstructed. Attributes already removed by SDK limits cannot be recovered.

Metrics use the `otel_docker_` prefix:

- `accepted_records_total`, `recovered_records_total`, `exported_records_total`.
- `queued_records` (includes in-flight) and `spool_bytes` (logical bytes; zero in memory mode).
- `export_errors_total` (failed exporter calls, not each underlying network retry) and `storage_errors_total`.
- `dropped_records_total{reason="queue_full|spool_full|storage|export|shutdown"}`.

Counters reset at process restart; recovered records are counted separately from newly
accepted records. Export success means the configured SDK exporter returned success,
not that every record was durably stored by the backend. Metrics count local drops only;
they cannot see Docker-side loss, downstream partial rejection, or backend loss. The
shutdown drop counter is best-effort to observe before the listener closes; scrape
regularly and use a persistent external metrics backend. Graceful shutdown drains for
up to five seconds; durable leftovers remain queued, while memory-only leftovers are lost.

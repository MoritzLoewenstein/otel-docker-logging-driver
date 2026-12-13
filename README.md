A Docker Logging Driver plugin that forwards container logs to an OpenTelemetry (OTLP) Logs endpoint.

## When to use it

This is a Linux/amd64 and Linux/arm64 forwarder for container stdout/stderr. It is useful
when applications cannot emit OTLP themselves and a local OpenTelemetry Collector is
available. Use the Collector for routing, filtering, authentication to remote backends,
and persistent export queues.

By default the driver commits accepted logs to a bounded disk spool before exporting
them, and replays unacknowledged records after a plugin restart. It does not replay
Docker's local log cache. Capacity exhaustion and storage failures can still drop new
records, and plugin removal/upgrade can destroy plugin-local storage. A Collector's
persistent queue only protects records it has already received. For stronger storage
lifetime and collection boundaries, consider a Collector filelog pipeline reading
Docker's rotated local logs with persisted offsets and a persistent export queue.

Other limits to account for:

- Docker splits long lines into partial messages; the driver exports each part separately.
- Bodies are preserved (JSON is not parsed); invalid UTF-8 is transported as OTLP bytes.
  Severity is left unset. `docker.stream` identifies stdout/stderr without guessing an
  application level. Partial-message ID, ordinal, and last-fragment metadata are
  retained as `docker.partial.*`; parsing, reassembly, and service identity belong in
  the Collector, not this transport.
- Container metadata uses `docker.*` log attributes, not standard container resource
  attributes. Labels are opt-in and may contain sensitive or high-cardinality values.
- The examples use plaintext loopback delivery. Use TLS for non-local traffic;
  the package contains system trust roots and a read-only certificate mount.
- `docker logs` / `docker compose logs` expose the current unsent queue and live logs,
  **not history**. Advertising read support disables Docker's dual-logging cache.
  Use your backend for records already acknowledged by the Collector.

## Development checks

`go test -race ./...` runs the Go tests, including HTTP/protobuf wire delivery to a local
test server. Docker integration tests are opt-in: `just test-e2e` builds and enables the
managed plugin and checks gRPC and HTTP delivery to a real Collector. They require a
Docker daemon with managed-plugin support, Docker Compose, and `just`; they modify the
local `:dev` plugin and bind ports 4317 and 4318. CI runs both suites on native
Ubuntu 26.04 amd64 and arm64 runners. `go test ./internal/otelx -run '^$' -bench
BenchmarkDelivery -benchmem -count=5` measures SDK encoding, queueing and HTTP
acknowledgement. Use `-bench BenchmarkDockerDelivery` for buffered Docker frames,
durable group commits and a local gRPC receiver. Both check the received count
and include the final flush. Neither measures the Docker daemon or Compose CLI.

Published tags are `latest-amd64`, `latest-arm64`, and `<full-commit-sha>-<arch>`.
The existing `latest` tag remains amd64-only. Select `:latest-arm64` explicitly on ARM.
Builds/publishes use native runners so architecture metadata matches the executable.
Only successful main-push CI publishes automatically; no manual release is needed.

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
- `OTEL_EXPORTER_OTLP_LOGS_INSECURE` – for a bare `host:port`, `true` selects plaintext;
  otherwise TLS is used. Explicit `http://` selects plaintext, `https://` selects TLS.
  HTTPS with insecure=true is rejected rather than silently downgraded.
- `OTEL_EXPORTER_OTLP_LOGS_HEADERS` – comma-separated headers, `k=v,k2=v2`.
- `OTEL_EXPORTER_OTLP_LOGS_COMPRESSION` – `gzip` or `none` (default). With `gzip`,
  gRPC uses BestSpeed (level 1) and HTTP uses the SDK's default compression level.
- `OTEL_DOCKER_OTLP_MAX_REQUEST_BYTES` – local serialized request limit before compression, on either transport; default 4194304 (4 MiB).
- TLS (both transports; logs-specific settings override generic OTLP variables):

  - `OTEL_EXPORTER_OTLP_LOGS_CERTIFICATE` – optional CA PEM path, replacing system roots for this connection. Without it, HTTPS uses bundled system roots.
  - `OTEL_EXPORTER_OTLP_LOGS_CLIENT_CERTIFICATE` – optional path to client certificate PEM for mTLS.
  - `OTEL_EXPORTER_OTLP_LOGS_CLIENT_KEY` – optional path to client private key PEM for mTLS.

TLS encrypts logs/authentication headers and verifies the Collector's identity, including
its hostname. mTLS additionally presents a client certificate so the Collector can
authenticate the driver. Both enforce TLS 1.2 or newer. Invalid/unreadable certificates,
bad client pairs, certificates on plaintext, unknown protocols, malformed headers, and
invalid endpoints fail startup. There is no skip-verification option.

For private CA/mTLS, create a dedicated host directory containing only the required
PEM files (restrict private-key permissions), then configure the disabled plugin:

```bash
docker plugin set moritzloewenstein/otel-docker-logging-driver \
  otel-certs.source=/etc/otel-docker-logging-driver \
  OTEL_EXPORTER_OTLP_LOGS_ENDPOINT=https://collector.example:4317 \
  OTEL_EXPORTER_OTLP_LOGS_INSECURE=false \
  OTEL_EXPORTER_OTLP_LOGS_CERTIFICATE=/run/otel-certs/ca.pem \
  OTEL_EXPORTER_OTLP_LOGS_CLIENT_CERTIFICATE=/run/otel-certs/client.pem \
  OTEL_EXPORTER_OTLP_LOGS_CLIENT_KEY=/run/otel-certs/client.key
```

The manifest requests read-only access to `otel-certs.source` (default `/etc/ssl/certs`)
at `/run/otel-certs`. This is a new permission: review it when installing/upgrading.
Never mount unrelated secrets. Restart the plugin after rotation; credentials load
once at startup. Public-CA TLS needs no custom certificate settings. Configure the
Collector to require/authorize clients when using mTLS; supplying a client pair alone
does not enforce that server-side policy.

Per-container options (set via `--log-opt` or compose `logging.options`):

- `include-labels` – `true|1|yes` to include container labels as `docker.label.<key>` attributes.
- `labels` – comma-separated allowlist, e.g. `com.docker.compose.service,team`. When
  present, overrides include-all; only existing named labels are sent.
- Per-container endpoint/header overrides and unknown options are rejected, not
  silently ignored. Docker's common mode/buffer/cache options are accepted; cache
  options cannot create history when native read support is advertised.

The plugin server exposes a Unix socket named `otel-logs` when started by Docker Plugin runtime.

## Docker and Compose log viewing

`docker logs` and `docker compose logs` snapshot accepted, unacknowledged records for
that container. `--follow` then streams incoming records through an atomic handoff;
`--tail`, `--since`, and `--until` filter the view. Follow ends when logging stops.
An empty queue legitimately produces no past output, even for a stopped container.
The durable queue is readable again after restarting the same plugin.

Docker's plugin HTTP client timeout also applies to `--follow`. If streams end
after 30 seconds with `Client.Timeout`, enable the plugin with a longer timeout,
for example `docker plugin enable --timeout 180 moritzloewenstein/otel-docker-logging-driver`.
This sets the timeout for all Docker requests to the plugin. OTLP exports continue
when a viewer disconnects.

Like Docker's `json-file` driver, the log view replaces each invalid UTF-8 byte
with `U+FFFD`. The spool and OTLP export retain the original bytes.

Live viewing includes incoming records even if a local capacity/size limit rejects
them for shipping. Seeing a line here is **not** evidence of Collector delivery;
consult export/drop metrics. Reads do not consume the queue or hold acknowledgements.
At most 16 readers are active at once. Each durable live reader can buffer up to
32,768 pending Docker frames or 16 MiB, whichever comes first. Memory mode keeps
up to 128 SDK records or 1 MiB per reader. Overflow disconnects the reader rather than
blocking shipping or silently hiding a gap. Socket writes time out after five seconds.
A reconnect sees whatever is still queued, not a replay of acknowledged records.

## Durable delivery and optional metrics

Empty delivery settings select bounded, fsynced disk storage at `/var/lib/otel-logs`
inside the plugin, with no metrics listener. These defaults require a build containing
the durability feature; the previously published maintenance release is memory-only.
The driver fails startup if storage cannot be opened; it never silently falls back
to memory. Disk latency can backpressure application logging in Docker's blocking
mode. Docker's non-blocking mode avoids that blocking but may drop before this driver.

- `OTEL_DOCKER_DELIVERY_MODE` – `durable` (the default) or explicitly `memory` for best-effort delivery with no disk writes or active-input persistence.
- `OTEL_DOCKER_SPOOL_DIR` – absolute directory for the fsynced segmented WAL and input registrations; default `/var/lib/otel-logs`. Empty does not disable durability. If the directory contains a legacy `logs.db`, startup fails. Drain it with the old driver and switch to a fresh directory. There is no automatic migration.
- `OTEL_DOCKER_SPOOL_MAX_BYTES` – maximum logical encoded bytes pending in durable mode, including in-flight exports; default 67108864 (64 MiB).
- `OTEL_DOCKER_QUEUE_MAX_BYTES` – maximum logical encoded bytes pending in memory mode, including in-flight exports; default 67108864 (64 MiB). Not a bound on process RAM.
- `OTEL_DOCKER_MAX_RECORD_BYTES` – maximum encoded size of a newly received record, including retained metadata/labels, resource, and scope; default 65536 (64 KiB). Oversized records are dropped, never silently truncated.
- `OTEL_DOCKER_CONTAINER_MAX_BYTES` – maximum logical encoded bytes queued per Docker container ID, including in-flight exports; default 8388608 (8 MiB). Durable FIFO readers wait for space at this limit as described below. This is not a per-service or rate limit.
- `OTEL_DOCKER_RETRY_INTERVAL` – delay between failed export calls; default `1s`. Each call has a 30-second deadline. SDK exports may retry within that deadline. Durable mode only.
- `OTEL_DOCKER_METRICS_ADDR` – optional Prometheus `/metrics` HTTP listener, e.g. `127.0.0.1:9090`. No authentication or TLS; host networking means binding `:9090` exposes it on the host's interfaces. Prefer loopback and a local scraper.

For example, on a disabled plugin built from this branch:

```bash
docker plugin set moritzloewenstein/otel-docker-logging-driver \
  OTEL_DOCKER_SPOOL_DIR=/var/lib/otel-logs \
  OTEL_DOCKER_SPOOL_MAX_BYTES=67108864 \
  OTEL_DOCKER_MAX_RECORD_BYTES=65536 \
  OTEL_DOCKER_CONTAINER_MAX_BYTES=8388608 \
  OTEL_DOCKER_RETRY_INTERVAL=1s \
  OTEL_DOCKER_METRICS_ADDR=127.0.0.1:9090
```

With a spool enabled, each accepted record is committed before FIFO processing
continues. A single worker exports in order and retries failures indefinitely (including
permanent errors). It checkpoints only successful exports and reclaims whole WAL
segments only after the checkpoint is durable. Restart replays pending records
without requiring a new application log. A WAL write failure stops further durable
commits until restart. Delivery is **at-least-once**:
an ambiguous acknowledgement or a crash after receiver acceptance can duplicate logs.
Durable mode also saves active FIFO registrations and retained container metadata
under `inputs/`, so an automatically restarted plugin resumes reading containers
that are still running. Docker does not repeat their StartLogging calls. Explicitly
stopped or removed inputs are not restored. Registrations exclude container environment
variables and unselected labels; their small metadata files are outside the logical
queued-payload byte limit. Memory-only mode does not persist these registrations:
restart its application containers after a plugin process restart. Records still
in Docker's buffers or being decoded when a process dies are not committed spool
records and have no durability guarantee.
A permanently rejected record/batch can hold up the queue; alert on errors/backlog.

Once the estimated pending OTLP payload (including an in-flight export) reaches
one configured request budget, or the spool reaches 87.5% of its byte limit,
durable FIFO readers give the exporter a short window (up to 50 ms per exporter
progress interval) to free capacity. If a frame would exceed the container or spool
quota, the reader commits the frames that fit, then waits for a durable export
acknowledgement before retrying the remaining frames in order. This slows the
application in Docker's blocking mode while the exporter catches up.

If no acknowledgement arrives for one second at capacity, that reader drops
new records that do not fit until acknowledgements resume. A record that can
never fit is dropped immediately. Neither case evicts accepted records.

The example spells out the default 64 KiB record cap and 8 MiB per-container quota
within the 64 MiB global spool; tune these to your workloads. The queue has no
record-count limit; remove the old `OTEL_DOCKER_QUEUE_SIZE` setting. Many small records
can increase RAM use and drain latency even if they fit the byte quota. Docker can also
split one application line into multiple records: the per-record size cap does not
reassemble or limit an entire application line.
Container byte accounting is rebuilt from the spool on restart and released only
on acknowledgement (or a memory-only discard). Previously accepted records still
replay if the new record/container limits are lower than the existing backlog;
new admissions must respect those limits. The global spool byte limit still applies
to replay; if it is lower than the retained backlog, startup fails without discarding it.

The queue survives disable/enable of the same managed plugin, but its root filesystem
is **not a host bind mount**: removal, upgrade/replacement, or loss of Docker's data
directory can destroy it. Drain the queue before those operations. The certificate
mount is not a spool mount. For stronger storage lifetime guarantees, customize the
manifest with a persistent host mount and separately verify the upgrade procedure.
The byte limit counts pending frames and their shared metadata, not physical file
usage. WAL segments are normally preinitialized to 4 MiB; an active checkpoint
segment can remain even after the queue drains. Reserve disk space for rotation and monitor
the host filesystem. Logs on disk are not encrypted. Disk/fsync latency backpressures
the FIFO; Docker non-blocking logging can drop earlier, before the driver sees a record.

To opt out explicitly, set `OTEL_DOCKER_DELIVERY_MODE=memory`. Clear any explicit
`OTEL_DOCKER_SPOOL_DIR`, `OTEL_DOCKER_SPOOL_MAX_BYTES`, and
`OTEL_DOCKER_RETRY_INTERVAL` settings; conflicts fail startup rather than being ignored.
Switching modes does not delete or replay a previous disk backlog: drain durable
delivery before switching, or switch back to replay the retained queue. Memory mode
drops newest on overflow and discards a batch after the exporter's retries fail.
Record-size and per-container byte limits retain the same defaults. Clear any explicit
`OTEL_DOCKER_QUEUE_MAX_BYTES` before switching back to durable delivery.
Memory mode supports queue/live snapshots
but loses its queue and active input registrations on process restart.
Exports coalesce arrivals for up to 5 ms, skipping that wait once the backlog reaches
640 KiB of queue bytes. Each request is capped at `OTEL_DOCKER_OTLP_MAX_REQUEST_BYTES`
of serialized OTLP protobuf, before compression, without a per-request record-count
limit. If the exporter or receiver rejects a request for its size (HTTP 413 or a gRPC message-size
error), the driver splits it in FIFO order and acknowledges each successful portion
separately. A rejected single record follows the usual retry or memory-mode drop
policy; in durable mode it remains queued and blocks later records until accepted.
Each durable FIFO reader requests a 512 KiB pipe where the host permits it and
batches up to 1,024 complete records already buffered, without waiting to fill a batch.
The WAL writer groups waiting admissions into a single synchronized frame.
A successful export shares that commit if admissions are waiting. Otherwise it
gets its own commit. Queue capacity and flush completion advance only after the
acknowledgement is durable.
Memory-only delivery is still best-effort and does not use the commit writer.
Durable Docker inputs store the original protobuf frames and share a snapshot of
container and OpenTelemetry metadata. Live readers use Docker frames directly.
For ordinary stdout/stderr batches, gRPC reuses encoded attributes. Partial lines,
mixed resources and other unsupported batches go through the SDK exporter.
Invalid numeric/duration settings, an already-open/corrupt spool, global byte limits
below the existing backlog, or a metrics bind failure stop startup rather than silently
falling back to memory. The spool format is versioned; future incompatible versions
must be drained or explicitly migrated. Replay preserves retained attributes, resource,
scope, body, timestamps, and severity; the SDK's diagnostic dropped-attribute count is
not reconstructed. Attributes already removed by SDK limits cannot be recovered.

Metrics use the `otel_docker_` prefix:

- `accepted_records_total`, `recovered_records_total`, `exported_records_total`.
- `queued_records` (includes in-flight) and `spool_bytes` (logical bytes; zero in memory mode).
- `export_errors_total` (failed exporter calls, not each underlying network retry) and `storage_errors_total`.
- `dropped_records_total{reason="queue_full|spool_full|oversized|container_full|storage|export|shutdown"}`.
- `container_dropped_records_total{container_id="<full Docker ID>",reason="..."}` – the same local drops attributed to their source container. Series appear on the first drop and remain until process restart; container churn increases metric cardinality. Other metrics remain aggregate-only, and names/arbitrary container labels are not added to metrics. If `docker.container.id` is absent, empty, or not a string, both the metric label and quota use the shared `unknown` bucket.

For example, query `sum by (container_id, reason) (otel_docker_container_dropped_records_total)`
for drops since this process started, then resolve IDs to names/services using Docker
or your inventory. Use `rate`/`increase` for subsequent changes, but they cannot
recover increments before a new series was first scraped. This identifies the
container that **lost** the record, not necessarily
the container that filled a shared global queue. When multiple limits are exceeded,
each record is counted once: record size first, then container bytes, then the global
byte quota (`spool_full` in durable mode or `queue_full` in memory mode).

Counters reset at process restart; recovered records are counted separately from newly
accepted records. Export success means the configured SDK exporter returned success,
not that every record was durably stored by the backend. Metrics count local drops only;
they cannot see Docker-side loss, downstream partial rejection, or backend loss. The
shutdown drop counter is best-effort to observe before the listener closes; scrape
regularly and use a persistent external metrics backend. Graceful shutdown drains for
up to five seconds; durable leftovers remain queued, while memory-only leftovers are lost.

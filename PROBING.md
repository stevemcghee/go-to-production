# Multi-Layer Connectivity Probing

This application runs a background connectivity prober (`internal/connectivity`) that tests network reachability once per minute across multiple layers—from local loopback up through GCE metadata, public internet ASNs, and Google Cloud APIs—and writes structured JSONL records to local disk.

## Why Local Disk?

During partial network failures, centralized telemetry (Cloud Logging, Cloud Monitoring, or Cloud Trace) can fail at the same time as the application. Writing probe results to a rotating local file preserves an independent, minute-by-minute timeline of what succeeded, what stalled, and which exact phase failed (DNS, TCP, TLS, auth, or HTTP/SQL).

## How It Works

- **Cadence and isolation**: One sweep runs every `1m` (configurable via `CONNECTIVITY_INTERVAL`). All probes run in parallel with a bounded `10s` per-probe timeout (`CONNECTIVITY_TIMEOUT`), so a wedged socket on one target never delays other probes.
- **Fresh connections for HTTP probes**: HTTP probes disable keep-alives (`DisableKeepAlives: true`) so every sweep performs a full DNS lookup, TCP handshake, TLS handshake, and HTTP request. Each phase is timed independently using `net/http/httptrace`.
- **Pooled connections for SQL probes**: Cloud SQL probes run `SELECT 1` through the application's live `sql.DB` pools (`app.DB` and `app.DBRead`) so they catch stale or half-open pooled TCP connections across the `cloud-sql-proxy` sidecar.
- **Bounded disk usage**: Results append to a size-rotating JSONL file (10 MiB max per file, 3 rotated backups `.1`–`.3`, `0600` permissions). In Kubernetes (`k8s/base/rollouts/todo-app-rollout.yaml`), logs write to a `64Mi` `emptyDir` mounted at `/var/log/connectivity/connectivity.jsonl`.
- **Fail-open startup**: If the log file cannot be opened at startup, the app logs a warning and continues serving HTTP traffic normally.
- **Zero secret persistence**: Responses from metadata token and Secret Manager probes are drained to `io.Discard` and never written to disk or stdout.

## Probe Matrix

| Target | Layer | Endpoint / Check | Failure Modes Isolated |
| :--- | :--- | :--- | :--- |
| `localhost` | `loopback` | `http://127.0.0.1:<PORT>/healthz` | Kernel socket or ephemeral port exhaustion, local server stall, CPU starvation. |
| `metadata_ip` | `link_local` | `http://169.254.169.254/computeMetadata/v1/instance/zone` | Host Andromeda/vNIC dataplane or metadata agent stall (bypasses DNS). |
| `metadata_dns` | `link_local_dns` | `http://metadata.google.internal/computeMetadata/v1/instance/zone` | Local DNS resolver (`169.254.169.254:53`) failure when `metadata_ip` is healthy. |
| `dns_8888` | `internet_google` | `https://8.8.8.8/dns-query?name=googleapis.com&type=A` | Cloud NAT / external egress failure or TLS/MTU blackhole to Google's ASN without using cluster DNS. |
| `dns_1111` | `internet_cloudflare` | `https://1.1.1.1/dns-query?name=googleapis.com&type=A` | External peering or routing asymmetry against a non-Google ASN (Cloudflare). |
| `gcp_metadata_token` | `gcp_auth` | `http://169.254.169.254/computeMetadata/v1/instance/service-accounts/default/token` | GKE Workload Identity or IAM token-minting stalls and outages. |
| `gcp_oauth2` | `gcp_auth` | `https://www.googleapis.com/oauth2/v3/certs` | Global Google auth frontend reachability, DNS, and TLS. |
| `gcp_cloudsql_primary` | `gcp_sql` | `SELECT 1` on `app.DB` | Cloud SQL Auth Proxy sidecar, VPC/PSC path, or half-open pooled TCP drops. |
| `gcp_cloudsql_replica` | `gcp_sql` | `SELECT 1` on `app.DBRead` *(when configured)* | Cross-region read replica connectivity and failover path. |
| `gcp_bigquery` | `gcp_api` | `https://bigquery.googleapis.com/bigquery/v2/projects/<PROJECT_ID>/datasets?maxResults=1` | BigQuery REST L7 frontend availability and Workload Identity auth (`roles/bigquery.metadataViewer`). |
| `gcp_storage` | `gcp_api` | `https://storage.googleapis.com/storage/v1/b/<BUCKET>` *(or `/generate_204`)* | Cloud Storage / Private Google Access / GFE HTTP path. |
| `gcp_secretmanager` | `gcp_api` | `https://secretmanager.googleapis.com/v1/<SECRET_NAME>:access` | Secret Manager control plane + KMS path (reuses existing `roles/secretmanager.secretAccessor`). |
| `gcp_logging` | `gcp_api` | `https://logging.googleapis.com/$discovery/rest?version=v2` | Cloud Logging API reachability (confirms when log shipping itself is unreachable). |
| *(custom)* | `custom` | Configured via `CONNECTIVITY_EXTRA_URLS` | Any additional internal or external HTTP/HTTPS endpoints. |

## Reading Failure Patterns

Compare probes from the same 1-minute sweep to pinpoint the failing layer:

- **`metadata_ip` OK, `metadata_dns` fails (`dns`)**: Host network is up, but local DNS resolution is broken.
- **`dns_8888` OK, `dns_1111` fails**: Egress to Google's network works, but external internet peering or NAT to third-party ASNs is impaired.
- **`tcp_ms` succeeds, `tls_ms` times out**: Classic Path MTU Discovery (PMTUD) blackhole (small SYN/SYN-ACK packets pass, larger TLS handshake packets drop).
- **L3/L4 probes OK, `gcp_bigquery` or `gcp_secretmanager` fails with `auth` (401/403)**: Network and TLS succeeded; IAM binding or Workload Identity token exchange failed.
- **All HTTPS probes OK, `gcp_cloudsql_primary` fails (`sql` / `sql_timeout`)**: Issue is isolated to `cloud-sql-proxy`, Private Services Access/VPC peering, or Cloud SQL itself.
- **`gcp_logging` fails while other probes keep logging locally**: Centralized log ingestion is impaired; local JSONL file retains the ground truth.

## Log Format

Each probe writes one JSON object per line:

```json
{
  "timestamp": "2026-12-09T22:55:00.123456Z",
  "region": "us-central1",
  "cluster": "todo-cluster-central",
  "hostname": "todo-app-go-7f9c4b6d8-x2k9p",
  "target": "gcp_bigquery",
  "layer": "gcp_api",
  "protocol": "https",
  "endpoint": "https://bigquery.googleapis.com/bigquery/v2/projects/irtco-sandbox/datasets?maxResults=1",
  "ok": true,
  "http_status": 200,
  "resolved_ip": "142.250.190.74",
  "tls_version": "TLS 1.3",
  "dns_ms": 1.42,
  "tcp_ms": 2.18,
  "tls_ms": 11.65,
  "ttfb_ms": 48.31,
  "total_ms": 63.89
}
```

When a probe fails, `ok` is `false` and `error_class` is set to one of:
`dns`, `tcp_timeout`, `tcp_refused`, `network_unreachable`, `tls`, `timeout`, `auth`, `http_4xx`, `http_5xx`, `sql`, `sql_timeout`, `net_op`, `canceled`, or `other`.

## Configuration

| Environment Variable | Default | Description |
| :--- | :--- | :--- |
| `CONNECTIVITY_LOG_PATH` | `/tmp/connectivity.jsonl` *(GKE rollout sets `/var/log/connectivity/connectivity.jsonl`)* | Local JSONL output file path. Set to `disabled` to turn off probing. |
| `CONNECTIVITY_INTERVAL` | `1m` | Go duration between probe sweeps (for example, `30s`, `1m`, `5m`). |
| `CONNECTIVITY_TIMEOUT` | `10s` | Per-probe timeout. |
| `CONNECTIVITY_GCS_BUCKET` | *(empty)* | Optional bucket name for authenticated GCS metadata probing. |
| `CONNECTIVITY_EXTRA_URLS` | *(empty)* | Optional comma-separated `name=url` pairs (for example, `pubsub=https://pubsub.googleapis.com/$discovery/rest?version=v1`). |

## Prometheus Metrics

Exposed on the existing `/metrics` endpoint:

- `connectivity_probe_up{target,layer}` — `1` if the last probe succeeded, `0` if it failed.
- `connectivity_probe_duration_seconds{target,layer}` — total duration of the last probe in seconds.

## IAM Requirements

`terraform/iam.tf` grants `todo-app-sa` the read-only `roles/bigquery.metadataViewer` role so `gcp_bigquery` can call `datasets.list` without query or table-data permissions. Secret Manager and Cloud SQL probes reuse the service account's existing `roles/secretmanager.secretAccessor`, `roles/cloudsql.client`, and `roles/cloudsql.instanceUser` grants.

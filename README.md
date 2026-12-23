# argus

Read-only, detailed health checks for the homelab Kubernetes cluster and its hosts, served over a
versioned HTTP/JSON API.

Each check reports one result per dimension (`ok`, `n/a` or a fixed reason code) plus the raw values
behind it, per item and aggregated per collection, so a consumer can alert on a single field and see
exactly what failed. Gatus is the first consumer; the API is not tied to it.

Argus replaces the homelab's separately deployed monitors with one static Go binary:

- pgBackRest backup completion freshness (absorbs [backrestwatch](https://github.com/zekihan/backrestwatch))
- PostgreSQL cluster health (Crunchy `PostgresCluster`)
- PVC filesystem fill from verified kubelet statistics (80% default), including pgdata and Redis
- DNS over HTTPS: a decoded positive answer through the public route, not just HTTP 200
- Longhorn volumes, replicas, backup targets and system backups
- cert-manager certificates and the shared PostgreSQL PKI
- External Secrets sync and store readiness
- CronJob freshness and run history
- Kubernetes nodes and Argo CD Applications
- Host health over SSH through a fixed, forced-command probe

It performs no writes to the cluster other than its own state ConfigMap, never reads Secret contents,
and never echoes raw condition messages, API bodies or spec fields.

## API

On the API listener, every route except `/healthz` requires `Authorization: Bearer <token>`.
Check routes respond 200 when every result is healthy (`ok` or `n/a`) and 503 otherwise.
`/healthz` always responds 200. The status code for `/v1/checks` depends only on its process
results (`apiserver`, `sample_fresh`).

| Route | Body |
| --- | --- |
| `/metrics` on `:9090` (`metricsAddress`, empty disables) | Internal Prometheus endpoint with `http_requests_total` and `http_request_duration_seconds` by method, route, status and `consumer`, `argus_collection_healthy` by collection, `argus_pbs_last_backup_timestamp_seconds` and `argus_pbs_oldest_verification_timestamp_seconds` by datastore, backup type and backup id, `argus_truenas_task_last_success_timestamp_seconds` by task kind and name, plus Go runtime and process metrics |
| `/v1/<collection>/<item>` | one item: `results` per dimension plus `collection`, raw `values` |
| `/v1/<collection>` | per dimension `ok` or the failing items, plus `collection` and `inventory`; `items` gives each item's verdict |
| `/v1/checks` | every route and its verdict; `results.apiserver` and `results.sample_fresh` describe the process |
| `/v1/summary` | bounded per-item current health, failure reasons, seven-day uptime and coverage, latency and incident state |
| `/v1/incidents` | open, closing and recently closed incidents, with suppression and delivery state |
| `/v1/history/<collection>/<item>` | one item's samples within the last seven days, newest first |
| `/v1/store/ledger` | a consistent pgBackRest ledger snapshot for `argus once -state`; requires the `operator` token |
| `/healthz` | process liveness only, no authentication |

History paths use literal slashes, for example `/v1/history/longhorn/volumes/immich/library`.
For a singleton, use the collection alone, as in `/v1/history/longhorn/system`.
Sample history and recently closed incidents accept `limit` (default 50, maximum 100) and
`before` (the previous response's `nextBefore` cursor).

"Persistent for" windows (a node cordoned or version-skewed for more than 2h, an Argo CD app
OutOfSync for more than 15m or 7 days) are tracked in memory and restart with the pod: a window
never fails before it has been observed in full, and `observedSinceSeconds` shows how long the
current pod has watched. With nightly `edge` updates, a 7-day window rarely elapses.

Collections: `doh`, `pvcs`, `hosts`, `nodes`, `postgres`, `pgbackrest`, `longhorn/volumes`, `longhorn/system`,
`cronjobs`, `certificates`, `pki`, `externalsecrets`, `clusterexternalsecrets`, `secretstores`,
`clustersecretstores`, `argocd`, `pbs/backups`, `truenas/tasks`.

```json
{"check":"longhorn/volume","target":"immich/library","healthy":false,
 "observedAt":"2026-11-07T14:11:28Z","summary":"backup: backup_stale(last 1d7h, max 1d2h)",
 "results":{"collection":"ok","volume":"ok","state":"ok","robustness":"ok","replicas":"ok",
            "backup":"backup_stale(last 1d7h, max 1d2h)","scheduled":"ok","snapshots":"ok"},
 "values":{"sizeBytes":53687091200,"replicasHealthy":2,"replicasDesired":2,"attached":true}}
```

## Status listeners and API tokens

- `uiAddress` enables a separate plain HTTP listener for the private status page, item history,
  and the `/healthz` and `/health` liveness routes. Restrict access at the ingress because this
  listener has no bearer authentication.
- `publicAddress` enables a separate plain HTTP listener that serves only `/watchdog`. It requires
  `store` and returns 200 when the watchdog is up or 503 when it is down.
- Both settings take a `host:port` address and default to empty (disabled). Enabled listeners
  sharing a port must bind to distinct, non-wildcard hosts.
- `accessControl.tokens` is a list of `{"name":"operator","file":"/path/to/token"}` entries. The
  allowed names are `default`, `operator`, and `sdash`. Names and absolute file paths must be
  unique. An explicit `default` entry overrides the legacy `tokenFile` credential. The API uses the
  token name as the request metrics' `consumer` label, and unauthenticated requests use
  `unauthenticated`.

## Command line

```sh
argus serve -config /config/config.json            # the service
argus serve -config config.json -check-config      # validate configuration only
argus once -config config.json -check cronjobs     # one collection; exit 0 healthy, 1 unhealthy, 2 usage or config error
kubectl --context <ctx> proxy --port 8001 &
argus once -api-url http://127.0.0.1:8001 -check pki-lifecycle
argus once -check pki-lifecycle -snapshot certificates.json
argus state validate -file evidence.json           # check an exported backrestwatch ledger before import
argus pgbackrest-verify -log /verify/db-verify.log # judge one pgbackrest verify run; exit 0 ok, 1 not ok
```

Plain HTTP is accepted only for a loopback origin such as `kubectl proxy`. `once` never writes. A
failed collection (API error, 403) is reported in the envelope and exits 1, like any unhealthy result.

`pgbackrest verify` exits 0 even when it finds invalid files, so a scheduled verify Job runs it with
`--verbose --log-level-file=info --log-path=/verify` and then `argus pgbackrest-verify` on that file.
It prints a JSON report of the newest run (result code, backup and WAL counts, invalid backup labels)
and exits 1 unless the run ended successfully, logged one `status: ok` block whose counts all agree,
and verified at least one backup. Result codes: `ok`, `no_run`, `incomplete`, `command_failed`,
`no_result`, `ambiguous`, `verify_error`, `no_backups`, `unreadable`. The Job's failure then reaches
the `cronjobs` check.

## Development

`make lint test test/race test/integration` (or `make audit`), `make chart-test`,
`make container-test`, `make release-check`. See [docs/design.md](docs/design.md) for the design,
[docs/parity.md](docs/parity.md) for the mapping from each replaced monitor's tests,
[charts/argus/README.md](charts/argus/README.md) for deployment and
[docs/publishing.md](docs/publishing.md) for releases.

## License

GNU Affero General Public License v3.0. See [LICENSE](LICENSE) and [NOTICE](NOTICE).

### Authenticated journeys

Run `argus journeys` in a separate pod without a service account token. Only
the Argus scheduler should reach port 8082. Each GET performs one attempt and
returns 204 for verified content or 502 for failure. A concurrent request for
the same check gets 429. The process records the check name, start time and
outcome, never upstream bodies or errors. Schedule the checks as ordinary HTTP
probes with a 45-second deadline, an hourly interval and the service policy.
Use `/ready` only for pod readiness.

The fixed targets and file names are in `internal/journey`. Project only the
dedicated test credentials into `/etc/journeys`. The Home Assistant request
alone also uses the Argus client certificate in `/etc/identity`. Replacing a
mounted Secret takes effect on the next check. Forgejo uses go-git to clone a
private repository into memory and read the committed fixture. Vaultwarden
supports personal secure notes with the PBKDF2 profile and authenticated
type 2 fields, including wrapped item keys. The server receives the test
account's API credentials. Its master password stays in the worker.

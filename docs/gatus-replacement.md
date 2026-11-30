<!--
Design for replacing Gatus with Argus. Paths without a repository prefix refer to the homelab GitOps
repository (zekihan/homelab). Inventory taken on 2026-11-30 from homelab main 05ce44d32 and the live
Gatus (v5.38.0 fork) in cluster-1. design.md stays the source of truth for everything it already
decides; this document extends it and names what it supersedes.
-->
# Argus replaces Gatus

Status: proposal. The owner's decisions are recorded in the review log; no review round yet.

## Context

Argus already absorbed the custom monitors and serves verdicts over its API, but Gatus still
probes, decides when to page, sends every notification, stores history and draws the status page.
Gatus runs **314 checks** (200 endpoints, 114 suites):

| Kind | Count | Where |
|---|---|---|
| Black-box probes (HTTP, TCP, TLS, DNS, SSH banner, RDAP) | 113 | `apps/gatus/config/{ingress,core,dns,apps,media,admin,infrastructure,services,access,hosts-banner,t3-mesh}.yaml` |
| Upstream source repositories (archived or gone) | 119 | `config/upstreams.yaml`, `upstream-catalog.yaml` |
| Argus verdicts relayed (aggregates, per-item, the `argus` gate) | 67 | `config/argus.yaml` |
| VictoriaLogs LogsQL counts | 14 | `config/{services,ssh-logins,etcd}.yaml` |
| Gatus storage watchdog (polled by UptimeRobot) | 1 | `config/watchdog.yaml` |

What Gatus costs today:

- **Dependencies are a workaround.** Gatus has no inhibition, so the chart renders every check with
  `dependsOn` as a suite that re-runs its gates first (`templates/configmap.tpl`). It is best effort:
  a flapping gate still lets dependents count failures, `always-run` pairs results with the wrong
  steps, and suite steps ignore `default-alert`. The suites API takes about 31 s, so Gatus runs a
  fork, `docker.io/zekihan/gatus:v5.38.0-suites-perf` (OPS-417, TwiN/gatus#1909).
- **Argus is evaluated twice.** Argus computes a verdict, then Gatus re-applies thresholds and gates,
  and every Argus dimension must be repeated as a Gatus condition.
- **A PostgreSQL cluster exists only for history**: the `gatus` PostgresCluster with PgBouncer,
  custom TLS, HBA rules and two pgBackRest repositories (bucket `noqer-postgres-gatus`), which Argus
  in turn has to watch.
- **Negative TLS checks pass when the target is down.** `[CONNECTED] == false` (mTLS without a
  certificate) can't tell a refused handshake from an outage.
- **Kubernetes API checks skip TLS verification** and send a non-expiring legacy ServiceAccount
  token (`templates/kube-api-health.yaml`), because Gatus cannot pin the k3s CA.
- **Most checks never reach the dashboard widget.** SDash reads only `/api/v1/endpoints/statuses`,
  so none of the 114 suites shows up there. That covers every check with a dependency: all of Apps,
  Media, Admin and Access control.
- **No maintenance window.** The weekly Sunday outage (03:25–03:50 UTC) is filtered only by the
  homelab-watch job, not by paging.
- **Two notification paths page for the same condition.** vmalert/Alertmanager (CT 116) and Gatus
  both send to the same Telegram chat for certificate expiry, Longhorn degradation and backups,
  pgBackRest and PBS backup age, Argo CD sync and health, and PVC fill.
- **Coverage drifts silently.** 12 of the 70 hostnames routed by Gateway API HTTPRoutes have no
  HTTP probe, among them Forgejo's web UI `git.noqer.com` (only its SSH port is checked), and
  nothing notices a new route without a check.

**Goal:** Argus becomes the in-cluster monitor end to end. It probes, decides, notifies and shows,
it is itself watched from two independent places, and Gatus and its database are retired. Every
rule in design.md still applies: strict and backward-compatible config, fixed reason codes,
fail-closed checks, response and log hygiene, a single writer for state, and edge images on a
released chart.

## What Gatus does today, and where each part goes

| Function | Today (Gatus) | Goes to |
|---|---|---|
| **Watched:** app, console and infrastructure health on the public path | ~60 HTTP checks: status code, JSON fields, latency < 5 s, served certificate > 14 days; GET, HEAD, POST; redirects not followed | Argus `http` probes |
| Ingress paths | Gatehouse LAN VIP (plain HTTP 301), LAN via cluster DNS, LAN IPv6, Cloudflare tunnel (`Cf-Ray`), frp edge (TCP), frp, three frp gateways, frp HTTP redirect | Argus `http`/`tcp` probes, gates |
| Access control (negative checks) | mTLS allowed, canary identity, no certificate, unlisted path and method, LAN mTLS, mesh viewer and hub canaries, Gatehouse without or with an invalid session, sign-in redirect, bearer token valid and invalid, header stripping, client-address spoofing on three paths (20) | Argus `http` with client identities and OAuth2; the TLS refusal must be proven, not inferred |
| Machine probes | Authelia client-credentials bearer (`authelia.bearer.authz`) on 4 checks | Argus OAuth2 client |
| TCP | frp edge, Syncthing 22000; Redis `PING` expecting `NOAUTH` | Argus `tcp` |
| TLS passthrough | mesh hub handshake and certificate | Argus `tls` |
| DNS | cluster DNS, Technitium 01 and 02 forwarding, LAN A and AAAA answers (7) | Argus `dns` |
| SSH reachability | banners of TrueNAS, Home Assistant, bastion public (31500), Git public (31501) | Argus `ssh`, now with a pinned host key |
| Domain registration | RDAP expiry of `noqer.com`, hourly | Argus `domain`, plus registry status and nameservers |
| Kubernetes API | `/readyz` on the VIP and the three control planes, certificate > 30 days, unverified TLS | Argus `http` with the cluster CA and its own token |
| Log-derived signals | PostgreSQL PANIC and stuck WAL archiving, PGO operator OOM kills and restarts, approver-policy denials, three SSH login rules, journal freshness of 4 hosts, etcd WAL `slow fdatasync` of 3 members (14) | **vmalert** (*Not in Argus*) |
| Upstream repositories | 118 GitHub and 1 Codeberg `archived == false`, every 6 h, one request each; no check of last activity | Argus `upstreams` collection, batched, plus a quiet `stale` result |
| Relayed alerts | t3-mesh hub `/alerts/<name>` (3 machines × 4 kinds, plus `stale-config`) | Argus `http` |
| Argus verdicts | 67 relay checks | gone: Argus notifies natively |
| **Engine:** schedule | per-check interval (1 min to 6 h), all checks at startup, global concurrency 3 | Argus scheduler with per-item offsets |
| Dependencies | `id`/`dependsOn` rendered as suites; gates `gatehouse`, `cluster-dns`, `lan`, `cloudflare`, `frps`, `frp`, `redis`, `authelia`, `victorialogs`, `argus` | Argus native gates (*Dependencies*) |
| Connectivity | `1.1.1.1:53` checked every 60 s; evaluation pauses while offline | built-in `internet` gate; probes keep running |
| Client defaults | public resolver 1.1.1.1 over TCP, cluster DNS opt-in, IPv4, 10 s timeout, `Cache-Control: no-cache`, `Connection: close` on mTLS, User-Agent `Gatus_cluster-1_… (Linux)` that GoAccess classifies as Uptime | Argus probe defaults; GoAccess learns the new agent |
| **Notified:** channel | Telegram, one bot and chat, `Source Cluster: cluster-1` | Argus Telegram notifier |
| Policies | standard 5 failures / 3 successes; fast 2/1 (backups, CronJobs, PVC usage, t3-mesh); immediate 1/1 (upstreams); reminder every 24 h; resolved notifications | Argus duration-based policies (*Alerting*) |
| Grouping, silences, maintenance | none | batching, maintenance windows; ad-hoc silences later |
| **Stored and measured** | PostgreSQL history (success, duration, status, certificate expiry); `/metrics` scraped into VictoriaMetrics (`gatus_results_*`, unused by any rule or dashboard) | 24 h in memory, long-term in VictoriaMetrics; no database |
| **Shown** | dashboard on `status.noqer.com` behind mTLS; SDash widget; homelab-watch and cluster-health-audit read endpoint and suite statuses through a port-forward | Argus status page, authenticated API, per-consumer tokens |
| **Watched itself** | public `gatus.noqer.com/health` and the storage badge, polled by UptimeRobot monitor 804651271 (keyword `"message":"up"`, 5 min, email) | Argus `/watchdog`, plus vmalert rules |

## Decisions

- **Split by where the data lives.** Argus pages on everything it observes directly: the Kubernetes
  API, SSH, PBS and network probes. Paging therefore keeps working while CT 116 (VictoriaMetrics,
  VictoriaLogs, vmalert, Alertmanager on one container) is down. vmalert pages on everything
  computed from data stored on CT 116, metrics and logs; those checks can't run without CT 116
  anyway. Gatus's 14 LogsQL checks therefore move to vmalert, not to Argus.
- **Argus sends Telegram itself, not through Alertmanager.** Alertmanager is a single instance next
  to the data on CT 116; routing through it would make every in-cluster page depend on that
  container. Argus and the vmalert/Alertmanager pipeline instead watch each other (*Watching the
  watchers*).
- **Typed probes, no condition language.** Each probe kind has fixed result dimensions, and its
  expectations are typed fields validated at load. A probe can't express "any connection failure
  is fine".
- **Dependencies suppress notifications, never evaluation.** Every check runs on its own schedule
  and keeps its history. A failing gate suppresses its dependents' notifications, and its own page
  counts what it suppressed.
- **No database.** Recent history (24 h per item) lives in memory. Long-term history is
  VictoriaMetrics, which already keeps 60 days. Only alert state persists, in a ConfigMap handled
  like the pgBackRest ledger.
- **One Deployment.** A second Deployment of the same image for black-box probes (no RBAC, no SSH
  key) was considered and rejected: notifications, gates and the status page would need federation
  between the two. Instead, each new credential is scoped down:
  - the probe client identity is restricted to the exact methods and paths Argus probes on each
    host, as Home Assistant's rule for `gatus-cluster-1` already is;
  - the OAuth client gets only `authelia.bearer.authz`;
  - the GitHub token reads only public metadata.

  Argus already has public TCP 443 egress for DoH, so the egress gain is ports, not reach.

## Probes

### Common fields

| Field | Meaning |
|---|---|
| `name` | unique in its group; the item is `<group>/<name>`, routed at `/v1/probes/<group>/<name>`; each group is a collection with the usual aggregate |
| `kind` | `http`, `tcp`, `tls`, `dns`, `ssh` or `domain` |
| `intervalSeconds`, `timeoutSeconds` | default 300 and 10 |
| `resolver` | `public` (default: the configured public servers over TCP, 1.1.1.1 and 1.0.0.1), `cluster` or `system` |
| `ipFamily` | `4` (default) or `6` |
| `connectTo` | an IP to dial instead of resolving; SNI and `Host` stay the URL's host |
| `gate` | makes this item a gate with that id |
| `dependsOn` | gate ids (*Dependencies*) |
| `alert` | a policy name (*Alerting*) |

Groups carry `defaults` that items override; lists replace, they don't merge. Unknown fields are
rejected.

Every probe opens new connections (no keep-alive), so each sample measures DNS, TCP and TLS on the
current path; this replaces the `Connection: close` header Gatus needed for mTLS. Probes start at a
deterministic per-item offset within their interval, so a restart or a nightly edge rollout
doesn't fire all of them at once; at most `maxConcurrentProbes` (default 4) run at a time.

### Kinds

| Kind | Dimensions | Expectations |
|---|---|---|
| `http` | `resolve`, `connect`, `tls`, `certificate`, `auth`, `status`, `body`, `latency` | `status` (list), `body` assertions, `maxLatencyMs` (default 5000), `certMinDays` (default 14), `tls: refused` |
| `tcp` | `resolve`, `connect`, `reply`, `latency` | optional `send` and `expectPrefix` (up to 4 KiB read) |
| `tls` | `resolve`, `connect`, `tls`, `certificate`, `latency` | `certMinDays` |
| `dns` | `connect`, `rcode`, `answer`, `latency` | `server`, `protocol` (`udp`, falling back to TCP on truncation, or `tcp`), `name`, `type` (`A`, `AAAA`), `answers` as an exact set |
| `ssh` | `resolve`, `connect`, `host_key`, `latency` | the host key matches the reviewed `known_hosts` |
| `domain` | `connect`, `expiry`, `registry_status`, `nameservers` | `minDays`, expected nameserver set |

A dimension that doesn't apply (no TLS on plain HTTP, `resolve` with `connectTo`) is `n/a`.

**`http`.**
- Methods `GET`, `HEAD` and `POST` (optional fixed body). Redirects are never followed; a 3xx is a
  status like any other.
- `headers` are literal; secret values come only from `auth`.
- `identity` names a client certificate from `probes.identities` (`allowed`, `canary`) or `none`.
  Certificate files are re-read when they change, as the server certificate already is.
- `auth` is one of:
  - `oauth2: <client>`: client credentials from `probes.oauth2`, token cached until 60 s before
    `expires_in`;
  - `bearerFile`;
  - `serviceAccount: true`: the projected token, allowed only for URLs listed in
    `probes.serviceAccountTargets`, so it can't be sent elsewhere by mistake.
- TLS verifies against the system roots plus an optional `caFile`, with an optional `serverName`.
  There is no option to skip verification.
- `body` assertions compare JSON values with their types (`true` is not `"true"`):
  `{"path": "data.pong", "equals": true}`, `{"path": "headers.X-Real-Ip[0]", "notEquals":
  "203.0.113.7"}`, `{"path": "status", "oneOf": ["OK", "ok"]}`, `{"path": "headers.Cf-Ray",
  "exists": false}`, `{"path": "[0].updatedAt", "maxAgeSeconds": 300}` (an RFC 3339 time that is
  neither older nor in the future). `{"text": "ok"}` compares the whole trimmed body. A missing
  path fails every assertion except `exists: false`.
- The body is read up to 1 MiB, compared and discarded; it is never stored, logged or echoed.
  Reasons name the path, not the value: `body: mismatch(status)`, `body: missing(headers.Cf-Ray)`,
  `body: invalid_json`, `body: too_large`.
- `tls: refused` replaces `[CONNECTED] == false`. It passes only when the server rejects the
  handshake for a missing client certificate: the TLS alert `certificate_required`,
  `handshake_failure` or `bad_certificate`, which under TLS 1.3 can surface on the first read after
  the handshake. A DNS or TCP failure fails `connect`, and an accepted handshake fails `tls` with
  `not_refused`.

**`dns`** reuses the DNS message encoding and validation of the DoH check (ID, question, QR, TC,
RCODE). `answer` fails on any record outside the expected set or a missing one; the values list the
answers received, since they are addresses.

**`ssh`** performs the version exchange and key exchange, verifies the host key against the reviewed
`known_hosts` that the hosts check already uses, and closes before authentication; it sends no
credentials. This adds host-key pinning to the TrueNAS, Home Assistant, public bastion (port 31500,
the bastion's key) and Forgejo SSH (31501) banners. Their keys join the generated known-hosts list
(`scripts/ops/known_hosts/pinned_hosts`).

**`domain`** queries RDAP at a configured registry base (`https://rdap.verisign.com/com/v1/`), so
there is no bootstrap lookup, hourly by default.
- `expiry`: the `expiration` event is at least `minDays` (14) away.
- `registry_status`: none of `clientHold`, `serverHold`, `redemptionPeriod` or `pendingDelete` is
  set.
- `nameservers`: exactly the expected set. This one is new.

### Kubernetes API servers

Four `http` probes to `/readyz` on the VIP and each control plane, with `caFile` set to the
projected service-account CA (the k3s server CA that already verifies Argus's own API client),
`auth: {serviceAccount: true}`, body `ok`, `certMinDays: 30`. That retires `gatus-kube-api-health`
and its legacy token. Acceptance confirms that the VIP 192.168.2.80 is a SAN of the serving
certificate; if it isn't, `serverName` names one that is.

### Upstreams (collection)

`upstreams` reads the source catalog (`apps/gatus/upstream-catalog.yaml` moves to
`platform/argus`; the wrapper chart converts it to JSON in a ConfigMap, since Argus parses no YAML).
- **GitHub** repositories are read in one GraphQL query per 100: `isArchived`, `nameWithOwner`,
  the default branch's head commit date (`defaultBranchRef.target.committedDate`) and
  `latestRelease.publishedAt`. None of these fields is a connection, so a query still costs one
  rate-limit point: two requests per pass instead of 118 plus redirects. The rate budget stops
  depending on catalog size or restarts.
- **Codeberg** uses Forgejo REST: the repository's `archived` field, its default branch's commit
  `timestamp`, and the newest release. That is three requests for the one repository.
- Dimensions:
  - `archived`;
  - `found`;
  - `renamed`: the canonical name differs from the catalog key; fix the catalog.
  - `stale`: neither a default-branch commit nor a release in `staleAfterDays` (default 365).
- `stale` details:
  - A repository may set its own `staleAfterDays` in the catalog, with a required comment, for
    stable projects that rarely change.
  - `pushedAt` is not used, because pushes to bot branches (Renovate, Dependabot) refresh it.
  - `stale` is `n/a` for an archived or exempt repository.
  - It fails as `no_activity` when the repository has neither a commit date nor a release, and as
    `invalid_timestamp` for a date in the future.
  - Values carry `lastCommitAt`, `latestReleaseAt` and the age in days.
  - A recent commit is a signal, not proof of maintenance: bot dependency bumps keep dead
    projects fresh. A stale repository therefore asks for a look, not an action. It is notified
    quietly (*Policies*).
- `collection` fails closed on 401, 403, 429, 5xx and GraphQL errors.
- Interval 6 h. Exemptions keep `private: true`, a comment and an owner, as the catalog contract in
  `tests/gitops/test_image_digest_contract.py` requires.
- The fine-grained public-metadata token moves from the `gatus` SOPS document to Argus's. It
  expires 2027-11-11; rotate by 2027-10-28.

### Routes (collection, new)

`routes` lists the hostnames of every Gateway API HTTPRoute: get/list on
`httproutes.gateway.networking.k8s.io`, which holds no secrets. Dimension `coverage` fails for a
hostname that is neither the URL host of an `http` or `tls` probe (or of the DoH check) nor in
`routes.exempt` with a reason. It ships with `alert: quiet`. Today it would name 11 hostnames
(`dns.noqer.com` is covered by DoH):

- `git.noqer.com`, `victorialogs.noqer.com`, `youaud.noqer.com`, `whoami.noqer.com` and
  `whoami-open.noqer.com`, which need a probe or an exemption;
- `auth-admin-cluster-1`, `auth-user-cluster-1`, `gatehouse-ready-cluster-1`, `sops-cluster-1`,
  `victorialogs-upload` and `victoriametrics-upload`, which are reviewed one by one.

### Built-in gates

- `internet`: TCP connects to two configured resolvers (1.1.1.1:53, 9.9.9.9:53) every 60 s; healthy
  if either answers. Every probe with `resolver: public` depends on it implicitly.
- `apiserver`: the existing process result. Every Kubernetes collection depends on it, so an API,
  token or RBAC-wide failure pages once, as the `argus` gate does today.
- A collection whose `collection` dimension fails (stale sample, API error, 403) gates its own
  items.

## Dependencies

- Any item can be a gate (`gate: <id>`); `dependsOn` lists gate ids. Unknown ids and cycles fail at
  load.
- A dependent's notification is suppressed while any gate on its path, transitively, is unhealthy,
  stale or not yet sampled.
- A dependent's failing window starts at the later of its own first failure and the moment all its
  gates became healthy. So it fires only after failing for its full `after` window with every gate
  healthy throughout. That closes the flapping-gate leak Gatus documents as best effort.
- The gate's own page says how many dependents are failing and suppressed. When the gate resolves,
  dependents that still fail start their window then.
- The status page shows a suppressed item as `blocked by <gate>`, with its real result.
- Today's graph carries over as is:

  | Gate | Depends on |
  |---|---|
  | `gatehouse` | none |
  | `cluster-dns` | none |
  | `lan` | `gatehouse`, `cluster-dns` |
  | `cloudflare` | `gatehouse` |
  | `authelia` | `cloudflare` |
  | `frps` | none |
  | `frp` | `gatehouse`, `frps` |
  | `redis` | none |

  DoH depends on `cloudflare`. The `victorialogs` gate leaves with the log checks, and the `argus`
  gate becomes the built-in `apiserver`.

## Alerting

### Alert unit and state

- One alert per item; the message lists its failing dimensions.
- A collection's `collection` and `inventory` dimensions form the collection's own alert. A failing
  `collection` dimension suppresses its items (their data is stale anyway).
- States: `ok`, then `pending` (failing, window running), then `firing`, then `resolving` (passing,
  resolve window running), then `ok`. A suppressed alert is `inhibited`, an alert in a maintenance
  window `maintenance`.
- The state persists in its own ConfigMap, `argus-alerts`, so its size and write rate stay apart
  from the pgBackRest ledger. It is handled like `argus-state` in design.md:
  - created once by the chart with `Prune=false,Delete=false`, and covered by the name-scoped
    `ignoreDifferences` rule;
  - RBAC allows get/update on that one name;
  - `{version, alerts}` with a conditional PUT, read-back on conflict and a strict load.
- Only alerts that are not `ok` are stored, at roughly 120 bytes each. A cluster-wide outage of
  all ~850 items is about 100 KiB, so the cap is 200 KiB, like the ledger's. A document over the
  cap isn't written, `/v1/checks` reports `alert_state: oversized`, and `/watchdog` fails.
- It is written only on transitions and notifications, at most once per 10 s evaluation tick, so
  the Argo CD refresh load stays negligible.
- After a restart:
  - a stored firing alert whose item passes at its first new sample gets a resolved notification;
  - one that still fails doesn't notify again until its reminder is due;
  - one whose item was removed from config resolves as `removed`;
  - pending windows continue from their stored start, so a restart doesn't reset time-to-page;
  - no alert fires for an item before that item's first sample in the new process.

### Policies

```json
"policies": {
  "standard": {"afterSeconds": 1200, "resolveAfterSeconds": 600, "reminderSeconds": 86400, "notify": "page"},
  "backups":  {"afterSeconds": 1800, "resolveAfterSeconds": 0, "reminderSeconds": 86400, "notify": "page"},
  "upstream": {"afterSeconds": 0, "minFailures": 1, "resolveAfterSeconds": 0, "reminderSeconds": 86400, "notify": "page",
               "dimensions": {"stale": {"notify": "quiet", "reminderSeconds": 604800}}}
}
```

- The chart ships every policy named in the parity table below; these three show the shape.
- An alert fires once the item has failed every sample for `afterSeconds` and at least
  `minFailures` samples (default 2). A single blip never pages unless `minFailures` is 1.
- It resolves once it has passed every sample for `resolveAfterSeconds`.
- `notify` is one of:
  - `page`: a normal Telegram message;
  - `quiet`: a message sent with `disable_notification`;
  - `none`: the status page only.
- `dimensions` overrides `notify` and `reminderSeconds` for named dimensions.
  - An item notifies at the loudest level among its failing dimensions, and reminds at that
    dimension's interval.
  - The upstream policy uses this to make `stale` quiet with weekly reminders, while `archived`,
    `found` and `renamed` still page daily.
- Durations replace Gatus's counts because they keep their meaning when an interval changes.

**Timing parity.** Gatus pages at the Nth consecutive failure, (N−1) × interval after the first
failing poll, and resolves (M−1) × interval after the first passing one. Each policy keeps those
durations. Argus checks page up to one Gatus polling interval sooner than today, because the window
starts at Argus's own first failing sample. The slow windows of the backup checks are kept on
purpose: they absorb the known transient failures right after a VM move or rollout.

| Today (thresholds) | Gatus interval | Page after / resolve after | Argus policy |
|---|---|---|---|
| Ingress (5/3) | 1 min | 4 min / 2 min | `ingress` |
| Most probes, plus certificates, PKI, External Secrets, nodes, Postgres, Argo CD and DoH (5/3) | 5 min | 20 min / 10 min | `standard` |
| Hosts (5/3) | 10 min | 40 min / 20 min | `hosts` |
| Domain (5/3) | 1 h | 4 h / 2 h | `domain` |
| pgBackRest, Longhorn volumes and system backup, PBS (2/1) | 30 min | 30 min / first success | `backups` |
| CronJobs (2/1) | 5 min | 5 min / first success | `cronjobs` |
| PVC usage, t3-mesh (2/1) | 1 min | 1 min / first success | `quick` |
| Upstreams (1/1) | 6 h | first failure / first success | `upstream` |

### Notifications

- **Telegram**, configured with `botTokenFile` and `chatIDFile`. HTML parse mode with every field
  escaped. The text uses only item names, dimension names and reason codes.
- **Batching.** Transitions are collected for `groupWaitSeconds` (30) and sent as one message. A
  node loss is one message, not twenty. Each collection lists at most 10 items plus a count.
- **Message shape:**

  ```
  FIRING 2 · RESOLVED 1 · cluster-1
  ingress/cloudflare: status: unexpected_status(502), since 12:03 (6m), 14 dependents suppressed
  apps/immich: latency: slow(7.1s, max 5s), since 11:52 (17m)
  resolved: hosts/pve-2 after 41m
  https://status.noqer.com/
  ```

- **Reminders.** Every `reminderSeconds` while firing; reminders due in the same window share one
  message.
- **Delivery.** Retries with backoff while the process runs. An alert that fired and resolved while
  undelivered (typically during a WAN outage, which also cuts Telegram) collapses into one line, for
  example `internet: down 12:03–12:41 (38m)`.
- **Hygiene.** Telegram puts the bot token in the request URL, so `*url.Error` text must never be
  logged; delivery errors map to fixed codes (`notify: timeout`, `notify: http_401`).
- **Notifier health.** The notifier calls `getMe` every 5 min, which sends no message. It reports
  `notifier` in `/v1/checks`, `argus_notifier_last_success_timestamp_seconds` on `/metrics`, and
  drives `/watchdog`.

### Maintenance windows

```json
"maintenance": [{"name": "sunday-outage", "weekdays": ["sun"], "start": "03:25", "minutes": 25}]
```

- Times are in UTC.
- An optional `scope` lists groups and collections; the default is everything.
- Inside a window, nothing fires.
- An item that recovers before the window ends is never notified.
- An item still failing at the end starts its `after` window then.

Ad-hoc silences are not in the first cut. A `mute` list in values (item glob, `until` timestamp,
reason) covers planned work through Git. An expired entry is ignored with a log line rather than
failing the load, so config stays backward compatible. An authenticated `POST /v1/silences` with
its own admin token is a later option.

## History, metrics and dashboards

- **History.** A ring per item keeps the last 24 h, at most 1,440 samples: time, verdict, failing
  dimensions and latency. That is about 12 MB for today's ~850 items:
  - 113 probes and 119 upstream repositories;
  - 125 certificates, 107 ExternalSecrets and 11 stores;
  - 68 Argo CD applications;
  - 54 PVCs and 45 Longhorn volumes;
  - hosts, nodes, Postgres clusters, pgBackRest repositories, PBS groups and CronJobs.

  It is lost on restart; VictoriaMetrics holds the long term. The pod's memory request grows
  accordingly.
- **Metrics,** on the existing internal listener:
  - `argus_item_healthy{collection,item}`;
  - `argus_dimension_healthy{collection,item,dimension}` (about 5,000 series, against 180,000
    active today);
  - `argus_probe_duration_seconds{collection,item}`;
  - `argus_certificate_not_after_timestamp_seconds{collection,item}`;
  - `argus_domain_expiry_timestamp_seconds{domain}`;
  - `argus_alert_state{collection,item,state}`;
  - `argus_notifier_last_success_timestamp_seconds`.

  Item names are configured names or object names, already allowlisted.
- **Grafana.** A dashboard `apps/grafana/files/dashboards/argus.json` shows availability per item
  over 7 and 30 days (`avg_over_time(argus_item_healthy[...])`), latency and certificate expiry.
  It replaces Gatus's history charts and, unlike them, survives Argus restarts.

## Status page and API consumers

- **A second listener (`ui`, :8080)** serves `/`, `/items/<collection>/<item>` and `/watchdog`
  without a bearer token.
  - Its NetworkPolicy admits only Traefik and Gatehouse. The mTLS route on `status.noqer.com` is
    the access control, as it is for Gatus's dashboard today.
  - The public route serves exactly `/watchdog`.
- **The page** is server-rendered (`html/template`), without JavaScript, refreshing every 60 s:
  - firing, pending and suppressed alerts and active maintenance first;
  - then each group's items with verdict, failing dimensions with reasons, since when, a 24 h strip
    from the ring, and last latency.

  Its content follows the same hygiene rules as the API.
- **Programs use the authenticated API.** `/v1/checks` stays; this adds `/v1/alerts` (states,
  windows, suppressions) and `/v1/history/<collection>/<item>`.
- **Per-consumer tokens.** `accessControl.tokens` is a list of `{name, file}`. The request metrics
  gain a `consumer` label, and each token can be revoked alone. The existing single
  `existingSecret` stays valid as the token `default`.
- **SDash.** `internal/gatusinfo` becomes an Argus adapter that reads `/v1/checks` with its own token
  and trusts the selfsigned CA bundle. It counts up and down from verdicts and computes uptime from
  `/v1/history`. It covers every item, including the 114 checks the widget can't see today.
- **homelab-watch and cluster-health-audit** (zekihan/skills) port-forward `svc/argus` instead of
  `svc/gatus` and read `/v1/checks` and `/v1/alerts` with the `operator` token. A flap is an item
  that is healthy now but has failures in its 24 h history.

## Watching the watchers

| Failure | Detected by | Notified through |
|---|---|---|
| Argus pod gone or crash-looping | UptimeRobot keyword check on `/watchdog`; vmalert `absent(up{job=~".*argus.*"})` (new: `TargetDown` can't see a target that disappeared) and `ContainerCrashLooping` | UptimeRobot email; Alertmanager Telegram |
| Argus running, notifier broken (revoked token, Telegram unreachable) | `/watchdog` fails; vmalert `ArgusNotifierFailing` on `argus_notifier_last_success_timestamp_seconds` older than 15 min | both |
| Argus running, scheduler stuck | `/watchdog` fails when the loop hasn't ticked for 60 s or any collection is more than 3 intervals old | UptimeRobot |
| CT 116 or a service on it down | Argus probe group `pipeline`: VictoriaMetrics and VictoriaLogs `/health`, vmalert `/health`, Alertmanager `/-/healthy` | Argus Telegram |
| vmalert not evaluating, or not reaching Alertmanager | A `pipeline` probe reads `GET /api/v2/alerts?filter=alertname="Watchdog"` from Alertmanager. A new always-firing `Watchdog` rule, routed to a null receiver, must be `active` with `updatedAt` within 5 min. | Argus Telegram |
| Alertmanager failing to deliver to Telegram | A `pipeline` probe on the VictoriaMetrics query API: `increase(alertmanager_notifications_failed_total{integration="telegram"}[15m]) > 0` must return no series | Argus Telegram |
| Cluster down, or the whole site offline | UptimeRobot; vmalert as well while CT 116 still runs | UptimeRobot email |

`/watchdog` returns `200 {"status":"up"}` only when the scheduler ticked within 60 s, no collection
is more than 3 intervals old, the notifier is healthy, and the last state write (ledger or alerts)
didn't fail. Otherwise it returns `503 {"status":"down"}` with no detail, because the route is public. It is
published as `argus.noqer.com/watchdog` through Cloudflare. The owner repoints UptimeRobot monitor
804651271 to it with the keyword `"status":"up"`; that is an external-account change.

## Configuration

New top-level sections `probes` and `alerting`, plus `routes` and `upstreams` under `checks`. Every field is optional with a safe default, and every new check ships disabled, so an
edge image still accepts the latest released chart's config. CI's `-check-config` against the
released chart covers this.

```json
{
  "probes": {
    "userAgent": "Argus_cluster-1_<random> (Linux)",
    "resolvers": {"public": ["1.1.1.1:53", "1.0.0.1:53"], "internet": ["1.1.1.1:53", "9.9.9.9:53"]},
    "identities": {
      "allowed": {"certFile": "/etc/argus/mtls/tls.crt", "keyFile": "/etc/argus/mtls/tls.key"},
      "canary": {"certFile": "/etc/argus/mtls-canary/tls.crt", "keyFile": "/etc/argus/mtls-canary/tls.key"}
    },
    "oauth2": {"authelia": {"tokenURL": "https://auth.noqer.com/api/oidc/token",
                            "clientIDFile": "/etc/argus/oauth/client_id",
                            "clientSecretFile": "/etc/argus/oauth/client_secret",
                            "scopes": ["authelia.bearer.authz"]}},
    "groupFiles": ["/config/probes/ingress.json", "/config/probes/access.json"]
  },
  "alerting": {
    "mode": "shadow",
    "source": "cluster-1",
    "statusURL": "https://status.noqer.com/",
    "telegram": {"botTokenFile": "/etc/argus/telegram/token", "chatIDFile": "/etc/argus/telegram/chat_id"},
    "policies": {"standard": {"afterSeconds": 1200, "resolveAfterSeconds": 600, "reminderSeconds": 86400, "notify": "page"}},
    "maintenance": [{"name": "sunday-outage", "weekdays": ["sun"], "start": "03:25", "minutes": 25}]
  }
}
```

A group file (one per group, strict JSON):

```json
{"name": "access", "defaults": {"alert": "standard"},
 "items": [
  {"name": "mtls-without-certificate", "kind": "http", "url": "https://whoami-mtls-cluster-1.noqer.com/",
   "identity": "none", "dependsOn": ["frp"], "expect": {"tls": "refused"}},
  {"name": "frp-client-address", "kind": "http", "url": "https://whoami-frp-cluster-1.noqer.com/api",
   "dependsOn": ["frp"], "headers": {"X-Forwarded-For": "203.0.113.7", "X-Real-Ip": "203.0.113.7"},
   "expect": {"status": [200], "certMinDays": 14,
              "body": [{"path": "headers.X-Real-Ip[0]", "notEquals": "203.0.113.7"},
                       {"path": "headers.Cf-Ray", "exists": false}]}}
 ]}
```

- **`alerting.mode`** is `off` (default), `shadow` or `on`. In `shadow`, Argus runs every state
  transition, records it in `/v1/alerts` and logs the message it would send, but sends nothing.
- **`groupFiles`** keep the property of today's layout: one file per group, Helm-templated in the
  homelab wrapper chart (`platform/argus/probes/*.yaml`, rendered to JSON in a ConfigMap), so
  machine lists and catalogs can still expand into items. Each file is validated as strictly as
  the main config, and `-check-config` loads them all.

## Security

- **Secrets** are added to `selfhosted/argus/cluster-1`, which only `argus` reads (it already
  holds the SSH key):
  - Telegram bot token and chat ID;
  - the GitHub token;
  - the OAuth client ID and secret.
- **A separate Telegram bot for Argus**, sending to the same chat. The sender is obvious, and one
  bot can be revoked without silencing the other. Creating the bot is an owner action.
  Alertmanager keeps the existing bot, but its role reads that token from the `gatus` SOPS
  document, so stage 9 moves it to a document of its own before the `gatus` one is deleted.
- **mTLS identities.** A new automation identity `argus-cluster-1` in `libs/mtls-policy`, with
  `constraints` (methods and exact paths) on every route it probes. `whoami-mtls` keeps an
  unconstrained rule, so the unlisted-path and unlisted-method checks still exercise Traefik's
  route matching (404) rather than authorization (403). The `canary-unauthorized` delivery moves
  to the `argus` namespace (`platform/mtls-pki` clients).
- **OAuth.** A new Authelia client `argus` (client credentials, `authelia.bearer.authz`, audience
  the four machine-probe URLs) replaces Gatus's.
- **Hygiene additions.** IP addresses, hostnames, HTTP status codes, DNS RCODEs, TLS alert names
  and RDAP status values from a fixed list become allowlisted parameters. Bodies, header values,
  OAuth, GitHub, RDAP and Telegram error bodies, and GraphQL error messages never appear in
  responses, logs, the status page or Telegram. Tests feed credential-shaped strings through each
  of these paths, as design.md requires for the existing ones.
- **Egress** gains what Gatus has today, minus Gatus's own database:
  - public TCP 80, 22, 31500 and 31501 (443 exists), and TCP/UDP 53 to the configured resolvers;
  - the LAN VIP (192.168.2.81, `fd12:3456:789a:1::81`) on 80 and 443, plus the Traefik and
    Gatehouse pods on 8000 and 8443;
  - Technitium (192.168.2.70, .73) and cluster DNS on 53;
  - the API VIP 192.168.2.80 on 6443;
  - Redis HAProxy 6379, t3-mesh hub 9090, FlareSolverr (192.168.2.82 and pods) 8191, Syncthing
    (192.168.2.83 and pods) 22000;
  - CT 116 (192.168.2.75) on 8428, 8880, 9093 and 9428; its guest firewall must admit the node
    addresses for 8428, 8880 and 9093;
  - TrueNAS (.60) and Home Assistant (.64) on 22.
- **Ingress.** The UI listener admits Traefik and Gatehouse, the API admits SDash, and metrics
  admit vmagent.
- **Policies elsewhere.** Every NetworkPolicy that admits the `gatus` namespace admits `argus`
  instead: redis, t3-mesh, flaresolverr, syncthing, jellyfin, stirling-pdf, whoami, dmarc and
  gatehouse values.
- **RBAC adds** get/list on `httproutes.gateway.networking.k8s.io`, rendered only when `routes` is
  enabled.

## Not in Argus

- **Log-derived checks → a second vmalert on CT 116** (`vmalert-logs`).
  - It runs with `-datasource.url=http://127.0.0.1:9428`, `-rule.defaultRuleType=vlogs`, the same
    Alertmanager, and remote write for its state. One vmalert has one datasource, so VictoriaLogs
    needs its own instance (or vmauth in front of both).
  - Each Gatus query becomes a rule with the same window and threshold. `for` and
    `keep_firing_for` replace the 30-minute windows that were sized to Gatus's five-failure
    threshold.
  - The journal and etcd freshness checks become "no records in 15 minutes" rules, so missing
    telemetry still alerts.
  - Rules live in `ansible/roles/vmalert/files/rules-logs/` and are dry-run in
    `ansible/tests/test_alerting.py`.
  - The SSH fingerprint allowlist and its Ansible-derived test move with them.
- **One owner per signal.** Once Argus pages natively, vmalert drops the rules that duplicate an
  Argus verdict:
  - `CertificateExpiringSoon`, `CertificateExpired`;
  - `LonghornVolumeDegraded`, `LonghornVolumeFaulted`, `LonghornBackupStale`,
    `LonghornBackupFailed`;
  - `PgBackRestBackupStale`, `PveBackupStale`;
  - `ArgoAppOutOfSync`, `ArgoAppUnhealthy`;
  - `PvcFillingUp`.

  It keeps trend and resource rules: fill rates, host disk, temperature, throttling, crash loops,
  OOMs, evictions, CronJob retries, UPS, and the platform and Gatehouse groups. An Argus outage is
  covered by *Watching the watchers*, not by duplicates.
- **`workloads` (design.md, deferred to v2) is dropped.** vmalert already covers crash loops, OOMs,
  evictions and CronJob retries from kube-state-metrics.

## Repo changes (zekihan/argus)

```
internal/probe            kinds http, tcp, tls, dns, ssh, domain; identities, OAuth2 token cache, resolvers, scheduler offsets
internal/checks/probes    probe groups as collections; built-in internet gate; groupFiles loading
internal/checks/upstreams GitHub GraphQL batch, Forgejo REST, catalog file, staleness
internal/checks/routes    HTTPRoute hostname coverage
internal/alert            dependency graph, state machine, policies, maintenance, mute, persistence (alerts.json)
internal/notify/telegram  batching, retries, collapse, getMe health
internal/history          per-item ring
internal/ui               second listener: status page, item page, /watchdog
internal/server           /v1/alerts, /v1/history, per-consumer tokens
internal/dnsmsg           DNS message codec shared by doh and probe/dns (moved out of checks/doh)
charts/argus              ui Service and port; argus-alerts ConfigMap and its RBAC; mounts for identities, OAuth, Telegram, GitHub; probe ConfigMap; HTTPRoute RBAC; egress values
```

Tests:
- one fixture server per probe kind, covering every reason code and especially the TLS refusal
  cases (alert, accepted handshake, TCP refused, DNS failure);
- the alert state machine with a fake clock: windows, `minFailures`, resolve, reminders, gates
  flapping mid-window, maintenance boundaries, restart from stored state, removed items, and
  delivery collapse;
- `alerts.json` through the fake API server, with the same cases as the ledger;
- upstream fixtures:
  - archived, missing and renamed repositories;
  - stale by commit and by release;
  - a catalog override;
  - no activity and future dates;
  - per-dimension `notify`;
- hygiene fixtures for every new external body;
- the edge-against-released-chart config check with probes and alerting present.

## Rollout (separate pushes)

1. **Engine release.** Alert state, dependencies, the notifier with `mode: shadow`, maintenance,
   history, the UI listener, `/watchdog` and per-consumer tokens, applied to the existing
   collections first. Homelab sets `mode: shadow`.
2. **Probe release.** The probe kinds and the `upstreams` and `routes` collections, all disabled by
   default.
3. **Homelab wiring**, with `notify: none` everywhere:
   - port `apps/gatus/config/*.yaml` to `platform/argus/probes/*.yaml`;
   - identities, OAuth client, secrets and network policies on both sides;
   - `mtls-policy` constraints and the Grafana dashboard.
4. **Parity in VictoriaMetrics.**
   - Both systems export per-check verdicts (`gatus_results_endpoint_success`,
     `gatus_suite_results_success`, `argus_item_healthy`).
   - A checked-in mapping (Gatus key → Argus item) drives a query that counts disagreeing samples
     per pair over at least 7 days. Every disagreement is explained; expected ones include TLS
     refusals that now fail during outages and pinned host keys.
   - At least one deliberate failure per probe kind, in bounded windows: scale whoami to zero,
     point a test DNS record at a wrong address, present an unknown SSH host key.
   - The shadow `/v1/alerts` log for the week is compared with Gatus's Telegram history: same
     incidents, no earlier page missing, fewer duplicate messages.

   This replaces design.md's disposable-pod field diff, which Gatus's pass/fail-only storage
   needed.
5. **Log rules** to `vmalert-logs` (homelab Ansible, independent of Argus). Then remove the 14
   LogsQL checks from Gatus.
6. **Notification cutover.** Set Argus to `mode: on`, and verify one deliberate page and its
   resolution. In the next push, set every Gatus alert to `[]`. A short window of duplicate pages
   is preferred to a gap. Gatus keeps running silently for at least 7 days as the rollback.
7. **Consumers:**
   - SDash adapter release and values;
   - the two skills;
   - GoAccess's agent list (`apps/goaccess/values.yaml`, `tests/browsers.expected`);
   - `status.noqer.com` routed to the Argus UI;
   - `argus.noqer.com/watchdog`, then the UptimeRobot repoint (owner);
   - the new Telegram bot (owner).
8. **vmalert:** the `Watchdog` rule and null receiver, `absent(up{argus})`, `ArgusNotifierFailing`,
   and the duplicate removals listed above.
9. **Retire Gatus**, one approved step at a time:
   1. Remove `gatus` from Argus's pgBackRest and Postgres inventories in the same commit as the
      PostgresCluster, or Argus pages `inventory: missing`.
   2. Remove the app's membership. Live objects are deleted in a separately approved step, as in
      design.md stage 8, because applications sync with `Prune=false`. Deleting the Crunchy
      cluster is a destructive step of its own; the `noqer-postgres-gatus` bucket follows the
      owner's retention decision.
   3. Remove the `gatus-cluster-1` identity and its mtls-pki delivery, the Authelia client and the
      `kube-api-health` objects.
   4. Move the Alertmanager bot token and chat ID to their own SOPS document and re-point the
      `alertmanager` role (a Semaphore run) before deleting the `gatus` document.
   5. Update the tests that reference Gatus:
      `tests/gitops/test_gitops_{approver_policy,cronjob_coverage,postgres_names}.py`,
      `libs/mtls-policy`, `platform/{mtls-pki,gatehouse,traefik}` and the app tests that
      `grep -rl gatus` lists. Update the docs as well:
      `docs/{bootstrap-plan.json,bootstrap-dependencies.md,network-dependency-graph.md}`.
   6. Archive the `zekihan/gatus` fork.

## Review log

**Owner decisions (2026-11-30)**, all as proposed:
1. **Telegram:** a separate bot for Argus, not a reused Gatus bot → *Security*.
2. **Log-derived checks:** they go to `vmalert-logs` on CT 116. A `logs` collection in Argus was
   rejected → *Not in Argus*.
3. **vmalert duplicates:** dropped once Argus pages natively. A delayed backstop was rejected
   because it doubles messages in long incidents → *Not in Argus*.
4. **Watchdog:** it is served on a new hostname, `argus.noqer.com/watchdog`, not under
   `gatus.noqer.com` → *Watching the watchers*.
5. **Silences:** the Git `mute` list is enough for the first cut; `POST /v1/silences` stays a
   later option → *Maintenance windows*.
6. **Upstreams:** a quiet `stale` result with weekly reminders was added → *Upstreams*,
   *Policies*.

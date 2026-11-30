<!--
Design for replacing Gatus with Argus. Paths without a repository prefix refer to the homelab GitOps
repository (zekihan/homelab). Inventory taken on 2026-11-30 from homelab main 05ce44d32 and the live
Gatus (v5.38.0 fork) in cluster-1. design.md stays the source of truth for everything it already
decides; this document extends it and names what it supersedes.
-->
# Argus replaces Gatus

Status: proposal, revised after review round 1. Owner decisions and review rounds are in the
review log.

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
| **Watched:** app, console and infrastructure health on the public path | ~60 HTTP checks: status code, JSON fields, latency < 5 s and served certificate > 14 days where configured; GET, HEAD, POST; redirects followed unless `ignore-redirect` | Argus `http` probes |
| Ingress paths | Gatehouse LAN VIP (plain HTTP 301), LAN via cluster DNS, LAN IPv6, Cloudflare tunnel (`Cf-Ray`), frp edge (TCP), frp, three frp gateways, frp HTTP redirect | Argus `http`/`tcp` probes, gates |
| Access control (negative checks) | mTLS allowed, canary identity, no certificate, unlisted path and method, LAN mTLS, mesh viewer and hub canaries, Gatehouse without or with an invalid session, sign-in redirect, bearer token valid and invalid, header stripping, client-address spoofing on three paths (20) | Argus `http` with client identities and OAuth2; the TLS refusal must be proven, not inferred |
| Machine probes | Authelia client-credentials bearer (`authelia.bearer.authz`) on 4 exact URLs | Argus OAuth2 client, same 4 URLs |
| TCP | frp edge, Syncthing 22000; Redis `PING` expecting `NOAUTH` | Argus `tcp` |
| TLS passthrough | mesh hub handshake and certificate | Argus `tls` |
| DNS | cluster DNS, Technitium 01 and 02 forwarding (either Cloudflare address), LAN A and AAAA answers (7) | Argus `dns` |
| SSH reachability | banners of TrueNAS, Home Assistant, bastion public (31500), Git public (31501) | Argus `ssh`, now with a pinned host key |
| Domain registration | RDAP expiry of `noqer.com`, hourly | Argus `domain`, plus registry status and nameservers |
| Kubernetes API | `/readyz` on the VIP and the three control planes, certificate > 30 days, unverified TLS | Argus `http` with the cluster CA and its own token |
| Log-derived signals | PostgreSQL PANIC and stuck WAL archiving, PGO operator OOM kills and restarts, approver-policy denials, three SSH login rules, journal freshness of 4 hosts, etcd WAL `slow fdatasync` of 3 members (14) | **vmalert** (*Not in Argus*) |
| Upstream repositories | 118 GitHub and 1 Codeberg `archived == false`, every 6 h, one request each; no check of last activity | Argus `upstreams` collection, batched, plus a quiet `stale` result |
| Relayed alerts | t3-mesh hub `/alerts/<name>` (3 machines × 4 kinds, plus `stale-config`) | Argus `http` |
| Argus verdicts | 67 relay checks; aggregates page, per-item checks are silent | gone: Argus notifies natively, per collection |
| **Engine:** schedule | per-check interval (1 min to 6 h), all checks at startup, global concurrency 3 | Argus scheduler with per-item offsets |
| Dependencies | `id`/`dependsOn` rendered as suites; gates `gatehouse`, `cluster-dns`, `lan`, `cloudflare`, `frps`, `frp`, `redis`, `authelia`, `victorialogs`, `argus` | Argus native gates (*Dependencies*) |
| Connectivity | `1.1.1.1:53` checked every 60 s; evaluation pauses while offline | built-in `internet` gate; probes keep running |
| Client defaults | public resolver 1.1.1.1 over TCP, cluster DNS opt-in, IPv4, 10 s timeout, `Cache-Control: no-cache`, `Connection: close` on mTLS, User-Agent `Gatus_cluster-1_… (Linux)` that GoAccess classifies as Uptime | Argus probe defaults; GoAccess learns the new agent |
| **Notified:** channel | Telegram, one bot and chat, `Source Cluster: cluster-1` | Argus Telegram notifier, its own bot |
| Policies | standard 5 failures / 3 successes; fast 2/1 (backups, CronJobs, PVC usage, t3-mesh); immediate 1/1 (upstreams); reminder every 24 h; resolved notifications | Argus duration-based policies (*Alerting*) |
| Grouping, silences, maintenance | none | batching, maintenance windows, a Git mute list |
| **Stored and measured** | PostgreSQL history (success, duration, status, certificate expiry); `/metrics` scraped into VictoriaMetrics (`gatus_results_*`, unused by any rule or dashboard) | 24 h in memory, long-term in VictoriaMetrics; no database |
| **Shown** | dashboard on `status.noqer.com` behind mTLS; SDash widget and service tile; homelab-watch and cluster-health-audit read endpoint and suite statuses through a port-forward | Argus status page, `/v1/summary`, per-consumer tokens |
| **Watched itself** | public `gatus.noqer.com/health` and the storage badge, polled by UptimeRobot monitor 804651271 (keyword `"message":"up"`, 5 min, email) | Argus `/watchdog` on its own listener, plus vmalert rules |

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
- **Notifications are at least once.** A page must never be lost to a restart, an Argo CD
  re-apply or a Kubernetes API outage; a rare duplicate is acceptable. Delivery state is kept
  apart from observed state (*Incidents and delivery*).
- **Typed probes, no condition language.** Each probe kind has fixed result dimensions, and its
  expectations are typed fields validated at load. A probe can't express "any connection failure
  is fine".
- **Dependencies suppress notifications, never evaluation.** Every check runs on its own schedule
  and keeps its history. A failing gate suppresses its dependents' notifications, and its own page
  counts what it suppressed.
- **No database.** Recent history (24 h per item) lives in memory. Long-term history is
  VictoriaMetrics, which already keeps 60 days. Only incident and delivery state persists, in a
  ConfigMap Argus creates and Argo CD never manages.
- **One Deployment.** A second Deployment of the same image for black-box probes (no RBAC, no SSH
  key) was considered and rejected: notifications, gates and the status page would need federation
  between the two. Instead, each new credential is scoped down:
  - the probe client identity is restricted to the exact methods and paths Argus probes on each
    host, as Home Assistant's rule for `gatus-cluster-1` already is;
  - the OAuth client gets only `authelia.bearer.authz`, and sends tokens only to four exact URLs;
  - the GitHub token reads only public metadata;
  - CT 116 is reached only through a read-only proxy, never through Alertmanager's or
    VictoriaMetrics' write APIs.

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

**Porting is generated, not hand-written.** A script in the homelab repo reads the *rendered*
Gatus configuration and emits the Argus probe groups plus a mapping file (Gatus key → Argus item).
Each Gatus condition becomes the matching expectation: status codes, body assertions, latency and
certificate thresholds only where Gatus has them (Epic Games, for example, has no latency limit),
and `redirects: none` exactly where Gatus sets `ignore-redirect`. A deliberate change is recorded in
the mapping file with its reason, and the parity stage checks the mapping is complete.

### Kinds

| Kind | Dimensions | Expectations |
|---|---|---|
| `http` | `resolve`, `connect`, `tls`, `certificate`, `auth`, `status`, `body`, `latency` | `status` (list), `body` assertions, `maxLatencyMs`, `certMinDays`, `tls: client_cert_required`, `redirects` |
| `tcp` | `resolve`, `connect`, `reply`, `latency` | optional `send` and `expectPrefix` (up to 4 KiB read) |
| `tls` | `resolve`, `connect`, `tls`, `certificate`, `latency` | `certMinDays` |
| `dns` | `connect`, `rcode`, `answer`, `latency` | `server`, `protocol` (`udp`, falling back to TCP on truncation, or `tcp`), `name`, `type` (`A`, `AAAA`), `answers` (`exact` or `allowed`) |
| `ssh` | `resolve`, `connect`, `host_key`, `latency` | the host key matches the reviewed `known_hosts` entry for `[host]:port` |
| `domain` | `connect`, `expiry`, `registry_status`, `nameservers` | `minDays`, expected nameserver set |

A dimension that doesn't apply (no TLS on plain HTTP, `resolve` with `connectTo`, no latency
expectation) is `n/a`.

**`http`.**
- Methods `GET`, `HEAD` and `POST` (optional fixed body).
- `redirects` is `follow` (the default, as in Gatus; at most 10 hops) or `none` (a 3xx is a status
  like any other). A probe that sends credentials (`auth` or an `identity`) never follows a
  redirect to another origin; that fails `status` as `redirect_off_origin`.
- `headers` are literal; secret values come only from `auth`.
- `identity` names a client certificate from `probes.identities` (`allowed`, `canary`) or `none`.
  Certificate files are re-read when they change, as the server certificate already is.
- `auth` is one of:
  - `oauth2: <client>`: client credentials from `probes.oauth2`, sent with `client_secret_basic`.
    The client lists the exact URLs it may send tokens to (the four machine-probe URLs), and a
    probe with another URL fails at load. The token is cached until 60 s before `expires_in` and
    dropped on any 401 from a target and whenever the secret file changes.
  - `bearerFile`;
  - `serviceAccount: true`, for the Kubernetes API probes only (*Kubernetes API servers*).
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

**Client-certificate refusal (`tls: client_cert_required`)** replaces `[CONNECTED] == false`. It
passes only on proof that the server demanded a certificate and refused the connection without one:
1. The server certificate and hostname verify as for any probe.
2. The server sends a CertificateRequest. Go's `GetClientCertificate` callback records it and
   returns no certificate.
3. The server then refuses: a TLS alert during the handshake (TLS 1.2), or `certificate_required`
   on the first read after the request is written (TLS 1.3, where the client's handshake completes
   first).

Anything else fails `tls` with a distinct reason: `no_certificate_request` (the listener doesn't ask
for a certificate), `not_refused` (the request was served), `handshake_failed` (any other TLS
failure, including an invalid server certificate or protocol mismatch). A DNS or TCP failure fails
`connect`. Go delivers incoming alerts as a `*net.OpError` with op `remote error` and an unexported
alert type, so classification matches that op and the alert's text; fixtures for each TLS version
and outcome pin it and break on a Go upgrade that changes it. Each refusal probe also names a
`control`: the allowed-identity probe on the same URL, which it depends on. A broken listener
therefore pages once, as the control.

**`dns`** shares one DNS message codec with the DoH check, extended from A/IN to AAAA and to TCP
fallback on truncation. A response must match the server it was sent to, the ID, and the question
name, type and class. `answers.exact` requires exactly that record set; `answers.allowed` requires
at least one record and every record in the set (the forwarding checks accept either Cloudflare
address, as Gatus does). The values list the addresses received. The LAN IPv6 check sets
`ipFamily: 6` explicitly.

**`ssh`** performs the version exchange and key exchange and verifies the host key against the
reviewed `known_hosts` entry for `[host]:port`. The host-key callback returns a dedicated sentinel
error after a successful match, so the client stops before user authentication and sends no
credentials; a test asserts no authentication request is ever written. The four probe authorities
(TrueNAS and Home Assistant on 22, `[bastion.noqer.com]:31500`, `[git.noqer.com]:31501`) are added
to the generator (`scripts/ops/known_hosts.py`), which today selects only the hosts check's
addresses. A rendered-config test asserts the LAN bastion key can't satisfy the public probe.

**`domain`** queries RDAP at a configured registry base (`https://rdap.verisign.com/com/v1/`), so
there is no bootstrap lookup, hourly by default.
- The returned `ldhName` must equal the requested domain, case-insensitively.
- `expiry`: the `expiration` event is at least `minDays` (14) away. A missing or unparseable
  expiration fails as `missing`.
- `registry_status`: none of the RDAP values `client hold`, `server hold`, `redemption period`,
  `pending delete` or `inactive` is present. RDAP uses these spellings, not EPP's `clientHold`.
- `nameservers`: exactly the expected set, compared in lower case without trailing dots. This one
  is new.

### Kubernetes API servers

Four `http` probes to `/readyz` on the VIP and each control plane, with body `ok` and
`certMinDays: 30`. With `auth: {serviceAccount: true}`:
- the projected service-account CA is the only trust root (no system roots);
- the target must appear in `probes.serviceAccountTargets`, which binds the exact `https` origin,
  the dial address (no `connectTo`), the verified SAN and the path `/readyz`;
- the projected token is re-read for every request, so rotation needs no restart.

The token carries Argus's collector grants, which is why it is bound this tightly. This retires
`gatus-kube-api-health`, its legacy token and the unverified TLS. Acceptance confirms the VIP
192.168.2.80 is a SAN of the serving certificate on all four targets.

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
  if either answers. A probe depends on it only when its path does: when it resolves through the
  public resolvers, or targets a public IP literal. A LAN IP literal or `resolver: cluster` never
  depends on it.
- `apiserver`: the existing process result. Every Kubernetes collection depends on it, so an API,
  token or RBAC-wide failure pages once, as the `argus` gate does today.
- A collection whose `collection` dimension fails (stale sample, API error, 403) gates its own
  items.

## Dependencies

- Any item can be a gate (`gate: <id>`); `dependsOn` lists gate ids. Unknown ids and cycles fail at
  load.
- A dependent's notification is suppressed while any gate on its path, transitively, is unhealthy,
  stale or not yet sampled.
- A dependent's failing window starts at its first failing sample *completed after* every gate
  became healthy; a failure observed while a gate was down never counts. So it fires only after
  failing for its full window with every gate healthy throughout. That closes the flapping-gate
  leak Gatus documents as best effort.
- The gate's own page says how many dependents are failing and suppressed.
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

### Alert unit

Each collection declares an `alertUnit`:
- **`collection`** (all existing Argus collections, matching what Gatus pages today, and `routes`):
  one incident
  per collection, failing while the aggregate is unhealthy, whichever items fail. A pgBackRest
  repository recovering just as another fails keeps one incident going, as Gatus's aggregate did.
  The message names the failing items and dimensions.
- **`item`** (probe groups and `upstreams`): one incident per item.

A singleton collection (DoH, Longhorn system backup, PKI) is one item, and all its dimensions count.
A failing `collection` dimension suppresses item incidents in that collection (their data is stale
anyway).

### Incidents and delivery

An incident tracks three things independently:
- **Observed state:** `pending` (failing, window running), `firing`, `resolving` (passing, resolve
  window running), then closed.
- **Suppression:** gate, maintenance and mute flags, each with its start time.
- **Delivery:** the severity already delivered (`none`, `quiet`, `page`), and when.

Windows advance only on completed samples, never on the 10 s evaluation tick, and `minFailures`
counts distinct samples. A stale item fails closed with reason `stale`, as every check does.

Notifications follow from those three:

| Event | Sent when |
|---|---|
| Firing | the incident fires while not suppressed, or is still firing when its suppression ends |
| Escalation | a delivered incident gains a failing dimension with a louder `notify` (a quiet `stale` repository becomes `archived`) |
| Reminder | `reminderSeconds` after the last delivery, while firing and not suppressed |
| Resolved | a *delivered* incident closes. This is sent even while suppressed, so a page that went out always gets its resolution. An incident that was never delivered closes silently. |

**Outbox.** Every notification is an outbox entry with an id.
- The entry is persisted before sending when the Kubernetes API is available.
- When the write fails, which is exactly when the `apiserver` incident must page, the notifier
  sends from memory anyway and reports `alert_state: unpersisted`.
- An entry is removed once Telegram acknowledges it.
- A crash between the send and the persisted acknowledgement re-sends after restart. Messages
  carry the incident's start time, so a duplicate is recognisable.
- The outbox is bounded (200 entries, 64 KiB). On overflow, pending reminders collapse first, then
  firing and resolved entries collapse into one counted summary line; nothing is dropped silently.

**Persistence.** Incidents and the outbox live in the ConfigMap `argus-alerts`, under the key
`alerts.json`.
- Argus creates it itself, so it is never in the chart's manifests, and Argo CD neither tracks,
  re-applies nor prunes it. design.md's compare-then-apply race can roll back a ledger that
  re-observation rebuilds, but it could not rebuild a Telegram acknowledgement.
- RBAC: `create` on ConfigMaps in the `argus` namespace (create can't be restricted by name), and
  `get`/`update` on that one name.
- Writes: `{version, incidents, outbox}`, conditional PUT, read-back on conflict, strict load. The
  in-memory state stays authoritative while the process runs; the document matters across
  restarts.
- Only open incidents are stored, at roughly 120 bytes each. A cluster-wide outage of all ~850
  items is about 100 KiB, so the cap is 200 KiB, like the ledger's. A document over the cap isn't
  written, and `/v1/checks` reports `alert_state: oversized`.
- The writer writes only on transitions and deliveries, at most once per evaluation tick.
- Load and write health are tracked separately for the ledger and for alert state, so success on
  one never clears a failure on the other.

**Restart.**
- Windows resume from their stored start only if the process was down for less than two
  intervals of the item; otherwise they restart from the first new sample.
- A stored `firing` incident that passes needs its full resolve window again; one passing sample
  isn't enough.
- A delivered incident whose item was removed from config resolves as `removed`.
- No incident fires for an item before that item's first sample in the new process.

**Promotion from shadow.** When `mode` changes from `shadow` to `on`, the incidents already firing
are announced in one message ("alerting enabled, N incidents firing") and marked delivered. From
then on they follow the normal rules.

### Policies

```json
"policies": {
  "standard": {"afterSeconds": 1200, "resolveAfterSeconds": 600, "reminderSeconds": 86400, "notify": "page"},
  "backups":  {"afterSeconds": 1800, "resolveAfterSeconds": 0, "reminderSeconds": 86400, "notify": "page",
               "dimensions": {"robustness": {"afterSeconds": 300}}},
  "upstream": {"afterSeconds": 0, "minFailures": 1, "resolveAfterSeconds": 0, "reminderSeconds": 86400, "notify": "page",
               "dimensions": {"stale": {"notify": "quiet", "reminderSeconds": 604800}}}
}
```

- The chart ships every policy named in the parity table below; these three show the shape.
- An incident fires once its subject has failed every sample for `afterSeconds` and at least
  `minFailures` samples (default 2). A single blip never pages unless `minFailures` is 1.
- It resolves once it has passed every sample for `resolveAfterSeconds`.
- `notify` is one of:
  - `page`: a normal Telegram message;
  - `quiet`: a message sent with `disable_notification`;
  - `none`: the status page only.
- `dimensions` overrides `afterSeconds`, `notify` and `reminderSeconds` for named dimensions. The
  incident fires at the earliest window among its failing dimensions, notifies at the loudest
  level, and reminds at that dimension's interval.
  - The upstream policy makes `stale` quiet with weekly reminders, while `archived`, `found` and
    `renamed` page daily.
  - The backups policy keeps Longhorn `robustness` (faulted, degraded) at 5 minutes, the delay
    of the vmalert rules it replaces, while backup age keeps 30 minutes.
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
  node loss is one message, not twenty. Each collection lists at most 10 items plus a count, and a
  message is split after escaping so no part exceeds Telegram's 4,096 characters. Each part is
  acknowledged on its own.
- **Message shape:**

  ```
  FIRING 2 · RESOLVED 1 · cluster-1
  ingress/cloudflare: status: unexpected_status(502), since 12:03 (6m), 14 dependents suppressed
  pgbackrest: freshness: immich/repo2, paperless-ngx/repo2, since 11:52 (34m)
  resolved: hosts after 41m
  https://status.noqer.com/
  ```

- **Delivery.**
  - A `429` waits the returned `retry_after`; other failures back off exponentially.
  - `400` chat not found and `403` (the bot was blocked or removed) are reported as
    `notify: chat_rejected`.
  - An incident that fired and resolved while its messages were still undelivered collapses into
    one line, for example `internet: down 12:03–12:41 (38m)`. That typically happens in a WAN
    outage, which also cuts Telegram.
- **Hygiene.** Telegram puts the bot token in the request URL, so `*url.Error` text must never be
  logged; delivery errors map to fixed codes (`notify: timeout`, `notify: http_401`).
- **Notifier health** comes from real delivery: the age of the oldest undelivered outbox entry and
  the last `sendMessage` outcome. Every 5 min the notifier also calls `getChat` for the configured
  chat. That checks the token and the bot's access to the chat without sending anything. (`getMe`
  would succeed even after the bot was removed from the chat.) The notifier reports `notifier` and
  `notifier_chat` in `/v1/checks`, `argus_notifier_healthy` and
  `argus_notifier_oldest_undelivered_seconds` on `/metrics`, and drives `/watchdog`.

### Maintenance windows and mutes

```json
"maintenance": [{"name": "sunday-outage", "weekdays": ["sun"], "start": "03:25", "minutes": 25}]
```

- Times are in UTC.
- An optional `scope` lists groups and collections; the default is everything.
- Inside a window, nothing fires and no reminder is sent; resolutions of incidents delivered
  before the window still go out.
- An incident that recovers before the window ends is never notified.
- One still failing at the end starts its window at the first sample after the end.

Ad-hoc silences are not in the first cut. A `mute` list in values (item glob, `until` timestamp,
reason) covers planned work through Git, with the same rules as a maintenance window. An expired
entry is ignored with a log line rather than failing the load, so config stays backward
compatible. An authenticated `POST /v1/silences` with its own admin token is a later option.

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
  - `argus_item_samples_total{collection,item,healthy}`, a counter per completed sample, which
    the parity stage compares against Gatus's `gatus_results_total`;
  - `argus_dimension_healthy{collection,item,dimension}` (about 5,000 series, against 180,000
    active today);
  - `argus_probe_duration_seconds{collection,item}`;
  - `argus_certificate_not_after_timestamp_seconds{collection,item}`;
  - `argus_domain_expiry_timestamp_seconds{domain}`;
  - `argus_incident_state{collection,item,state}`;
  - `argus_notifier_healthy`, `argus_notifier_oldest_undelivered_seconds`.

  Item names are configured names or object names, already allowlisted.
- **Incident log.** Every incident transition and every notification (sent, or would be sent in
  shadow) is logged as one structured line with fixed fields: incident id, transition, item,
  reason codes. Fluent Bit already ships pod logs to VictoriaLogs, which keeps 60 days, so the
  shadow audit and later incident reviews are LogsQL queries that survive restarts.
- **Grafana.** A dashboard `apps/grafana/files/dashboards/argus.json` shows availability per item
  over 7 and 30 days (`avg_over_time(argus_item_healthy[...])`), latency and certificate expiry.
  It replaces Gatus's history charts and, unlike them, survives Argus restarts.

## Status page, watchdog and API consumers

Argus gets two more listeners next to the API (8443, TLS, bearer) and metrics (9090), each behind
its own Service, so a misconfigured route can only ever reach what its Service exposes:

| Listener | Serves | Reached through |
|---|---|---|
| `ui` (:8080, Service `argus-ui`) | `/` and `/items/<collection>/<item>`, without a bearer token | `status.noqer.com`, the shared-client mTLS route; NetworkPolicy admits only Traefik and Gatehouse |
| `public` (:8081, Service `argus-public`) | `/watchdog` only; every other path is 404 | `argus.noqer.com`, public through Cloudflare |

- **The status page** is server-rendered (`html/template`), without JavaScript, refreshing every
  60 s:
  - open incidents, suppressions and active maintenance first;
  - then each group's items with verdict, failing dimensions with reasons, since when, a 24 h strip
    from the ring, and last latency.

  Its content follows the same hygiene rules as the API. `status.noqer.com` moves from the
  `gatus` namespace to `argus` in `platform/gatehouse/values.cluster-1.yaml`.
- **`/watchdog`** returns `200 {"status":"up"}` only when all of these hold:
  - the scheduler ticked within 60 s;
  - every item has a completed sample within 3 of its intervals. After start, an item gets a
    grace of 3 intervals before its first sample, so a slow probe doesn't fail the watchdog;
  - both state documents loaded and their last writes succeeded;
  - the notifier is healthy: no outbox entry older than 5 min, and `getChat` succeeds.

  Otherwise it returns `503 {"status":"down"}` with no detail, because the route is public. Every
  response carries `Cache-Control: no-store`. The owner adds an UptimeRobot keyword monitor on it
  (`"status":"up"`). Acceptance checks a warmed Cloudflare path going Down and recovering.
- **Programs use the authenticated API.**
  - `/v1/checks` stays, and keeps its useful 503 bodies.
  - `/v1/incidents` lists open incidents with their suppression and delivery state.
  - `/v1/history/<collection>/<item>` returns one item's ring.
  - `/v1/summary` returns one bounded document (about 150 KB) with one row per item, never per
    aggregate route. Each row has health, failing dimensions with reasons, since when, the last
    latency, uptime and sample coverage over the ring (`observedSeconds`, so a fresh restart reads
    as unknown rather than 100%), and the incident state. It always answers 200; health is in the
    body.
- **Per-consumer tokens.** `accessControl.tokens` is a list of `{name, file}`. The request metrics
  gain a `consumer` label, and each token can be revoked alone. The existing single
  `existingSecret` stays valid as the token `default`.
- **SDash.** `internal/gatusinfo` becomes an Argus adapter that reads `/v1/summary` in one request,
  as it reads Gatus today. It uses its own token and trusts the selfsigned CA bundle, and it covers
  every item, including the 114 checks the widget can't see today. The Gatus service tile
  (`apps/sdash/values.yaml`, `healthUrl`) and SDash's egress policy move to Argus too.
- **homelab-watch and cluster-health-audit** (zekihan/skills) port-forward `svc/argus` instead of
  `svc/gatus`, read `/v1/summary` and `/v1/incidents` with the `operator` token, and treat an item
  that is healthy now but has failures in its ring as a flap.

## Watching the watchers

**Read-only access to CT 116.** A vmauth listener on CT 116 (vmauth ships in vmutils, which the
`installs` role already pins) forwards exactly these GET paths:
- VictoriaMetrics `/api/v1/query` and `/health`;
- VictoriaLogs `/health`;
- `/health` of both vmalert instances;
- Alertmanager `/-/healthy` and `/api/v2/alerts`.

Argus's egress to CT 116 is that one port, and the guest firewall admits the node addresses on it
alone. Argus can't create silences, write series or ingest logs.

| Failure | Detected by | Notified through |
|---|---|---|
| Argus pod gone or crash-looping | UptimeRobot on `/watchdog`; vmalert `absent(up{job="kubernetes-pods",namespace="argus",app="argus"})` and `up{…} == 0` for 5 min (labels checked against the rendered scrape config); `ContainerCrashLooping` | UptimeRobot email; Alertmanager Telegram |
| Argus running, notifier broken (revoked token, bot removed, Telegram unreachable) | `/watchdog` fails; vmalert `ArgusNotifierFailing` on `argus_notifier_healthy == 0` or `argus_notifier_oldest_undelivered_seconds > 600` for 10 min | both |
| Argus running, scheduler or a single probe stuck | `/watchdog` fails on a missed tick or any item past 3 intervals | UptimeRobot |
| A service on CT 116 down | Argus probe group `pipeline`, through vmauth: VictoriaMetrics, VictoriaLogs and both vmalert `/health`, Alertmanager `/-/healthy` | Argus Telegram |
| Either vmalert not evaluating, or not reaching Alertmanager | A `pipeline` probe reads Alertmanager's alerts. New always-firing rules `Watchdog` (vmalert) and `WatchdogLogs` (vmalert-logs, a vlogs expression that always returns a row), routed to a null receiver, must both be `active` with `updatedAt` within 5 min. | Argus Telegram |
| Alertmanager failing to deliver to Telegram | A `pipeline` probe on the VictoriaMetrics query API: `(increase(alertmanager_notifications_failed_total{integration="telegram"}[15m]) > 0) or absent(alertmanager_notifications_total{integration="telegram"})` must return no series, so missing telemetry fails too | Argus Telegram |
| vmalert-logs gone or failing | its own scrape job on the CT 116 vmagent; `TargetDown` and `VmalertRuleEvaluationFailing` cover it by job; `WatchdogLogs` above | Alertmanager; Argus |
| Cluster down, or the whole site offline | UptimeRobot; vmalert as well while CT 116 still runs | UptimeRobot email |

## Configuration

New top-level sections `probes` and `alerting`, plus `routes` and `upstreams` under `checks`. Every
field is optional with a safe default, and every new check ships disabled, so an edge image still
accepts the latest released chart's config. Two release checks cover this:
- **Edge against the released chart.** The existing `scripts/check_released_chart.sh` starts the
  edge binary against the unchanged latest released chart's config.
- **Candidate chart with everything enabled.** The candidate chart is rendered with every new
  feature on: config, group files, mounts, the new Services, the `argus-alerts` RBAC. Then
  `-check-config` runs in the container against the rendered mounts.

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
                            "scopes": ["authelia.bearer.authz"],
                            "allowedURLs": ["https://auth.noqer.com/machine-probes/pdf-health",
                                            "https://auth.noqer.com/machine-probes/jellyfin-health",
                                            "https://auth.noqer.com/machine-probes/whoami-health",
                                            "https://auth.noqer.com/machine-probes/whoami-api"]}},
    "serviceAccountTargets": ["https://192.168.2.80:6443/readyz", "https://192.168.2.30:6443/readyz",
                              "https://192.168.2.31:6443/readyz", "https://192.168.2.32:6443/readyz"],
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
{"name": "access", "defaults": {"alert": "standard", "dependsOn": ["frp"]},
 "items": [
  {"name": "mtls-allowed-identity", "kind": "http", "url": "https://whoami-mtls-cluster-1.noqer.com/",
   "identity": "allowed", "expect": {"status": [200], "certMinDays": 14, "maxLatencyMs": 5000}},
  {"name": "mtls-without-certificate", "kind": "http", "url": "https://whoami-mtls-cluster-1.noqer.com/",
   "identity": "none", "control": "mtls-allowed-identity", "expect": {"tls": "client_cert_required"}},
  {"name": "frp-client-address", "kind": "http", "url": "https://whoami-frp-cluster-1.noqer.com/api",
   "headers": {"X-Forwarded-For": "203.0.113.7", "X-Real-Ip": "203.0.113.7"},
   "expect": {"status": [200], "certMinDays": 14, "maxLatencyMs": 5000,
              "body": [{"path": "headers.X-Real-Ip[0]", "notEquals": "203.0.113.7"},
                       {"path": "headers.Cf-Ray", "exists": false}]}}
 ]}
```

- **`alerting.mode`** is `off` (default), `shadow` or `on`. In `shadow`, Argus runs the real
  policies, incidents and outbox and logs every message it would send, but sends nothing. Shadow
  uses the same policies as `on`, so promotion changes delivery only.
- **`groupFiles`** keep the property of today's layout: one file per group, generated into
  `platform/argus/probes/` and rendered to JSON in a ConfigMap by the homelab wrapper chart, so
  machine lists and catalogs can still expand into items. Each file is validated as strictly as
  the main config, and `-check-config` loads them all.

## Security

- **Secrets** are added to `selfhosted/argus/cluster-1`, which only `argus` reads (it already
  holds the SSH key):
  - Telegram bot token and chat ID;
  - the GitHub token;
  - the OAuth client ID and secret.
- **A separate Telegram bot for Argus**, sending to the same chat. The sender is obvious, and one
  bot can be revoked without silencing the other. Creating the bot is an owner action, done before
  cutover. Alertmanager keeps the existing bot, but its role reads that token from the `gatus`
  SOPS document, so its credentials move to a document of their own before the `gatus` one is
  deleted.
- **mTLS identities.**
  - A new automation identity `argus-cluster-1` is added where client identities are enforced:
    `libs/mtls-policy` (Traefik), with `constraints` (methods and exact paths) on every route it
    probes, and the Gatehouse host identity lists (`platform/gatehouse/values.cluster-1.yaml`,
    today the `gatus-and-admin-devices` anchor), only on hosts Argus probes.
  - `whoami-mtls` keeps an unconstrained rule, so the unlisted-path and unlisted-method checks
    still exercise route matching (404) rather than authorization (403).
  - The `canary-unauthorized` delivery is added to the `argus` namespace (`platform/mtls-pki`
    clients).
  - Gatus's identity, its canary delivery and its list entries stay until Gatus is retired, so
    rollback needs no identity change.
- **OAuth.** A new Authelia client `argus` (client credentials, `authelia.bearer.authz`,
  `client_secret_basic`, audience the four machine-probe URLs). Its subject `oauth2:client:argus`
  is added to the access-control rule for those four paths (`apps/authelia/values.yaml`), next to
  `gatus-monitor`, which is removed at retirement.
- **Internal trust.** The SOPS `/readyz` probe and other internal HTTPS targets use the
  `postgres-ca` trust-manager bundle as `caFile`, mounted into Argus as it is into Gatus today. Argus doesn't set
  `SSL_CERT_DIR` globally.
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
  - the SOPS API pods on 8080, Redis HAProxy 6379, t3-mesh hub 9090, FlareSolverr (192.168.2.82
    and pods) 8191, Syncthing (192.168.2.83 and pods) 22000;
  - the vmauth port on CT 116 (192.168.2.75) and nothing else there;
  - TrueNAS (.60) and Home Assistant (.64) on 22.
- **Ingress.** `argus-ui` admits Traefik and Gatehouse, `argus-public` admits Traefik and
  Gatehouse for the public host, the API admits SDash, and metrics admit vmagent.
- **Policies elsewhere.** Every NetworkPolicy that admits the `gatus` namespace also admits `argus`
  until retirement: external-secrets-sops, redis, t3-mesh, flaresolverr, syncthing, jellyfin,
  stirling-pdf, whoami, dmarc and gatehouse values.
- **RBAC adds** get/list on `httproutes.gateway.networking.k8s.io` (only when `routes` is enabled)
  and the `argus-alerts` rules above.

## Not in Argus

### Log-derived checks: a second vmalert on CT 116

`vmalert-logs` runs on CT 116 with:
- `-datasource.url=http://127.0.0.1:9428` and `-rule.defaultRuleType=vlogs`;
- the same Alertmanager;
- `-remoteWrite.url` and `-remoteRead.url` to VictoriaMetrics, so `for` timers survive restarts;
- its own scrape job on the CT 116 vmagent.

One vmalert has one datasource, so VictoriaLogs needs its own instance. Rules live in
`ansible/roles/vmalert/files/rules-logs/`, with group interval 1 min.

Each rule keeps its Gatus LogsQL query with the query's own `_time` window. vmalert keeps an
explicit time filter instead of applying the group interval, so the per-WAL and 24-hour logic
stays in the query. Gatus's five-failure threshold becomes an explicit `for`:

| Gatus check | Rule expression (from the Gatus query) | `for` | Why |
|---|---|---|---|
| PostgreSQL server log errors | the query unchanged (30 min window, PANIC, or one WAL file failing for ≥ 20 min) with `filter hits:>0` | 0 | the query already encodes persistence; a PANIC pages within a minute and clears 30 min after the last one |
| PostgreSQL operator OOM kills, operator restarts | unchanged, `filter hits:>0` | 0 | one event is the signal |
| cert-manager approver-policy denials | unchanged, `filter hits:>0` | 0 | one denial leaves a certificate unissued |
| SSH login with an unknown key, bastion non-jump login, jump login with a non-device key | unchanged, `filter hits:>0` | 0 | security events page at once |
| journal freshness (4 hosts) | `_time:15m _HOSTNAME:=<host> \| stats count() fresh \| filter fresh:=0` | 20 min | keeps Gatus's 15 + 20 minutes of silence before paging |
| etcd WAL fsync (3 members) | `_time:24h _HOSTNAME:=<member> SYSLOG_IDENTIFIER:=k3s \| stats count() if ("slow fdatasync") slow, count() if (_time:15m) fresh \| filter slow:>=20 or fresh:=0` | 20 min | both original conditions per member, as Gatus's 5 × 5 min |

- A `stats` query with no matching logs must return one row with a zero count. The freshness and
  etcd rules depend on that, and it is verified against `/select/logsql/stats_query` before
  relying on it; if it isn't true, those rules alert on the missing row instead.
- The SSH fingerprint allowlist and its Ansible-derived test move with the rules.
- Fixtures run each expression against a disposable VictoriaLogs loaded with test logs, as a
  manual integration test like the Gatus watchdog one. They cover one PANIC, a transient versus a
  stuck WAL archive, the 19/20 fsync boundary, a silent host, and a query error.
- `WatchdogLogs` proves the vmalert-logs → Alertmanager path live.
- Each Gatus LogsQL check is removed only after its rule is deployed and that path is shown
  working.

### One owner per signal

Once Argus pages natively, vmalert drops a rule only when Argus covers the same failure, scope and
inventory with no longer delay, shown by a red fixture:
- **Drop at cutover:** `CertificateExpiringSoon` and `CertificateExpired`, `PgBackRestBackupStale`,
  `PveBackupStale`, `ArgoAppOutOfSync` and `ArgoAppUnhealthy`, `LonghornVolumeDegraded` and
  `LonghornVolumeFaulted`.
  - The Longhorn volume rules are covered by `robustness` at 5 minutes.
  - For Argo CD, Argus's 15-minute and 7-day windows are the intended behaviour (design.md
    round 2.10), so a manual app OutOfSync for between 6 hours and 7 days stops paging on purpose.
- **Keep until Argus covers them:**
  - `LonghornBackupFailed` sees each backup object in `Error`, while Argus sees only the volume's
    last successful backup, so a failed backup after a recent success stays green. It is dropped
    once a `last_backup` dimension reads `backups.longhorn.io`.
  - `PvcFillingUp` reads kubelet stats for every StorageClass, while Argus selects `longhorn`. It
    is dropped once Argus's `storageClasses` covers the same claims.

vmalert keeps trend and resource rules: fill rates, host disk, temperature, throttling, crash
loops, OOMs, evictions, CronJob retries, UPS, and the platform and Gatehouse groups.

### Workloads

The `workloads` check (design.md, deferred to v2) is dropped. vmalert already covers crash loops,
OOMs, evictions and CronJob retries from kube-state-metrics.

## Repo changes (zekihan/argus)

```
internal/probe            kinds http, tcp, tls, dns, ssh, domain; identities, OAuth2 token cache, resolvers, scheduler offsets
internal/checks/probes    probe groups as collections; built-in internet gate; groupFiles loading
internal/checks/upstreams GitHub GraphQL batch, Forgejo REST, catalog file, staleness
internal/checks/routes    HTTPRoute hostname coverage
internal/alert            alert units, dependency graph, incidents, policies, maintenance, mute, outbox, persistence (argus-alerts)
internal/notify/telegram  batching, splitting, retries, collapse, getChat health
internal/history          per-item ring
internal/ui               ui and public listeners: status page, item page, /watchdog
internal/server           /v1/summary, /v1/incidents, /v1/history, per-consumer tokens
internal/dnsmsg           DNS message codec shared by doh and probe/dns, with AAAA and TCP fallback
charts/argus              argus-ui and argus-public Services; argus-alerts RBAC; mounts for identities, OAuth, Telegram, GitHub, CA bundle; probe ConfigMap; HTTPRoute RBAC; egress values
```

Tests:
- one fixture server per probe kind, covering every reason code;
- TLS refusal under TLS 1.2 and 1.3: a refusal after a CertificateRequest, no request, an accepted
  request, an invalid server certificate, a protocol mismatch, TCP refused;
- SSH: no authentication request is ever sent, and `[host]:port` pins select the right key;
- HTTP redirects with and without credentials, and DNS exact and allowed sets, AAAA, truncation;
- the incident engine with a fake clock:
  - windows and `minFailures` counted on samples, collection units with rotating item failures;
  - gates flapping mid-window, and a stale failure at gate recovery;
  - maintenance boundaries, and a restart inside maintenance;
  - restarts after short and long gaps, and resolve windows across a restart;
  - escalation, removed items, promotion from shadow;
- the outbox:
  - a crash before the send, after the send and before the acknowledgement;
  - a Kubernetes API outage during an `apiserver` incident;
  - overflow, a split message with partial acknowledgement, a `429` with `retry_after`, and a
    valid bot with a rejected chat;
- `argus-alerts` through the fake API server, with the ledger's cases;
- upstream fixtures:
  - archived, missing and renamed repositories;
  - stale by commit and by release;
  - a catalog override;
  - no activity and future dates;
  - per-dimension `notify`;
- hygiene fixtures for every new external body;
- both release compatibility checks (*Configuration*).

## Rollout (separate pushes; each step waits for its change to reconcile before the next)

1. **Engine release.** Incidents, the outbox, dependencies, maintenance, history, the summary and
   incident APIs, the `ui` and `public` listeners, `/watchdog` and per-consumer tokens. Homelab
   sets `mode: shadow` with the real policies for the existing collections.
2. **Probe release.** The probe kinds and the `upstreams` and `routes` collections, all disabled by
   default.
3. **Homelab wiring, still in shadow with real policies:**
   - generate the probe groups and the mapping file from the rendered Gatus config;
   - add the Argus identities, OAuth subject, CA mount and network grants *alongside* Gatus's;
   - set up the vmauth read proxy on CT 116;
   - add the Grafana dashboard.
4. **Telegram (owner).** Create the Argus bot, add it to the chat, and store its token and chat ID
   in `selfhosted/argus/cluster-1`. The `notifier_chat` check must be green.
5. **Watchers before any cutover.**
   - Publish `argus.noqer.com/watchdog`; the owner adds a second UptimeRobot monitor for Argus and
     keeps the Gatus one until retirement.
   - Install the vmalert rules: Argus absent and down, `ArgusNotifierFailing`, `Watchdog` and its
     null receiver; then vmalert-logs with its scrape job and `WatchdogLogs`.
   - Prove each path in bounded windows:
     - Scale Argus to zero: UptimeRobot and vmalert both fire, then resolve.
     - Point Argus at an invalid chat ID for 10 minutes: `/watchdog` and `ArgusNotifierFailing`
       both fire.
     - Stop vmalert-logs: the `pipeline` probe fires.
6. **Parity, at least 7 days in shadow.**
   - **Execution counts.** Compare execution counters, not gauges: `gatus_results_total` and
     `gatus_suite_results_total` against `argus_item_samples_total`, in 5-minute buckets per
     mapped pair. Report every unmapped, unsampled or one-sided pair; the mapping must be
     complete.
   - **Suites.** A Gatus suite fails when a gate step or its subject fails. Compare that with the
     Argus gates and subject, and compare subject results on their own only for windows where all
     gates passed.
   - **Aggregates.** Gatus aggregates map to Argus collection incidents one to one; per-item
     Gatus checks map to items.
   - **Notifications.** The week's shadow notifications, read from the incident log in
     VictoriaLogs, are compared on a timeline with the Telegram pages Gatus sent: the same
     incidents, page and resolve times within the policy, no earlier page missing, fewer
     duplicates.
   - **Deliberate failures.** At least one per probe kind, in bounded windows: scale whoami to
     zero, point a test DNS record at a wrong address, present an unknown SSH host key.
   - **Long thresholds.** Those a week can't cross, such as the weekly PBS groups at 698,400 s,
     are proven by fixtures.
   - **Log rules.** In parallel: vmalert-logs rules with their fixtures; each Gatus LogsQL check is
     removed once its rule is live.
7. **Cutover.** Set Argus to `mode: on`. The promotion message lists incidents already firing.
   Then fail one ordinary migrated probe deliberately (a `standard` or `ingress` one) and receive
   both its firing and its resolved message. Only then, in the next push, set every Gatus alert to
   `[]`. A short window of duplicate pages is preferred to a gap.
8. **Rollback week (at least 7 days).** Gatus keeps running with its identities, OAuth subject,
   network grants and UptimeRobot monitor.
   - Rollback is: revert the Gatus silencing commit and confirm Gatus pages again, then set Argus
     to `mode: shadow`. Paging is never off in between.
9. **Consumers.**
   - SDash adapter release, its values, service tile and egress;
   - the two skills;
   - GoAccess's agent list (`apps/goaccess/values.yaml`, `tests/browsers.expected`);
   - `status.noqer.com` moved to the Argus UI in the Gatehouse values.
10. **vmalert duplicates.** Remove the covered rules listed above, each with its fixture.
11. **Retire Gatus**, following `docs/application-retirement.md`, one approved step at a time:
    1. Set `autoSync: false` for Gatus and confirm the Application has no automated sync policy.
    2. Remove the membership and confirm the ApplicationSet retained the Application, then delete
       it with `argocd app delete --cascade=false`. Generated Applications carry
       `resources-finalizer.argocd.argoproj.io`, so a plain delete would cascade.
    3. In separately approved steps, delete the live workload objects and, as its own destructive
       step, the PostgresCluster. Database backups and the `noqer-postgres-gatus` bucket follow the
       owner's retention decision.
    4. Remove `gatus` from Argus's inventories in the same push as the *live* deletion, not when
       the Git change lands, because `Prune=false` keeps the objects running. That covers the
       pgBackRest and Postgres inventories and the three `gatus` certificates in
       `checks.pki.expectedCertificates`. Otherwise Argus pages `inventory: missing`.
    5. Remove Gatus's grants: the `gatus-cluster-1` identity from `libs/mtls-policy` and the
       Gatehouse lists, its mtls-pki deliveries, `gatus-monitor` from the Authelia rule and
       client, the `kube-api-health` objects, and the `gatus` peers from the NetworkPolicies.
    6. Remove the `gatus.noqer.com` Technitium record (`terraform/technitium/dns.tf`, a Terraform
       apply) and its Gatehouse host entry. The owner deletes the Gatus UptimeRobot monitor.
    7. Move the Alertmanager bot token and chat ID to their own SOPS document and re-point the
       `alertmanager` role (a Semaphore run) before deleting the `gatus` document.
    8. Update the tests that reference Gatus:
       `tests/gitops/test_gitops_{approver_policy,cronjob_coverage,postgres_names}.py`,
       `libs/mtls-policy`, `platform/{mtls-pki,gatehouse,traefik}` and the app tests that
       `grep -rl gatus` lists. Update the docs as well:
       `docs/{bootstrap-plan.json,bootstrap-dependencies.md,network-dependency-graph.md}`.
    9. Archive the `zekihan/gatus` fork.

## Review log

**Owner decisions (2026-11-30)**, all as proposed:
1. **Telegram:** a separate bot for Argus, not a reused Gatus bot → *Security*.
2. **Log-derived checks:** they go to `vmalert-logs` on CT 116. A `logs` collection in Argus was
   rejected → *Not in Argus*.
3. **vmalert duplicates:** dropped once Argus pages natively. A delayed backstop was rejected
   because it doubles messages in long incidents → *One owner per signal*. Refined in round 1:
   rules Argus doesn't fully cover stay until it does.
4. **Watchdog:** it is served on a new hostname, `argus.noqer.com/watchdog`, not under
   `gatus.noqer.com` → *Status page, watchdog and API consumers*.
5. **Silences:** the Git `mute` list is enough for the first cut; `POST /v1/silences` stays a
   later option → *Maintenance windows and mutes*.
6. **Upstreams:** a quiet `stale` result with weekly reminders was added → *Upstreams*,
   *Policies*.

**Round 1 (GPT-6.2 Sol 4/10, GPT-6.2 Astra 5/10)**, all accepted. The two reviews were
independent and overlapped on most points:
1. Rollout couldn't page: `notify: none` everywhere, the bot created after the test page, and the
   watchers installed after Gatus went silent → shadow uses real policies, the bot (step 4) and
   the watchers (step 5) come before cutover, and cutover needs a received firing and resolved
   message.
2. A restart or an Argo re-apply could lose a page, and ConfigMap writes during an API outage could
   block the `apiserver` page → incidents with separate delivery state, an at-least-once outbox,
   send-before-persist when writes fail, and `argus-alerts` created by Argus outside Argo.
3. Restart, gates and maintenance mixed up observed and delivered state; one passing sample
   resolved a stored incident; no escalation from quiet to page → three independent incident
   fields, a notification table, resolve windows across restart, escalation.
4. Windows counted ticks, not samples; gaps and stale failures at gate recovery counted → windows
   on completed samples, restart gaps bounded, dependents count only samples after gate recovery.
5. Per-item incidents could miss rotating failures that Gatus's aggregates paged, and singleton
   collections had no alert path → `alertUnit: collection` for the existing collections, and all
   dimensions of singletons count.
6. Some vmalert rules aren't covered by Argus (`LonghornBackupFailed` per backup object,
   `PvcFillingUp` across StorageClasses, faulted volumes at 5 rather than 30 minutes) → a removal
   rule with fixtures, two rules kept, `robustness` at 5 minutes.
7. `absent(up{job=~".*argus.*"})` matched nothing (the job is `kubernetes-pods`); vmalert-logs had
   no heartbeat; an empty failed-delivery query passed with missing telemetry; direct CT 116 access
   exposed Alertmanager's silence API → exact labels, `WatchdogLogs` and a scrape job, `absent()`
   in the delivery query, a vmauth read-only proxy.
8. `getMe` stays green after the bot loses the chat; batches could exceed 4,096 characters; `429`
   delays were ignored → health from real sends and `getChat`, message splitting, `retry_after`.
9. The watchdog checked collections, not items, had no startup rule, and shared a listener with
   the unauthenticated UI → per-item freshness with a startup grace, state-load health, a separate
   `public` listener and Service, `no-store`.
10. `handshake_failure` or `bad_certificate` alone doesn't prove a missing-certificate refusal →
    an observed CertificateRequest, a verified server, a refusal on handshake or first read, a
    paired control probe, fixtures pinned to Go's alert handling.
11. Gatus follows redirects by default and sets latency limits per check; DNS forwarding accepts
    either address; the internet gate would inhibit LAN IP checks → generated per-probe
    expectations with a mapping file, `redirects`, `answers.allowed`, a gate derived from the
    path, explicit `ipFamily: 6`.
12. Identity and trust gaps: Authelia's rule names `gatus-monitor`; Gatehouse keeps its own
    identity lists; the SOPS probe needs port 8080, an ingress grant and the internal CA; the
    service-account token needs tighter binding → each added, with the token re-read per request
    and the projected CA as the only root.
13. The log-rule migration had no per-rule semantics → a 14-row mapping keeping each query's window,
    explicit `for`, remote read and write, a zero-row check, fixtures.
14. Parity compared gauges that hide repeats and missing series, compared suites against items
    directly, and kept no week-long notification record → counters, suites as gates plus subject,
    a completeness report, the incident log in VictoriaLogs, fixtures for weekly thresholds.
15. Retirement skipped the runbook (auto-sync, non-cascading delete), the three expected Gatus
    certificates, live-versus-Git inventory timing, the Technitium record, and a rollback order →
    step 11 rewritten, rollback week defined.
16. RDAP status values use spaces (`client hold`), not EPP spellings → RDAP values, `ldhName` check,
    normalised nameservers, a missing expiry fails.
17. SSH pins: the generator only selects the hosts check's addresses, and the client must stop
    before authentication → generator extended to `[host]:port`, a sentinel callback.
18. SDash would double-count `/v1/checks` routes or need one history call per item; its service
    tile and egress were missed → `/v1/summary` with coverage, and the tile and egress moved.
19. The edge-compatibility check can't exercise a candidate chart's new files, mounts, Services and
    RBAC → a second check renders the candidate chart with everything enabled.

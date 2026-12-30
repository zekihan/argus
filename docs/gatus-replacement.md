<!--
Design for replacing Gatus with Argus. Paths without a repository prefix refer to the homelab GitOps
repository (zekihan/homelab). Inventory taken on 2026-11-30 from homelab main 05ce44d32 and the live
Gatus (v5.38.0 fork) in cluster-1. design.md stays the source of truth for everything it decides
and this document doesn't supersede; its review log names each supersession.
-->
# Argus replaces Gatus

Status: accepted (owner decisions of 2026-12-01), revised after each review round in the review
log. Not yet implemented.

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
  `dependsOn` as a suite that re-runs its gates first (`templates/configmap.tpl`). It is best
  effort: a flapping gate still lets dependents count failures, `always-run` pairs results with the
  wrong steps, and suite steps ignore `default-alert`. The suites API takes about 31 s, so Gatus
  runs a fork, `docker.io/zekihan/gatus:v5.38.0-suites-perf` (OPS-417, TwiN/gatus#1909).
- **Argus is evaluated twice.** Argus computes a verdict, then Gatus re-applies thresholds and
  gates, and every Argus dimension must be repeated as a Gatus condition.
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
- **Slow pages.** Most checks run every 5 minutes and need 5 failures, so an application outage
  pages after about 20 minutes.

**Goal:** Argus becomes the in-cluster monitor end to end. It probes, decides, notifies and shows,
it is itself watched from two independent places, and Gatus and its database are retired. Every
rule in design.md still applies unless this document supersedes it: strict and backward-compatible
config, fixed reason codes, fail-closed checks, response and log hygiene, a single writer for
state, and edge images on a released chart.

## What Gatus does today, and where each part goes

| Function | Today (Gatus) | Goes to |
|---|---|---|
| **Watched:** app, console and infrastructure health on the public path | ~60 HTTP checks: status code, JSON fields, latency < 5 s and served certificate > 14 days where configured; GET, HEAD, POST; redirects followed unless `ignore-redirect` | Argus `http` probes |
| Ingress paths | Gatehouse LAN VIP (plain HTTP 301), LAN via cluster DNS, LAN IPv6, Cloudflare tunnel (`Cf-Ray`), frp edge (TCP), frp, three frp gateways, frp HTTP redirect | Argus `http`/`tcp` probes, gates |
| Access control (negative checks) | mTLS allowed, canary identity, no certificate, unlisted path and method, LAN mTLS, mesh viewer and hub canaries, Gatehouse without or with an invalid session, sign-in redirect, bearer token valid and invalid, header stripping, client-address spoofing on three paths (20: 16 negative checks and 4 positive controls) | Argus `http` with client identities and OAuth2; the TLS refusal must be proven, not inferred |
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
| Client defaults | public resolver 1.1.1.1 over TCP, cluster DNS opt-in, dual-stack dialing (Gatus's `network: ip4` applies only to ICMP checks), 10 s timeout, `Cache-Control: no-cache`, `Connection: close` on mTLS, User-Agent `Gatus_cluster-1_… (Linux)` that GoAccess classifies as Uptime | Argus probe defaults; GoAccess learns the new agent |
| **Notified:** channel | Telegram, one bot and chat, `Source Cluster: cluster-1` | Argus Telegram notifier, its own bot |
| Policies | standard 5 failures / 3 successes; fast 2/1 (backups, CronJobs, PVC usage, t3-mesh); immediate 1/1 (upstreams); reminder every 24 h; resolved notifications | retuned Argus policies (*Alerting*) |
| Grouping, silences, maintenance | none | batching, quiet updates, maintenance windows, a Git mute list |
| **Stored and measured** | PostgreSQL history (success, duration, status, certificate expiry); `/metrics` scraped into VictoriaMetrics (`gatus_results_*`, unused by any rule or dashboard) | 7 days in SQLite on a Longhorn volume, long-term in VictoriaMetrics |
| **Shown** | dashboard on `status.noqer.com` behind mTLS; SDash widget and service tile; homelab-watch and cluster-health-audit read endpoint and suite statuses through a port-forward | Argus status page, `/v1/summary`, per-consumer tokens |
| **Watched itself** | public `gatus.noqer.com/health` and the storage badge, polled by UptimeRobot monitor 804651271 (keyword `"message":"up"`, 5 min, email) | Argus `/watchdog` on its own listener, a self-test, vmalert rules |

## Decisions

- **Split by where the data lives.** Argus pages on everything it observes directly: the Kubernetes
  API, SSH, PBS and network probes. Paging therefore keeps working while CT 116 (VictoriaMetrics,
  VictoriaLogs, vmalert, Alertmanager on one container) is down. vmalert pages on everything
  computed from data stored on CT 116, metrics and logs; those checks can't run without CT 116
  anyway. Gatus's 14 LogsQL checks therefore move to vmalert, not to Argus.
- **Telegram only, sent by Argus itself through its own bot.** Not through Alertmanager, which is a
  single instance next to the data on CT 116. Argus and the vmalert/Alertmanager pipeline watch
  each other instead (*Watching the watchers*). A broken Telegram path is detected and reported,
  but alerts wait for it; there is no second channel.
- **Two milestones.** Milestone 1 makes Argus page for its own collections and retires Gatus's
  paging relays. Milestone 2 adds the black-box probes and upstreams, moves the consumers and
  retires Gatus (*Rollout*).
- **Notifications are at least once.** A page must never be lost to a restart or a Kubernetes API
  outage; a rare duplicate is acceptable. Delivery state is kept apart from observed state
  (*Incidents and delivery*).
- **State lives in SQLite on a Longhorn volume.** One store holds 7 days of check history, the
  notification log, open incidents, the outbox of unsent messages and the pgBackRest ledger. It
  supersedes design.md's ConfigMap state and its Argo CD ignore rule.
  - It uses `modernc.org/sqlite`, a pure-Go SQLite, so the build keeps `CGO_ENABLED=0` and the
    scratch image. This is an exception to the stdlib-only convention.
  - The volume is not backed up. Losing it costs history and the notification log. The ledger is
    rebuilt from the pgBackRest Jobs Kubernetes still retains, and a repository whose last
    successful Job was already deleted reads red until its next backup, at most about a day.
  - The pod can't start until the volume attaches, and not at all during a Longhorn outage. The
    two watchers (UptimeRobot and vmalert) report Argus down in those cases, and vmalert's own
    Longhorn rules still page.
  - After a node loss, the default 5-minute `tolerationSeconds` plus Longhorn's force delete
    (`delete-both-statefulset-and-deployment-pod`) plus the attach would leave Argus down for
    over 5 minutes, and restarted windows would add the `cluster` policy's 10 minutes. The Argus
    pod therefore tolerates `not-ready` and `unreachable` for only 30 seconds.
- **One Deployment, on nightly edge images.** The common owned-app release pattern stays. A
  built-in self-test that cycles through firing and resolution guards against a build that runs
  but never fails anything, and a weekly test message proves delivery (*Watching the watchers*).
- **Typed probes, no condition language.** Each probe kind has fixed result dimensions, and its
  expectations are typed fields validated at load. A probe can't express "any connection failure
  is fine".
- **Dependencies suppress notifications, never evaluation.** Every check runs on its own schedule
  and keeps its history. A failing gate suppresses its dependents' notifications, and its own page
  counts what it suppressed.
- **Least privilege for the new credentials.** A second Deployment for black-box probes was
  rejected: notifications, gates and the status page would need federation. Instead:
  - the Argus client identity is restricted to the exact methods and paths it probes on each host;
  - the OAuth client gets only `authelia.bearer.authz`, and sends tokens only to four exact URLs,
    never across a redirect;
  - the GitHub token reads only public metadata;
  - CT 116 is reached only through a proxy that exposes VictoriaMetrics' query API and nothing
    else, never Alertmanager or any write API.

  Argus already has public TCP 443 egress for DoH, so the egress gain is ports, not reach.
- **Timings are retuned in the migration**, not kept at Gatus parity: user-facing outages page in
  3–5 minutes instead of 20 (*Policies*).

## Probes

### Common fields

| Field | Meaning |
|---|---|
| `name` | unique in its group; the item is `<group>/<name>`, routed at `/v1/probes/<group>/<name>`; each group is a collection with the usual aggregate |
| `kind` | `http`, `tcp`, `tls`, `dns`, `ssh` or `domain` |
| `intervalSeconds`, `timeoutSeconds` | default 60 and 10 |
| `resolver` | `public` (default: the configured public servers over TCP, 1.1.1.1 and 1.0.0.1), `cluster` or `system` |
| `ipFamily` | `any` (default: dual-stack, as Gatus dials today), `4` or `6` |
| `connectTo` | an IP to dial instead of resolving; SNI and `Host` stay the URL's host |
| `gate` | makes this item a gate with that id |
| `dependsOn` | gate ids (*Dependencies*) |
| `control` | for a refusal probe, the name of its allowed-identity probe; creates a dependency edge on that item |
| `alert` | a policy name (*Policies*) |

Groups carry `defaults` that items override; lists replace, they don't merge. Unknown fields are
rejected.

Every probe opens new connections (no keep-alive), so each sample measures DNS, TCP and TLS on the
current path; this replaces the `Connection: close` header Gatus needed for mTLS.

The public resolver starts A and AAAA lookups in parallel for dual-stack probes. Each lookup
tries the next configured resolver after 500 ms without an answer, or immediately after a
retryable error, with at most two concurrent attempts per record type. The first validated
answer, including a definitive negative response, cancels its other attempts.

**Scheduling.** Probes start at a deterministic per-item offset within their interval, so a
restart or a nightly edge rollout doesn't fire all of them at once.
- They run from a bounded, coalescing queue: an item is never queued twice, and a late item runs
  once rather than catching up.
- `maxConcurrentProbes` (default 16) workers serve the queue. Two more are reserved for gates and
  the self-test, so a blackholed path that fills the pool with 10 s timeouts can't delay a gate's
  sample.
- Dependents behind a failing gate keep their normal interval. With 16 workers, the roughly 70
  public probes all timing out at 10 s finish in about 45 s, inside the one-minute interval, and
  the coalescing queue absorbs the rest. Slowing suppressed dependents was considered and cut: it
  would have reached into staleness, the watchdog, rollups and promotion.
- A test runs the generated inventory with every public path timing out. It measures the
  end-to-end paging delay of an independent LAN probe, including its first sample and batching,
  against its policy. If it fails, the pool size is revisited, not the sampling rule.

**Porting is generated, not hand-written.** A one-off script in the homelab repo reads the
*rendered* Gatus configuration, frozen before milestone 1 removes anything (*Rollout*, step 5), and
emits the Argus probe groups plus a mapping file (Gatus key → Argus item). The groups are then
maintained by hand.
- Each Gatus condition becomes the matching expectation: status codes, body assertions, and
  latency and certificate thresholds only where Gatus has them (Epic Games, for example, has no
  latency limit).
- `redirects: none` is set exactly where Gatus sets `ignore-redirect`.
- Intervals and policies come from the retuned table, not from Gatus.
- A deliberate change to an expectation is recorded in the mapping file with its reason, and the
  parity stage checks the mapping is complete.
- Every Gatus check must be classified: ported, moved to vmalert, or replaced. The script fails on
  an unclassified one. The replaced checks are:
  - the 67 Argus relays, replaced by native alerting;
  - `Watchdog / Gatus storage`, replaced by `/watchdog`;
  - `Gatus public health`, replaced by a `service` probe of `https://argus.noqer.com/watchdog`
    through Cloudflare;
  - `Gatus dashboard`, replaced by a probe of `https://status.noqer.com/` with the allowed
    identity, which exercises the Argus UI route;
  - `VictoriaLogs` (`http://192.168.2.75:9428/health`), replaced by the `pipeline` probe on
    `up{job="victorialogs"}`. Argus doesn't open port 9428.

### Kinds

| Kind | Dimensions | Expectations |
|---|---|---|
| `http` | `resolve`, `connect`, `tls`, `certificate`, `auth`, `status`, `body`, `latency` | `status` (list), `body` assertions, `maxLatencyMs`, `certMinDays`, `keyExchange`, `certificateKey`, `tls: client_cert_required`, `redirects` |
| `tcp` | `resolve`, `connect`, `reply`, `latency` | optional `send` and either `expectPrefix` or `expectContains` (up to 4 KiB read) |
| `tls` | `resolve`, `connect`, `tls`, `certificate`, `latency` | `certMinDays`, `keyExchange`, `certificateKey` |
| `dns` | `connect`, `rcode`, `answer`, `latency` | `server`, `protocol` (`udp`, falling back to TCP on truncation, or `tcp`), `name`, `type` (`A`, `AAAA`), `answers` (`exact` or `allowed`) |
| `ssh` | `resolve`, `connect`, `host_key`, `latency` | the host key matches the reviewed `known_hosts` entry (bare `host` on 22, `[host]:port` otherwise) |
| `domain` | `connect`, `expiry`, `registry_status`, `nameservers` | `minDays`, expected nameserver set |

A dimension that doesn't apply (no TLS on plain HTTP, `resolve` with `connectTo`, no latency
expectation) is `n/a`.

Two optional expectations hold an HTTPS or TLS handshake to the post-quantum migration
profile. `keyExchange: hybrid` requires a hybrid ML-KEM group (`X25519MLKEM768`,
`SecP256r1MLKEM768` or `SecP384r1MLKEM1024`) and otherwise reports `tls` as
`classical_key_exchange`. `certificateKey: interim` requires a leaf key of P-384, P-521, RSA of
at least 4096 bits or ML-DSA and otherwise reports `certificate` as `weak_key`; an expiry
failure takes precedence. Both apply to the probed origin only, not to a hop it redirects to,
and neither combines with `tls: client_cert_required`, which never completes a handshake.

HTTP, TCP, TLS and SSH probes report numeric phase durations under `values.timings` on the item
route and under `timings` on each history sample. The keys are `resolveMs`, `connectMs`, `tlsMs`
and `responseMs`, with only attempted phases included. HTTP adds each phase across redirects
and includes any body read for assertions in the response time. TCP measures its optional
exchange and SSH measures the version and key exchange as response time. A reset or EOF during
an ordinary TLS handshake reports `reset`.

A TCP probe can use `expectContains` to match a case-sensitive substring anywhere in the first
4 KiB of the reply. The Redis probe sends `PING\r\n` and sets `expectContains: NOAUTH` to
preserve the frozen Gatus assertion `pat(*NOAUTH*)`.

**`http`.**
- Methods `GET`, `HEAD` and `POST` (optional fixed body).
- `redirects` is `follow` (the default, as in Gatus; at most 10 hops) or `none` (a 3xx is a status
  like any other).
  - A probe with `auth` never follows a redirect, and setting `redirects: follow` on one fails at
    load; OAuth token requests don't follow redirects either. A token is bound to an exact URL, and
    a same-origin hop would still leave it.
  - A probe with a client `identity` follows only same-origin redirects. The server enforces the
    identity's path constraints on every hop, so the port script records each probe's followed
    chain in the mapping file, and the constraints include every hop's path. (`qbittorrent/`,
    `goaccess/` and `rustfs/console/` are likely to redirect.) A redirect to another origin fails
    `status` as `redirect_off_origin`.
- `headers` values are literal, stored in Git and must never contain real credentials. A probe
  can send a literal `Cookie` alongside `auth`. Literal `Authorization` is allowed only without
  `auth`. `Host`, `Content-Length`, `Transfer-Encoding` and `Proxy-Authorization` are reserved.
- `identity` names a client certificate from `probes.identities` (`allowed`, `canary`) or `none`.
  Certificate files are re-read when they change, as the server certificate already is.
- `auth` is one of:
  - `oauth2: <client>`: client credentials from `probes.oauth2`, sent with `client_secret_basic`.
    The client lists the exact URLs it may send tokens to (the four machine-probe URLs), and a
    probe with another URL fails at load. The token is cached until 60 s before `expires_in` and
    dropped on any 401 from a target and whenever the secret file changes.
  - `serviceAccount: true`, for the Kubernetes API probes only (*Kubernetes API servers*).
- TLS verifies against the system roots plus an optional `caFile`, with an optional `serverName`.
  There is no option to skip verification.
- `body` assertions compare JSON values with their types (`true` is not `"true"`):
  `{"path": "data.pong", "equals": true}`, `{"path": "headers.X-Real-Ip[0]", "notEquals":
  "203.0.113.7"}`, `{"path": "status", "oneOf": ["OK", "ok"]}`, `{"path": "headers.Cf-Ray",
  "exists": false}`, `{"path": "[0].updatedAt", "maxAgeSeconds": 300}` (an RFC 3339 time that is
  neither older nor more than 60 s in the future, allowing for clock skew). `{"text": "ok"}`
  compares the whole trimmed body. A missing path fails every assertion except `exists: false`.
- A body that isn't JSON fails `body` as `invalid_json`, unless the probe sets `nonJSON: allow`.
  With that set, a non-JSON body satisfies only `exists: false` assertions. The two Gatehouse
  session checks set it: they expect `401` with either a plain-text body or JSON without
  `hostname`, as Gatus's `has()` accepts today.
- A probe that asserts absence on a served response also asserts the response's shape. The bearer
  header-stripping check requires whoami's JSON (`{"path": "hostname", "exists": true}`) before
  checking that four headers are absent, so an HTML fallback can't pass it.
- The body is read up to 1 MiB, compared and discarded; it is never stored, logged or echoed.
  Reasons name the path, not the value: `body: mismatch(status)`, `body: missing(headers.Cf-Ray)`,
  `body: invalid_json`, `body: too_large`.

**Client-certificate refusal (`tls: client_cert_required`)** replaces `[CONNECTED] == false`. It
passes only on proof that the server demanded a certificate and refused the connection without one:
1. The server certificate and hostname verify as for any probe.
2. The server sends a CertificateRequest. Go's `GetClientCertificate` callback records it and
   returns an empty `&tls.Certificate{}` (not `nil`, which is an error).
3. The server then refuses with a TLS alert: during the handshake under TLS 1.2, or
   `certificate_required` right after it under TLS 1.3, where the client's handshake completes
   first.

The probe works at the socket level, not through `http.Transport`, whose error mapping can surface
a write error instead of the refusal. It uses a raw `tls.Conn` with no session cache:
1. `Handshake`.
2. **Read before writing**, with a 2 s deadline. Under TLS 1.3 the refusal alert arrives here,
   before any request bytes exist, so the server can't reset the connection over unread data and
   destroy the alert.
3. Only if that read times out (the server is waiting for a request) write the request and read
   the response.

Classification:
- An attributable refusal alert passes. That is `handshake_failure` or `bad_certificate` under
  TLS 1.2, and `certificate_required` under TLS 1.3. Gatehouse's Go server sends
  `handshake_failure` and `certificate_required` respectively.
- A served response fails as `not_refused`.
- A bare EOF or reset with no alert is `inconclusive` and fails closed. A listener with optional
  client authentication that accepts the empty certificate and then closes must not pass.

Anything else fails `tls` with a distinct reason: `no_certificate_request` (the listener doesn't ask
for a certificate), `not_refused` (the request was served), `inconclusive` (closed without an
alert), `handshake_failed` (any other TLS
failure, including an invalid server certificate or protocol mismatch). A DNS or TCP failure fails
`connect`. Go delivers incoming alerts as a `*net.OpError` with op `remote error` and an unexported
alert type, so classification matches that op and the alert's text; fixtures for each TLS version
and outcome pin it and break on a Go upgrade that changes it. Each refusal probe also names a
`control`: the name of the allowed-identity probe on the same path, which becomes a dependency
edge on that item. A broken listener therefore pages once, as the control.
- The pair must match on URL, resolver and `connectTo`, which load-time validation checks.
- There are two pairs today, on the same URL: the public one behind `frp`, and the LAN one behind
  `lan` with the cluster resolver.
- Pairing on the URL alone would attach the LAN refusal to the public control.

**`dns`** shares one DNS message codec with the DoH check, extended from A/IN to AAAA and to TCP
fallback on truncation. A response must match the server it was sent to, the ID, and the question
name, type and class. `answers.exact` requires exactly that record set; `answers.allowed` requires
at least one record and every record in the set (the forwarding checks accept either Cloudflare
address, as Gatus does). The values list the addresses received. The two AAAA checks query the
Technitium servers over their IPv4 addresses, so they set `ipFamily: 4`; only the record type is
IPv6.

**IPv6 path.** Pods are dual-stack, and Gatus's `network: ip4` applies only to ICMP checks, so Gatus
already dials IPv6 where a name has an AAAA record; its `LAN IPv6` check passes live. Argus keeps
that with the `any` default. The HTTP `LAN IPv6` ingress probe (`whoami-v6-cluster-1`, which
Technitium answers with an AAAA record only) sets `ipFamily: 6` explicitly, so it can never fall
back to IPv4.

**`ssh`** performs the version exchange and key exchange and verifies the host key against the
reviewed `known_hosts` entry for the authority: a bare `host` on port 22, `[host]:port` otherwise.
The host-key callback returns a dedicated sentinel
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
- the target must appear in `probes.serviceAccountTargets`, a list of `{origin, dial, san, path}`
  entries binding the exact `https` origin, the dial address, the SAN the certificate must verify
  for, and the path `/readyz`. A plain URL list can't express a SAN that differs from the dial
  host;
- the projected token is re-read for every request, so rotation needs no restart.

The token carries Argus's collector grants, which is why it is bound this tightly. This retires
`gatus-kube-api-health`, its legacy token and the unverified TLS. Acceptance confirms the VIP
192.168.2.80 is a SAN of the serving certificate on all four targets.

### Upstreams (collection)

`upstreams` reads the source catalog. `apps/gatus/upstream-catalog.yaml` moves into the Argus
values as `checks.upstreams.catalog`, which the chart renders to JSON in its config ConfigMap; Argus
parses no YAML. `scripts/ci/upstream_sources.py` and `tests/gitops/test_gitops_upstream_sources.py`,
which read the catalog, move with it.
- **GitHub** repositories are read in batches of up to 25 per GraphQL query: `isArchived`, `nameWithOwner`,
  the default branch's head commit date (`defaultBranchRef.target.committedDate`) and
  `latestRelease.publishedAt`. None of these fields is a connection, so a query still costs one
  rate-limit point, or five requests per pass for 118 repositories.
- **Codeberg** uses Forgejo REST: the repository's `archived` field, its default branch's commit
  `timestamp`, and the newest release. That is three requests for the one repository.
- Dimensions:
  - `archived`;
  - `found`;
  - `renamed`: the canonical name differs from the catalog key; fix the catalog.
  - `source`: whether this pass could read the repository, with the reason if it could not. The
    other dimensions keep their last known result meanwhile (`n/a` if there is none since start).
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
- GraphQL reports a missing repository as an `errors[]` entry of type `NOT_FOUND` whose `path` is
  that repository's alias, with its data `null`. That is `found: missing` for the one item. Any
  other error on a repository's alias fails `source` for that item. An error without an alias, and
  any 401, 403, 429 or 5xx, fails `source` for the batch.
- Entries marked `private: true` are never queried; the public-metadata token would get
  `NOT_FOUND` for them.
- The collection runs every 6 h by default. Its HTTP requests have a separate 30 s timeout and
  the whole pass has a 180 s timeout. The request timeout must be shorter than the collection
  timeout, which must be shorter than the interval.
- After a failed pass Argus retries in 10 minutes, doubling the delay up to the normal interval
  on consecutive failures. A successful pass resets the delay. The next poll also waits until
  any known GitHub rate-limit block expires. A pass that misses some repositories is retried on
  the same schedule.
- One unavailable source, GitHub batch or repository never blocks the others. Only a pass that
  read nothing fails `collection`, and logs the source as `github` or `forgejo`. The rest of a
  forge's repositories are skipped once the forge times out, is unreachable or rate-limits.
- Requests send `userAgent` (default `Argus`). Codeberg answers 403 to Go's default and asks for
  contact details.
- Exemptions keep `private: true`, a comment and an owner, as the catalog contract in
  `tests/gitops/test_image_digest_contract.py` requires.
- The fine-grained public-metadata token moves from the `gatus` SOPS document to Argus's. It
  expires 2027-11-11; rotate by 2027-10-28.

### Route coverage (homelab CI test)

Coverage is checked when a change is proposed, not at runtime: a new test in `tests/gitops`
renders every chart and fails when an HTTPRoute hostname is neither the URL host of an `http` or
`tls` probe (or of the DoH check) nor listed in `platform/argus/probe-coverage-exemptions.yaml`
with a reason. Argus needs no HTTPRoute RBAC for it. Of today's 11 uncovered hostnames:

| Hostname | Disposition |
|---|---|
| `git.noqer.com` | probe: Forgejo web UI (only its SSH port was checked) |
| `youaud.noqer.com` | probe: apex alias of `youaud-cluster-1` |
| `sops-cluster-1.noqer.com` | probe: public SOPS API route |
| `gatehouse-ready-cluster-1.noqer.com` | exempt: a pod-local route on port 8447 with no DNS record (`dnsGroup: none`), which the kubelet's readiness probe already exercises on every Gatehouse pod |
| `whoami.noqer.com`, `whoami-open.noqer.com` | exempt: test aliases; the `whoami-*-cluster-1` hosts are probed |
| `auth-admin-cluster-1`, `auth-user-cluster-1` | exempt: Gatehouse authentication hosts, covered by the sign-in probe |
| `victorialogs.noqer.com` | exempt: mTLS UI; VictoriaLogs health is covered by the `pipeline` probe on `up{job="victorialogs"}` |
| `victorialogs-upload`, `victoriametrics-upload` | exempt: POST-only OCI upload routes; vmagent remote-write alerts cover them |

`dns.noqer.com` is covered by the DoH check.

### Built-in gates

- `internet`: TCP connects to two configured resolvers (1.1.1.1:53, 9.9.9.9:53) every 60 s; healthy
  if either answers. A probe depends on it only when its path does: when it resolves through the
  public resolvers, or dials a public IP literal regardless of resolver setting. LAN IP literals
  and names resolved through cluster DNS have no internet dependency. The gate pages with the
  `ingress` policy.
- `apiserver`: the existing process result. Every Kubernetes collection depends on it, so an API,
  token or RBAC-wide failure pages once, as the `argus` gate does today. It pages with the `fast`
  policy.
- A collection whose `collection` dimension fails (stale sample, API error, 403) gates its own
  items.

## Dependencies

- Any item can be a gate (`gate: <id>`); `dependsOn` lists gate ids. Unknown ids and cycles fail at
  load.
- A gate's state is its last completed sample. A dependent's notification is suppressed while any
  gate on its path, transitively, is unhealthy, stale or not yet sampled.
- Each time a gate turns healthy, it starts a new *healthy generation*. A dependent's sample
  counts toward its window only if the attempt both started and completed within one healthy
  generation of every gate on its path; a failure observed while a gate was down, or straddling
  its recovery, never counts. So a dependent fires only after failing for its full window with
  every gate healthy throughout. That closes the flapping-gate leak Gatus documents as best
  effort.
- A gate that flaps must not silence everything behind it. Without two backstops, a gate failing
  one sample in three would keep resetting its dependents' windows, yet never fail long enough to
  page itself. The `apiserver` gate, which reflects the last API request, is the likeliest case
  under etcd slowness.
  - **Flapping gate:** a gate with at least three failing-to-healthy transitions in its last 10
    samples (two until 0.15.0, when two isolated slow samples paged 26 times in 23 days), and no open incident of its own, fires its incident at once with reason `flapping`.
    It resolves after 10 consecutive healthy samples. Counting transitions, not failures, keeps an
    ordinary outage that already paged from firing a second time. The `apiserver` gate gets real
    samples for this: the existing API probe (`ProbeEvery`) records one per probe interval.
  - **Dependent cap:** a dependent whose gate has recovered at least twice while the dependent
    kept failing, and which has failed every sample for three times its `afterSeconds` (counting
    all samples regardless of generations), fires anyway. Its message names the gate it was
    behind.
    - It applies only to a gate that keeps recovering. Behind a continuously down gate, the gate's
      own incident is the page, and a dead ingress never fans out into one page per app.
    - A capped incident bypasses gate suppression but still respects maintenance windows and
      mutes.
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

  DoH depends on `cloudflare`, so it moves to Argus paging in milestone 2 together with the
  `cloudflare` gate. Until then, Gatus keeps relaying it with its current gates. The
  `victorialogs` gate leaves with the log checks, and the `argus` gate becomes the built-in
  `apiserver`.

## Alerting

### Alert unit

Each collection declares an `alertUnit`:
- **`collection`** (all existing Argus collections, matching what Gatus pages today): one incident
  per collection, failing while the aggregate is unhealthy, whichever items fail. A pgBackRest
  repository recovering just as another fails keeps one incident going, as Gatus's aggregate did.
  The message names the failing items and dimensions.
  - Only alerting dimensions count toward the aggregate. A `notify: none` dimension (Longhorn
    `robustness`) shows on the status page but never holds an incident open.
  - An item that starts failing at the incident's delivered level sends a quiet update. One at a
    louder level escalates (*Incidents and delivery*).
  - Muted items (*Maintenance windows and mutes*) are left out of the aggregate.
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
counts distinct samples. Staleness is the one timed transition. When the tick finds an item whose
last completed sample is older than its maximum sample age, it records a synthetic failing sample
with reason `stale`, at most once per interval. The maximum sample age is each check's configured
`maxSampleAgeSeconds`, the value the runner already uses, and the watchdog uses the same value. A
probe's defaults to three intervals, as the existing checks' do (`pollIntervalSeconds` 60 with
`maxSampleAgeSeconds` 180). A stalled collector therefore still fails closed and advances its
window, as every check must.

Notifications follow from those three:

| Event | Sent when |
|---|---|
| Firing | the incident fires while not suppressed, or an undelivered incident is still firing when its suppression ends |
| Update (quiet) | a delivered collection incident gains a failing item |
| Escalation | a delivered incident gains a failing dimension with a louder `notify` (a quiet `stale` repository becomes `archived`) |
| Reminder | `reminderSeconds` after the last delivery, while firing and not suppressed |
| Resolved | a *delivered* incident closes. This is sent even while suppressed, so a page that went out always gets its resolution. An incident that was never delivered closes silently. |
| De-escalation | nothing at the delivered level still fails, but a quieter matured dimension does (a paged `archived` repository is fixed while another stays quietly `stale`). The page-level failures are reported resolved, and the delivered level drops. A later page-level failure fires as a new page. |

**Outbox.** Every notification is an outbox row in the SQLite store.
- A row holds the rendered text of each part and the incident ids each part carries, so any
  binary, including N-1, can send a row another version wrote.
- An incident transition and its outbox row are written in one transaction, before sending.
- A message may be split into parts. Each part records which incidents it carries. An incident's
  delivery state changes only when the part that carries it is acknowledged, in the same
  transaction as that acknowledgement.
- A crash between the send and the acknowledgement re-sends after restart. Messages carry the
  incident's start time, so a duplicate is recognisable.
- If the store can't write (disk full, I/O error), the notifier still sends from memory and
  reports `store: unpersisted`. That fallback is best effort: a restart during a write failure
  can lose what wasn't persisted. The store is local, so a Kubernetes API outage never blocks the
  `apiserver` page.
- The outbox is bounded (200 unacknowledged rows). On overflow, pending reminders and updates
  collapse first, then firing and resolved rows collapse into one counted summary line; nothing is
  dropped silently. The summary carries the collapsed incidents' ids, and they become delivered
  when it is acknowledged.
- A part dropped after a permanent `400` marks its incidents *delivered with error*. They aren't
  re-enqueued, and the status page shows them.

**Restart.**
- Incident windows and the checks' own "persistent for" timers (the 7-day manual Argo CD window,
  the 2-hour cordon and version-skew windows, the 15-minute windows) are both stored.
  - They resume from their stored start if the process was down for at most 10 minutes or two
    intervals of the item, whichever is longer, and the item's state at its first new sample
    matches. Otherwise they restart from the first new sample.
  - This supersedes design.md's in-memory first-seen times. Argus restarted 11 times in 8 days,
    so an in-memory 7-day window would never elapse, and after `ArgoAppOutOfSync` is dropped a
    manual app could stay OutOfSync without ever paging.
- A stored `firing` incident that passes needs its full resolve window again; one passing sample
  isn't enough.
- A delivered incident whose item was removed from config resolves as `removed`.
- No incident fires for an item before that item's first sample in the new process.

**Shadow and promotion.**
- In `shadow`, a would-send message is recorded in `notifications` with outcome `shadow` and in
  the incident log. It never becomes an outbox row, so nothing from shadow can be replayed.
- Shadow keeps a *simulated* delivery state per incident: the severity and time of its last
  would-send message. Shadow's updates, reminders, escalations and resolutions follow that state
  exactly as real ones follow real delivery. So a subject that fires and recovers during the
  shadow day produces both would-send messages, as Gatus sent both. Simulated delivery never
  counts as real delivery.
- Each scope's mode is stored in `meta`. A mode change only arrives through a restart, so on start
  Argus compares the configured mode with the stored one. A fresh store simply starts in its
  configured mode: it has no firing incidents to announce, and incidents that mature later page
  through normal batching.
- When a scope's mode changes from `shadow` to `on`, Argus queues every stored firing incident's
  subject and gates at once, as gate recovery does. Promotion then waits for their fresh samples
  for at most 120 seconds, so a slow probe (a 1-hour `domain` check) can't hold it.
  - It then enqueues, in one transaction, a promotion message ("alerting enabled, N incidents
    firing") listing the incidents still firing and unsuppressed. An incident that recovered
    during the restart isn't listed, and one whose subject is still unsampled at the deadline is
    listed as `unknown`.
  - Each listed incident becomes delivered only when the part listing it is acknowledged. If the
    message is rejected, the incidents stay undelivered and fire normally on the next tick.
- A start that promotes any scope also sends one synthetic `argus/delivery-test` incident through
  the normal path, right after start and independent of the wait: it fires, then resolves one
  minute later. There is one per restart, however many scopes it promotes. Cutover uses it to
  prove real delivery without failing anything in production.

### Policies

- An incident fires once its subject has failed every sample for `afterSeconds` and at least
  `minFailures` samples (default 2). A single blip never pages unless `minFailures` is 1.
- It resolves once it has passed every sample for `resolveAfterSeconds`.
- `notify` is one of:
  - `page`: a normal Telegram message;
  - `quiet`: a message sent with `disable_notification`;
  - `none`: the status page only.
- `reminderSeconds` defaults to one day.
- `dimensions` overrides `afterSeconds`, `minFailures`, `notify` and `reminderSeconds` for named
  dimensions.
  - Each failing dimension matures on its own window.
  - The incident fires when its first dimension matures. It notifies at the loudest level among
    *matured* dimensions only, so a fresh page-level failure can't borrow a quiet dimension's
    window.
  - A dimension that matures later at a louder level escalates the incident. Reminders follow the
    loudest matured dimension's interval.
- Durations replace Gatus's counts because they keep their meaning when an interval changes.

**Retuned timings.** The migration retunes paging on purpose. User-facing paths page in 3–5
minutes instead of about 20. The known flappy backup checks keep their absorbing 30 minutes, since
they fail transiently after a VM move or rollout. Slow-moving certificate state pages after an
hour, since expiry is days away.

| Policy | Applies to | Interval | Page after | Resolve after | Today |
|---|---|---|---|---|---|
| `ingress` | ingress gates | 1 min | 3 min | 2 min | 4 / 2 min |
| `fast` | DNS, Kubernetes API, DoH | 1 min | 3 min | 2 min | 20 / 10 min |
| `service` | apps, media, admin, infrastructure HTTP; TCP, TLS and SSH reachability | 1 min | 5 min | 3 min | 20 / 10 min |
| `access` | access-control negative checks | 5 min | 10 min | 5 min | 20 / 10 min |
| `hosts` | hosts (SSH probe) | 5 min | 15 min | 10 min | 40 / 20 min |
| `cluster` | nodes, Postgres, External Secrets, Argo CD | collection | 10 min | 5 min | 20 / 10 min |
| `cluster`, `available` | a PostgresCluster with no ready instance or PgBouncer | collection | 3 min | 5 min | none |
| `certificates` | certificates, PKI | collection | 1 h | 10 min | 20 / 10 min |
| `backups` | pgBackRest, Longhorn volumes and system backup, PBS, TrueNAS tasks | collection | 30 min | first success | 30 min / first success |
| `backups`, `robustness` | Longhorn faulted or degraded volumes | collection | status page only (`notify: none`); vmalert pages for every volume | – | 30 min (vmalert 5–10 min) |
| `cronjobs` | CronJobs | collection | 5 min | first success | 5 min / first success |
| `quick` | PVC usage, t3-mesh relays | 1 min | 1 min | first success | 1 min / first success |
| `domain` | RDAP | 1 h | 1 h | first success | 4 / 2 h |
| `upstream` | upstream repositories | 6 h | first failure (`minFailures: 1`) | first success | first failure |
| `upstream`, `stale` | stale repositories | 6 h | first failure, quiet | first success | none |
| `upstream`, `source` | one repository, batch or forge cannot be read | 6 h, with failure backoff | 6 h of continuous failure, at least 2 failed passes | first success | none |
| `upstream`, `collection` | no repository can be read | 6 h, with failure backoff | 6 h of continuous failure, at least 2 failed passes | first success | none |
| `service` | `pipeline` (CT 116 services and alerting path) | 1 min | 5 min | 3 min | none |
| `ct` | Certificate Transparency issuances | 15 min | first failure (`minFailures: 1`) | first success | none |
| `ct`, `collection` | Cert Spotter unreachable or erroring | 15 min | 1 h of continuous failure, at least 2 failed passes | first success | none |

"Collection" means the Argus collection's existing interval. Reminders are daily, except weekly
for `stale`.

```json
"policies": {
  "service":  {"afterSeconds": 300, "resolveAfterSeconds": 180, "notify": "page"},
  "backups":  {"afterSeconds": 1800, "resolveAfterSeconds": 0, "notify": "page",
               "dimensions": {"robustness": {"notify": "none"}}},
  "upstream": {"afterSeconds": 0, "minFailures": 1, "resolveAfterSeconds": 0, "notify": "page",
               "dimensions": {"stale": {"notify": "quiet", "reminderSeconds": 604800},
                              "source": {"minFailures": 2, "afterSeconds": 21600},
                              "collection": {"minFailures": 2, "afterSeconds": 21600}}}
}
```

### Notifications

- **Telegram**, configured with `botTokenFile` and `chatIDFile`. HTML parse mode with every field
  escaped. The text uses only item names, dimension names and reason codes.
- **Status link.** Messages end with `statusURL` when it is set. It is set only once
  `status.noqer.com` serves the Argus UI (milestone 1, before cutover), so a message never links to
  a Gatus dashboard that no longer shows the incident.
- **Batching.** Transitions are collected for `groupWaitSeconds` (30) and sent as one message. A
  node loss is one message, not twenty. Each collection lists at most 10 items plus a count, and a
  message is split after escaping so no part exceeds Telegram's 4,096 characters. Each part is
  acknowledged on its own.
- **Message shape:**

  ```
  FIRING 2 · RESOLVED 1 · cluster-1
  ingress/cloudflare: status: unexpected_status(502), since 12:03 UTC (6m), 14 dependents suppressed
  pgbackrest: freshness: immich/repo2, paperless-ngx/repo2, since 11:52 (34m)
  resolved: hosts after 41m
  https://status.noqer.com/
  ```

- **Delivery.**
  - A `429` waits the returned `retry_after`; other failures back off exponentially.
  - `400` chat not found and `403` (the bot was blocked or removed) are reported as
    `notify: chat_rejected`.
  - Any other `400` (for example a parse error) is permanent. The part is re-sent once without
    `parse_mode`. If that fails too, it is dropped, counted as `notify: rejected` and logged with
    its incident ids, so one bad message never blocks the outbox or takes `/watchdog` down.
  - An incident that fired and resolved while its messages were still undelivered collapses into
    one line, for example `internet: down 12:03–12:41 (38m)`. That typically happens in a WAN
    outage, which also cuts Telegram.
- **Hygiene.** Telegram puts the bot token in the request URL, so `*url.Error` text must never be
  logged; delivery errors map to fixed codes (`notify: timeout`, `notify: http_401`).
- **Notifier health** comes from three signals, each reported on its own:
  - **Real delivery:** the age of the oldest unacknowledged outbox row and the last `sendMessage`
    outcome. A successful real send (at least the weekly test message) must be no older than 8
    days, once one has succeeded (*Test messages*).
  - **Chat access:** every 5 min, `getChat` for the configured chat and, for a group or channel,
    `getChatMember` for the bot itself: it must be a member or administrator that isn't restricted
    from sending messages. A private chat has no membership to check; there, a user who blocked the
    bot shows up as a `403` on a real send, which the weekly message guarantees within 8 days.
    `getMe` would succeed even after the bot was removed from the chat, and `getChat` alone doesn't
    prove permission to post. A transient failure (`timeout`, `unavailable`, `rate_limited`) keeps
    `notifier_chat` green while the last successful check is at most 11 minutes old, so one missed
    check never takes `/watchdog` down; a rejected token or chat fails at once. Every failed check
    is logged at WARN with its code.
  - **Token:** an authentication failure on any call.

  The notifier reports `notifier` and `notifier_chat` in `/v1/checks`, `argus_notifier_healthy`
  and `argus_notifier_oldest_undelivered_seconds` on `/metrics`, and drives `/watchdog`.

### Maintenance windows and mutes

```json
"maintenance": [{"name": "sunday-outage", "weekdays": ["sun"], "start": "03:25", "minutes": 25}]
```

- Times are in UTC.
- An optional `scope` lists groups and collections; the default, used for the Sunday window, is
  everything.
- Inside a window, observed state keeps running (windows mature and incidents fire), but no
  firing, update or reminder is sent. Resolutions of incidents delivered before the window still
  go out.
- An incident that recovers before the window ends is never notified.
- An undelivered incident still firing when the window ends is sent then, by the "Firing" rule in
  *Incidents and delivery*. That rule applies to maintenance and mutes; gates keep the
  healthy-generation rule.

Ad-hoc silences are not in the first cut. A `mute` list in values (item glob, `until` timestamp,
reason) covers planned work through Git, with the same rules as a maintenance window. A muted item
of a `collection`-unit check is left out of that collection's aggregate, so muting one host for
planned work keeps the rest of `hosts` paging; the status page shows it as muted. An expired
entry is ignored with a log line rather than failing the load, so config stays backward
compatible. An authenticated `POST /v1/silences` with its own admin token is a later option.

## Store

One SQLite database, `/data/argus.db`, on a 2 GiB Longhorn volume with no backup label, so Argus's
Longhorn inventory doesn't expect a backup of it.
- **One writer.** The claim is `ReadWriteOncePod`, which Longhorn 1.13 supports. `Recreate` orders
  upgrades, but a ReplicaSet can start a replacement while a manually deleted pod is still
  terminating, and `ReadWriteOnce` would let both mount the volume on the same node.
  `ReadWriteOncePod` keeps the replacement pending until the old pod releases the volume, so only
  one process ever runs the incident engine and sends notifications. A test replaces the pod on
  the same node. No `ReadWriteOncePod` claim exists in the cluster yet (45 `ReadWriteOnce`, 9
  `ReadWriteMany`), so this is its first use on Longhorn 1.13.
- **Durability.** The database runs in WAL mode with `synchronous=FULL`, so a committed outbox row
  or acknowledgement survives a crash or power loss. SQLite's automatic checkpoint runs at its
  default size, and a full checkpoint runs on clean shutdown.
- **Reads are bounded.** History and notification queries are paginated with a row cap, so a
  request can't scan the whole table.
  - `/v1/summary` and the status page never read raw samples. They read two tables, plus the
    in-memory current state:
    - an hourly per-item rollup (seconds observed, seconds healthy, failure count, latency
      summary), so uptime and coverage stay correct when sampling slows behind a failing gate;
    - an `items` table holding each item's `lastFailureAt` and current verdict.

    Both are updated incrementally as samples are written. `failures24h` sums the last 23 full
    hours' rollups and the current hour's.
  - `/v1/summary` is cached for 15 s. SDash polls every 30 s per open tab, with no cache of its
    own.
- **Writes are batched.** Each evaluation tick's samples and rollup updates go into one
  transaction.
- **Runtime.** The image is scratch with a read-only root filesystem, so SQLite has nowhere to
  spill temporary files: `PRAGMA temp_store=MEMORY`. The current 128 Mi memory limit doesn't cover
  SQLite's cache, 16 probe workers reading up to 1 MiB bodies, and page rendering. Requests and
  limits are set from a load test with the generated inventory.

| Table | Holds | Kept |
|---|---|---|
| `samples` | per probe every sample, per collection item each change: time, verdict, failing dimensions with reason codes, latency and optional probe phase timings | 7 days, pruned hourly |
| `rollups` | per item and hour: seconds observed and healthy, failure count, latency summary | 7 days |
| `items` | per item: current verdict, `lastFailureAt` | while the item exists |
| `incidents` | open and recently closed incidents with observed, suppression and delivery state | open ones; closed ones for 7 days |
| `notifications` | every message sent or attempted: id, incident, kind, parts, outcome, time | 7 days |
| `outbox` | unacknowledged messages | until acknowledged |
| `ledger` | the pgBackRest evidence entries (design.md's `{version, entries}` content) | always |
| `meta` | schema version, `minReaderVersion`, ledger import marker, Telegram credential fingerprint, per-scope modes, last weekly message | always |
| `ct_keys` | SPKI SHA-256 of keys cert-manager requested or issued, first and last seen | always |
| `ct_cursors` | per CT domain: last issuance id, first page time, last sync | always |
| `ct_issuances` | tracked CT issuances with discovery and failure times | until the certificate expires |

- **Size.** Most collections sample every minute (only `hosts` is slower), so storing every sample
  of every item would be over 5 million rows a week. Instead:
  - a probe stores every sample, for its latency history: about 110 one-minute probes, roughly
    1.1 million rows over 7 days;
  - a collection item stores a sample only when its verdict or failing dimensions change, since
    the rollups already carry its uptime.

  That is a few hundred MB with indexes on the 2 GiB volume. The load test confirms the size.
- **Migrations.** Nightly edge images can migrate the schema, so a rollback to the previous digest
  must keep working:
  - The live database is always authoritative. It holds committed outbox rows, acknowledgements
    and ledger evidence that no copy has, so nothing ever replaces it automatically.
  - Migrations are expand-only (new tables, columns with defaults, indexes) and record
    `meta.minReaderVersion`, the oldest schema a binary must understand to use the database.
  - A binary opens any database whose `minReaderVersion` it meets, ignoring what it doesn't know,
    and reads **and writes** it. So N-1 keeps running on N's schema, including its outbox.
  - A contracting change (dropping or redefining something N-1 reads) ships in two releases: stop
    using it first, then drop it while raising `minReaderVersion`.
  - A binary whose version is below `minReaderVersion` fails the store closed
    (`store: unknown_version`) and leaves the file untouched, as design.md's ledger rules
    require. The watchdog then reports Argus down.
  - Rolling back further than N-1 is an explicit recovery: move the file aside and start fresh.
    That costs what a volume loss costs, which is already accepted. Pre-migration snapshots were
    considered and cut: they doubled the volume's space needs for a case that two-release
    contractions already make rare.
  - CI runs the previous release's binary on each new schema after post-migration writes: a
    pending page, an acknowledgement and a changed ledger entry must all survive and stay
    writable.
- **Ledger semantics are unchanged.** Evaluation and repository identity are as in design.md; only
  the persistence moves. Success is still published only after it is persisted, and an
  unpersisted ledger reports `state: unpersisted`.
- **Ledger import.** Only while `store.importLedgerFrom` is configured: on a start without the
  import marker in `meta`, Argus reads the `argus-state` ConfigMap and validates it with
  backrestwatch's rules (versions 1 and 2). A missing ConfigMap (404) is an empty import that
  still writes the marker.
  - In one transaction it replaces the `ledger` table with those entries and writes the marker.
    A crash mid-import leaves no marker, so the next start repeats it from scratch.
  - The pgBackRest check doesn't evaluate until the import has committed, so a partial ledger can
    never create a new `NotBefore` barrier.
  - It then reports the imported entry count.
  - After the count matches the ConfigMap, the chart stops rendering `argus-state`, and
    design.md's `ignoreDifferences` rule, its RBAC and `store.importLedgerFrom` are removed in
    the same push. Once that has reconciled, the
    live ConfigMap is deleted in an approved step. `Prune=false` left it in place, and with the
    object no longer rendered, self-heal can't recreate it.
  - A rollback to a pre-store image would start from an empty ledger; that was accepted.
- **Volume loss.** A fresh volume starts empty. With `importLedgerFrom` gone, no import is
  attempted, so the pgBackRest check doesn't wait for one. History and the notification log are
  gone, and the ledger is rebuilt by re-evaluation from retained Jobs (design.md's convergence
  rule). A
  repository whose last successful Job was deleted reads red until its next backup.
- **`argus once`** can't reach the pod's volume, and copying `argus.db` alone could miss committed
  WAL transactions. The authenticated `GET /v1/store/ledger` (operator token) returns a consistent
  snapshot of the ledger in design.md's `{version, entries}` format. `once -state <file>` reads
  that file, read-only, for checks that need the ledger.
- **Health.** The store reports `store` (open, last write, migrations) in `/v1/checks`, and
  `argus_store_*` metrics for size, rows and write errors.

## History, metrics and dashboards

- **History.** `/v1/history` reads one item's raw samples, paginated; the status page's strips read
  the rollups. The history is lost
  only with the volume; VictoriaMetrics holds the long term.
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
  - `argus_notifier_healthy`, `argus_notifier_oldest_undelivered_seconds`;
  - `argus_selftest_ok`.

  Item names are configured names or object names, already allowlisted.
- **Incident log.** Besides the `notifications` table, every incident transition and every
  notification (sent, or would be sent in shadow) is logged as one structured line with fixed
  fields: incident id, transition, item, reason codes. Fluent Bit ships pod logs to VictoriaLogs,
  so shadow audits and incident reviews also work as LogsQL queries.
- **Grafana.** A dashboard `apps/grafana/files/dashboards/argus.json` shows availability per item
  over 7 and 30 days (`avg_over_time(argus_item_healthy[...])`), latency and certificate expiry.
  It is the long view beyond the store's 7 days.

## Status page, watchdog and API consumers

Argus gets two more listeners next to the API (8443, TLS, bearer) and metrics (9090), each behind
its own Service, so a misconfigured route can only ever reach what its Service exposes:

| Listener | Serves | Reached through |
|---|---|---|
| `ui` (:8080, Service `argus-ui`) | `/`, `/items/<collection>/<item>`, and `/healthz` with its alias `/health` (process liveness), without a bearer token | `status.noqer.com`, the shared-client mTLS route; NetworkPolicy admits Gatehouse, and SDash for `/healthz` |
| `public` (:8081, Service `argus-public`) | `/watchdog` only; every other path is 404 | `argus.noqer.com`, public through Cloudflare |

The UI and history API keep slashes in collection routes and item names as literal separators.
Argus uses the longest known collection route and treats the rest as the item name. A singleton
uses the collection alone, for example `/items/longhorn/system` or `/v1/history/longhorn/system`.
The status page displays names that Gatehouse would reject or normalize as plain text.

- **The status page** is server-rendered (`html/template`). An optional health summary updates
  every 60 s and keeps its last snapshot visible while retrying a failed update. After two minutes
  without a successful update it labels current health unknown. The update script is embedded in
  the live overview and authorized by its content hash. Polls read current verdicts and open
  incidents from the alert engine. A bar keeps the details snapshot time, freshness state and
  refresh action visible while scrolling. Refreshing installs a complete snapshot in place and
  keeps the selected section or item in view. A refresh failure leaves the captured page open
  and offers a connection retry. A newer summary marks details as older, and changes to individual
  verdicts or open incidents are highlighted even when the totals match. The details are arranged
  in this order:
  - open incidents, suppressions and active maintenance first;
  - then each group's items with verdict, failing dimensions with reasons, since when, a 7-day
    strip and availability from the store, and last latency;
  - the notification log of the last 7 days, linked to its incidents by affected item where known.

  An item's sample history page reads its current verdict directly from the alert engine and
  shows when the check last ran, its seven-day availability and any open incident.

  Its content follows the same hygiene rules as the API.
- **Moving `status.noqer.com`** (milestone 1, before cutover). The hostname moves from the `gatus`
  namespace to `argus` in `platform/gatehouse/values.cluster-1.yaml`.
  - Gatus's dashboard isn't needed for the collections Argus now pages. For the probes still in
    Gatus until milestone 2, operators reach it by port-forward, as homelab-watch already does.
  - The route's shared-client policy is the `gatus` app entry in `libs/mtls-policy/values.yaml`,
    wired through Gatus's `mtlsAuthz`. The Argus wrapper chart gets its own entry and `mtlsAuthz`.
  - The host's identity list uses both the `gatus-and-admin-devices` and the
    `terraform-gatus-and-admin-devices` anchors. `gatus-cluster-1` stays on the moved host until
    retirement, so Gatus's dashboard check keeps passing.
  - Because applications sync with `Prune=false`, removing the old route from Git leaves the live
    `gatus/status` HTTPRoute attached to `gatus-frps`.
  - The old route is detached in an approved step: delete the live object, then confirm the
    hostname no longer reaches Gatus.
  - Only then is the Argus route introduced, and the UI is checked through mTLS.
  - Gatus's still-paging `Gatus dashboard` check requests `/health` on this hostname with its
    client identity. The UI serves `/health` as an alias of `/healthz` for that reason, and the
    move is complete only when that Gatus check is green again.
  - Reverting reverses the order: detach the Argus route, then restore Gatus's.
- **`/watchdog`** requires `store` when `publicAddress` is configured. It returns
  `200 {"status":"up"}` only when all of these hold:
  - the scheduler ticked within 60 s;
  - every item has a completed sample within its maximum sample age (the same value `stale`
    uses). After start, an item gets that same age as grace before its first sample, so a slow
    probe doesn't fail the watchdog;
  - the store is open and its last write succeeded;
  - the self-test is on schedule (*Watching the watchers*);
  - the notifier is healthy: no outbox row older than 5 min, chat access confirmed, and a
    successful real send within 8 days.

  Otherwise it returns `503 {"status":"down"}` with no detail, because the route is public. Every
  response carries `Cache-Control: no-store`. The owner adds an UptimeRobot keyword monitor on it
  (`"status":"up"`). Acceptance checks a warmed Cloudflare path going Down and recovering.
- **Programs use the authenticated API.**
  - `/v1/checks` stays, and keeps its useful 503 bodies.
  - `/v1/incidents` lists open and recent incidents with their suppression and delivery state.
  - `/v1/history/<collection>/<item>` returns one item's samples (7 days).
  - `/v1/summary` returns one bounded document (about 150 KB) with one row per item, never per
    aggregate route. Each row has:
    - health, failing dimensions with reasons, and since when;
    - the last latency;
    - uptime and sample coverage over 7 days (`observedSeconds`, so a fresh volume reads as
      unknown rather than 100%);
    - `lastFailureAt` and `failures24h`, so a fresh flap is distinguishable from an old one;
    - the incident state.

    It always answers 200; health is in the body.
  - `/v1/store/ledger` (operator token) returns a consistent ledger snapshot for `argus once`.
- **Per-consumer tokens.** `accessControl.tokens` is a list of `{name, file}`. The request metrics
  gain a `consumer` label, and each token can be revoked alone. The existing single
  `existingSecret` stays valid as the token `default`.
- **SDash** (milestone 2). `internal/gatusinfo` becomes an Argus adapter that reads `/v1/summary` in
  one request, as it reads Gatus today. It uses its own token and trusts the selfsigned CA bundle,
  and it covers every item, including the 114 checks the widget can't see today. SDash's service
  tile uses a separate generic health client, so it is wired on its own: its `healthUrl`
  (`apps/sdash/values.yaml`) points at `http://argus-ui.argus.svc.cluster.local:8080/healthz`. A
  test checks the tile, and SDash's egress policy admits both Argus ports.
- **homelab-watch and cluster-health-audit** (zekihan/skills, milestone 2) port-forward `svc/argus`
  instead of `svc/gatus` and read `/v1/summary` and `/v1/incidents` with the `operator` token. A
  flap is an item that is healthy now with a `lastFailureAt` inside the job's lookback.

## Watching the watchers

**Self-test (against a silently wrong edge build).** A built-in item, `argus/selftest`, probes a
closed loopback TCP port. Its expectation alternates every 15 minutes between "refused" (passes) and
"accepts" (fails). "Refused passes" is an internal expectation of the self-test only; the
configurable `tcp` kind doesn't offer it. So the item keeps cycling healthy → `firing` → resolving →
closed through the normal sample, window and incident code.
- Its policy is `notify: none` with a 2-minute window.
- Maintenance windows and mutes never apply to it. Otherwise the Sunday window could swallow a
  cycle.
- Its state is process-local and never persisted, so a restored incident can't stand in for a
  working evaluator.
- `/watchdog` and `argus_selftest_ok` require that, within the last 45 minutes (one 30-minute
  cycle plus margin), the self-test has both fired and resolved. A new process gets the same
  45 minutes to complete its first cycle. A build whose evaluator, windows or incident engine
  stops failing, or stops resolving, anything therefore takes the watchdog down within one cycle,
  and UptimeRobot and vmalert report it.

**Test messages.** Two quiet messages prove the real delivery path. Both go through the outbox and
are sent in every mode, including `shadow`, because they announce no incident:
- **Setup:** when Argus sees Telegram credentials it hasn't used before, it sends one "notifier
  configured" message. "New" is judged by a keyed SHA-256 fingerprint of the token and chat ID
  contents, stored in `meta` and never exported, so a token rotated for the same bot and chat also
  counts. The fingerprint update and the outbox row are written in one transaction. The token and
  chat ID files are re-read when they change, as TLS files are, so this happens at setup and after
  every rotation without a restart.
- **Weekly:** every Monday at 06:00 UTC, one message with the open incident count and the version.
  If the process was down at that time, it sends the message on start when the last one predates
  the latest scheduled time. A missing Monday message is visible in the chat.

Together they keep the "real send within 8 days" signal fresh. Until the first real send
succeeds, that signal is pending rather than failing, so the watchdog isn't down while
configuration is still in progress.

**Access to CT 116 through VictoriaMetrics only.** A vmauth listener on CT 116 forwards exactly
two paths to VictoriaMetrics: `/api/v1/query` and `/health`. vmauth ships in the vmutils tarball
the `installs` role pins (v1.157.0; v1.152.0 runs live), but the role extracts only `vmagent-prod`
and `vmalert-prod` today, so it also extracts `vmauth-prod`, and a new `vmauth` role runs it.
- vmauth matches paths, not methods, so it must never route to an API whose writes share a path
  with its reads. Alertmanager's `/api/v2/alerts` is one: it has both a reader and a writer. The
  query API is read-only for any method, and VictoriaMetrics' write, import and delete APIs are
  on other paths.
- vmauth's own endpoints (`/metrics`, `/flags`, `/-/reload`) are served on
  `-httpInternalListenAddr=127.0.0.1:…` (available since v1.111.0), so the proxy listener carries
  nothing else.
- The vmauth port is the only *new* CT 116 destination in Argus's egress; the existing SSH grant
  for the hosts check (port 22) stays. A rendered-policy test allows those two and denies direct
  access to ports 8428, 9428, 8880 and 9093. The Proxmox ipset below already admits the pod
  networks on those API ports, so Argus's own egress policy is what keeps it off them.
- The guest firewall is the Proxmox one in Terraform
  (`terraform/proxmox/firewall_guest_policy.tf`, `firewall_guest_peers.tf`). Its
  `victoria-metrics` ipset already admits the pod networks (`10.42.0.0/16` and the IPv6 pod
  range), since pod traffic reaches CT 116 unmasqueraded. The new rule admits that ipset on the
  vmauth port only. The firewall can't single out Argus's pod, so the narrow boundary is vmauth's
  path list.
- A test asserts that the two paths work and that every other path, including `/api/v1/write` and
  `/api/v1/admin/tsdb/delete_series`, is rejected before reaching a backend.
- Everything else Argus needs about CT 116 comes from series VictoriaMetrics already holds:
  - `up` for the VictoriaLogs, vmalert, vmalert-logs and Alertmanager scrape jobs;
  - `vmalert_alerts_send_errors_total` per vmalert;
  - Alertmanager's notification counters;
  - each vmalert's `ALERTS` series, written through remote write.

  vmalert's remote write has never worked: the role passes
  `-remoteWrite.url=http://127.0.0.1:8428/api/v1/write`, vmalert appends `/api/v1/write` again,
  and live `ALERTS` is empty with 2,018 remote-write errors. Fixing that flag (to
  `http://127.0.0.1:8428`) and the test that asserts the broken value is a prerequisite of
  vmalert-logs, whenever it lands, and of the `pipeline` group. Its acceptance shows `ALERTS`
  arriving and a pending `for` timer surviving a vmalert restart.

| Failure | Detected by | Notified through |
|---|---|---|
| Argus pod gone, crash-looping, or waiting for its volume | UptimeRobot on `/watchdog`; vmalert `absent(up{job="kubernetes-pods",namespace="argus",app="argus"})` and `up{…} == 0` for 5 min (labels checked against the rendered scrape config); `ContainerCrashLooping` | UptimeRobot email; Alertmanager Telegram |
| Argus running but evaluating wrongly | the self-test misses its cycle, so `/watchdog` fails; vmalert on `argus_selftest_ok == 0` for 5 min | both |
| Argus running, notifier broken (revoked token, bot removed or muted, Telegram unreachable) | `/watchdog` fails; vmalert `ArgusNotifierFailing` on `argus_notifier_healthy == 0` or `argus_notifier_oldest_undelivered_seconds > 600` for 10 min; the missing weekly message. The bad-chat acceptance test holds the fault for detection plus vmalert's `for` plus Alertmanager's grouping, about 20 minutes. | both |
| Argus running, scheduler or a single probe stuck | `/watchdog` fails on a missed tick or any item past 3 intervals | UptimeRobot |
| VictoriaMetrics down | Argus `pipeline/victoriametrics` probe on `/health` through vmauth; the other `pipeline` probes depend on it | Argus Telegram |
| VictoriaLogs, either vmalert, or Alertmanager down | `pipeline` probes querying `up{job=…} == 1` for each | Argus Telegram |
| Either vmalert not evaluating, or not reaching Alertmanager | New always-firing rules `Watchdog` (vmalert) and `WatchdogLogs` (vmalert-logs, a vlogs expression that always returns a row), routed to a `blackhole` receiver (below). For each vmalert, a `pipeline` probe requires that its own watchdog's `ALERTS{alertname="Watchdog"}` or `ALERTS{alertname="WatchdogLogs"}` series with `alertstate="firing"` was written within 5 minutes, and no increase in `vmalert_alerts_send_errors_total`. Send counts alone would stay green on any other firing alert after a watchdog rule disappeared; a test removes only the watchdog while another alert keeps firing. | Argus Telegram |
| Alertmanager failing to deliver to Telegram | a `pipeline` probe: `(increase(alertmanager_notifications_failed_total{integration="telegram"}[15m]) > 0) or absent(alertmanager_notifications_total{integration="telegram"})` must return no series, so missing telemetry fails too | Argus Telegram |
| vmalert-logs gone or failing | its own scrape job on the CT 116 vmagent; `TargetDown` and `VmalertRuleEvaluationFailing` cover it by job; the `WatchdogLogs` probe above | Alertmanager; Argus |
| Cluster down, or the whole site offline | UptimeRobot; vmalert as well while CT 116 still runs | UptimeRobot email |

**Metrics ADR.** `docs/adr/metrics-stack-2026-11-23.md` plans a single alerting path that reuses
Gatus's bot (lines 86–89). It gets an amendment for the two paths watching each other, Argus's own
bot, and vmalert-logs.

**Blackhole receiver.** Alertmanager's route tree today is a single route to `telegram`, with a
4-hour `repeat_interval`, so an always-firing rule would page every 4 hours.
`ansible/roles/alertmanager/templates/alertmanager.yaml.j2` gains:
- a receiver `blackhole` with no configs. It isn't called `null`: unquoted in the Jinja YAML that
  would be YAML null, leaving a receiver with an empty name and a route that inherits `telegram`;
- a first child route matching `alertname=~"Watchdog|WatchdogLogs"` to `blackhole`, with
  `continue: false`.

`ansible/tests/test_alerting.py` runs `amtool check-config` on the rendered file and asserts that
those names route to `blackhole` and never to `telegram`.

The `pipeline` group and vmauth come with milestone 2; milestone 1 has the self-test, the test
messages, UptimeRobot and the vmalert rules on Argus.

## Configuration

New top-level sections `store`, `probes` and `alerting`, plus `upstreams` under `checks`. Every
field is optional with a safe default, and every new check ships disabled, so an edge image still
accepts the latest released chart's config. Without `store`, Argus keeps today's ConfigMap ledger
and runs alerting from memory, which is what an edge image sees against the last released chart.
Two release checks cover this:
- **Edge against the released chart.** The existing `scripts/check_released_chart.sh` starts the
  edge binary against the unchanged latest released chart's config.
- **Candidate chart with everything enabled.** The candidate chart is rendered with every new
  feature on: config, group files, the volume and its mount, the new Services. Then
  `-check-config` runs in the container against the rendered mounts.

```json
{
  "store": {"path": "/data/argus.db", "retentionDays": 7, "importLedgerFrom": {"namespace": "argus", "name": "argus-state"}},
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
    "serviceAccountTargets": [
      {"origin": "https://192.168.2.80:6443", "dial": "192.168.2.80:6443", "san": "192.168.2.80", "path": "/readyz"},
      {"origin": "https://192.168.2.30:6443", "dial": "192.168.2.30:6443", "san": "192.168.2.30", "path": "/readyz"}
    ],
    "groupFiles": ["/config/probes-ingress.json", "/config/probes-access.json"]
  },
  "alerting": {
    "mode": "on",
    "modes": {"doh": "shadow", "probes/*": "shadow", "internet": "shadow", "upstreams": "shadow"},
    "source": "cluster-1",
    "statusURL": "https://status.noqer.com/",
    "telegram": {"botTokenFile": "/etc/argus/telegram/token", "chatIDFile": "/etc/argus/telegram/chat_id"},
    "weeklyTest": {"weekday": "mon", "time": "06:00"},
    "policies": {"service": {"afterSeconds": 300, "resolveAfterSeconds": 180, "notify": "page"}},
    "maintenance": [{"name": "sunday-outage", "weekdays": ["sun"], "start": "03:25", "minutes": 25}]
  }
}
```

The probe section defaults to 16 ordinary workers. An empty `groupFiles` list
leaves scheduled groups and the `internet` gate disabled. An item can override
each inherited expectation independently. Its list-valued fields replace the
default lists, and its `auth`, `answers` and `headers` replace the corresponding
objects. TCP, TLS and SSH use `address`. HTTP uses `url` and an optional POST
`body`. A direct DNS probe sets `server`, `queryName`, `type` and optionally
`protocol`. RDAP uses `domain` and `baseURL`. TCP reply, DNS answer and RDAP
nameserver expectations go under `expect`.

The default policy is `service`, with `ingress`, `access`, `hosts` and `quick`
for the ingress, access, hosts and t3-mesh groups respectively. Direct DNS
and Kubernetes API probes default to `fast`, and RDAP defaults to `domain`.
An item or group defaults can set `alert` explicitly. The policy supplies the
default interval for `access`, `hosts` and `domain`. Other probes default to
60 seconds. The default timeout is 10 seconds, and an item goes stale after
three intervals.

Existing collections take the same alerting fields under `checks`. DoH, for example, gets its
gate once milestone 2 brings `cloudflare`:

```json
"checks": {"doh": {"enabled": true, "alert": "fast", "alertUnit": "collection", "dependsOn": ["cloudflare"]}}
```

A group file (one per group, strict JSON):

```json
{"name": "access", "defaults": {"alert": "access", "intervalSeconds": 300, "dependsOn": ["frp"]},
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

- **`alerting.mode`** is `off` (default), `shadow` or `on`, and `alerting.modes` overrides it per
  scope (a collection or probe group, globs allowed). Milestone 2 runs probes in shadow while
  milestone 1's collections keep paging, as the example shows, so a Kubernetes outage still pages
  during that shadow; a test covers it. `doh` stays in `shadow` from milestone 1 until the
  `cloudflare` gate it depends on pages, because Gatus relays it until then.
  - In `shadow`, Argus runs the real policies and incidents and records every message it would
    send (*Shadow and promotion*), but sends nothing. Shadow uses the same policies as `on`, so
    promotion changes delivery only.
  - The built-in gates `internet` and `apiserver` follow the global `mode` unless `alerting.modes`
    names them exactly. Globs apply to collections and probe groups. Every dependent must be at
    least as quiet as each gate on its path. Set both `internet` and `probes/*` to `shadow` to stage
    probes while `apiserver` follows the global `on` mode. The self-test runs in every mode and
    ignores scope overrides.
  - `off` means no incidents and no messages at all, not even test messages. The self-test still
    runs, since it never notifies, and `/watchdog` leaves out the notifier conditions. That is what
    an edge image sees against a released chart without alerting config.
  - `/v1/checks` reports each scope's effective mode, so cutover can verify it.
- **`groupFiles`** keep the property of today's layout: one file per group. The groups are values
  of the Argus chart (`probes.groups`, a map from group name to its definition), and so is the
  upstream catalog (`checks.upstreams.catalog`).
  - The Argus chart renders each group into its config ConfigMap under the flat key
    `probes-<group>.json` with `toJson`; a ConfigMap key can't contain `/`. The existing mount
    projects every key into `/config`, so the files appear as `/config/probes-<group>.json`.
  - `checksum/config` covers them, so any change restarts Argus. Argus reads config only at start,
    so a separately rendered ConfigMap would apply silently late.
  - The chart test validates the rendered Kubernetes objects as well as the JSON that
    `-check-config` reads.
  - In the homelab, `platform/argus/values.probes.yaml` holds the groups the port script
    generated, with machine lists already expanded.
  - Each file is validated as strictly as the main config, and `-check-config` loads them all.

## Security

- **Secrets** are added to `selfhosted/argus/cluster-1`, which only `argus` reads (it already
  holds the SSH key):
  - Telegram bot token and chat ID;
  - the GitHub token;
  - the OAuth client ID and secret.
- **A separate Telegram bot for Argus**, sending to the same chat. The sender is obvious, and one
  bot can be revoked without silencing the other. Creating the bot is an owner action, done before
  milestone 1's cutover. Alertmanager keeps the existing bot, but its role reads that token from
  the `gatus` SOPS document, so its credentials move to a document of their own before the
  `gatus` one is deleted.
- **mTLS identities.**
  - Traefik is retired, so Gatehouse is the only ingress and enforces mTLS itself. It takes client
    identities from two policy sources, and the new automation identity `argus-cluster-1` is added
    to both:
    - `libs/mtls-policy/values.yaml`, rendered into Gatehouse by `templates/_gatehouse.tpl`: app
      `identities` with `constraints` (methods and exact paths) on every app Argus probes;
    - the host lists in `platform/gatehouse/values.cluster-1.yaml` (today the
      `gatus-and-admin-devices` anchor): only hosts Argus probes, each with `identityConstraints`
      (methods and exact paths), as Gatus already has on two hosts.

    One homelab test keeps both sources in step with the probe group files. A denied path is
    verified through Gatehouse during acceptance.
  - `whoami-mtls` is the one deliberate exception: it keeps an unconstrained rule in both
    sources, so the unlisted-path and unlisted-method checks still exercise route matching (404)
    rather than authorization (403). The exception is recorded in the test's data.
  - The `canary-unauthorized` delivery is added to the `argus` namespace (`platform/mtls-pki`
    clients).
- **OAuth.** A new Authelia client `argus` (client credentials, `authelia.bearer.authz`,
  `client_secret_basic`, audience the four machine-probe URLs, and `requested_audience_mode:
  implicit` like `gatus-monitor`, since the token request sends no audience). Its subject
  `oauth2:client:argus` is added to the access-control rule for those four paths
  (`apps/authelia/values.yaml`), next to `gatus-monitor`, which is removed at retirement.
- **Internal trust.** The SOPS `/readyz` probe and other internal HTTPS targets use the
  `postgres-ca` trust-manager bundle as `caFile`, mounted into Argus as it is into Gatus today.
  Argus doesn't set `SSL_CERT_DIR` globally.
- **Hygiene additions.** IP addresses, hostnames, HTTP status codes, DNS RCODEs, TLS alert names
  and RDAP status values from a fixed list become allowlisted parameters. Bodies, header values,
  OAuth, GitHub, RDAP and Telegram error bodies, and GraphQL error messages never appear in
  responses, logs, the store, the status page or Telegram. Tests feed credential-shaped strings
  through each of these paths, as design.md requires for the existing ones.
- **Egress** gains what Gatus has today, minus Gatus's own database:
  - public TCP 80, 31500 and 31501 (443 exists), and TCP/UDP 53 to the configured resolvers.
    Gatus's public port 22 was for the OCI gateways; no ported probe uses it, and the hosts check
    has its own grant;
  - the LAN VIP (192.168.2.81, `fd12:3456:789a:1::81`) on 80 and 443, plus the Gatehouse pods on
    8000 and 8443;
  - Technitium (192.168.2.70, .73) and cluster DNS on 53;
  - the API VIP 192.168.2.80 on 6443;
  - the SOPS API pods on 8080, Redis HAProxy 6379, t3-mesh hub 9090, FlareSolverr (192.168.2.82
    and pods) 8191, Syncthing (192.168.2.83 and pods) 22000;
  - the vmauth port on CT 116 (192.168.2.75), the only new destination there (SSH on 22 for the
    hosts check stays);
  - TrueNAS (.60) and Home Assistant (.64) on 22.
- **Ingress.** `argus-ui` admits Gatehouse and SDash (for `/healthz`); `argus-public` admits
  Gatehouse; the API admits SDash; metrics admit vmagent.
- **Policies elsewhere.** From milestone 2's wiring until Gatus is retired, `argus` is admitted
  wherever `gatus` is:
  - the NetworkPolicies of external-secrets-sops, redis, t3-mesh, flaresolverr, dmarc and gatehouse
    (Syncthing has no Gatus peer; its port 22000 is open);
  - the network-baseline, trust-manager and reloader lists that name Gatus.

  The machine-probe routes for jellyfin, stirling-pdf and whoami aren't NetworkPolicies. They are
  Gatehouse `probes` routes whose forwardAuth class `gatus-bearer` calls Authelia's
  `/api/authz/gatus` (`libs/app/templates/_gatehouse.tpl`,
  `platform/gatehouse/values.cluster-1.yaml`). They accept any bearer token Authelia authorizes,
  so Argus's client works through them once its subject is in the rule. They are renamed at
  retirement.
- **RBAC.** No new cluster RBAC. After the ledger import, `get`/`update` on
  `configmaps/argus-state` is removed.

## Not in Argus

### Log-derived checks: a second vmalert on CT 116

`vmalert-logs` runs on CT 116 with:
- `-datasource.url=http://127.0.0.1:9428` and `-rule.defaultRuleType=vlogs`;
- its own listener, `-httpListenAddr=127.0.0.1:8881`. The existing vmalert binds 8880 on the LAN
  address and loopback, which is also vmalert's default, so the second unit can't start without
  this;
- the same Alertmanager;
- `-remoteWrite.url=http://127.0.0.1:8428` and `-remoteRead.url` to VictoriaMetrics, so `for`
  timers survive restarts. The remote-write fix is its prerequisite (*Watching the watchers*);
- its own scrape job on the CT 116 vmagent, targeting `127.0.0.1:8881`.

One vmalert has one datasource, so VictoriaLogs needs its own instance. Rules live in
`ansible/roles/vmalert/files/rules-logs/`, with group interval 1 min. The move is independent of
both milestones and can land any time.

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
| etcd WAL fsync (3 members) | `_time:24h _HOSTNAME:=<member> SYSLOG_IDENTIFIER:=k3s \| stats count() if ("slow fdatasync") slow, count() if (_time:15m) fresh \| filter slow:>=20 or fresh:=0 \| stats count() unhealthy \| filter unhealthy:>0` | 20 min | both original conditions per member, as Gatus's 5 × 5 min; the final `stats` leaves one numeric column, so a failing member is one alert instance, not one per column |

- A `stats` query with no matching logs must return one row with a zero count. The freshness and
  etcd rules depend on that, and it is verified against `/select/logsql/stats_query` before
  relying on it; if it isn't true, those rules alert on the missing row instead.
- The SSH fingerprint allowlist and its Ansible-derived test move with the rules.
- Every expression ends with exactly one numeric column. vmalert turns each numeric column into
  its own series, so two columns would fire two alerts.
- Fixtures run each expression against a disposable VictoriaLogs loaded with test logs, as a
  manual integration test like the Gatus watchdog one. They cover one PANIC, a transient versus a
  stuck WAL archive, the 19/20 fsync boundary, a silent host, both etcd conditions at once (one
  instance), and a query error.
- `WatchdogLogs` proves the vmalert-logs → Alertmanager path live.
- Each Gatus LogsQL check is removed only after its rule is deployed and that path is shown
  working.

### One owner per signal

Once Argus pages natively, vmalert drops a rule only when Argus covers the same failure, scope and
inventory with no longer delay, or with a delay recorded below as an exception, shown by a red
fixture. Each rule is dropped in the push where
Argus starts paging that signal, so the two paths never page the same condition for longer than
the cutover itself:
- **Dropped at milestone 1's cutover:** `CertificateExpiringSoon`, `PgBackRestBackupStale`,
  `PveBackupStale`, `ArgoAppOutOfSync`, `ArgoAppUnhealthy` and `LonghornBackupStale`.
  - `PveBackupStale` already alerts on Argus's own `argus_pbs_last_backup_timestamp_seconds`, so it
    was never independent of Argus; dropping it only removes the second message.
  - It is one recorded timing exception to the "no longer delay" rule. For the weekly k3s node
    VMs it pages at 8 days plus its 1-hour `for`. Argus's weekly override is 698,400 s (8 days and
    2 hours) plus the 30-minute `backups` window, so a weekly backup late by 1–2.5 hours stops
    paging. The owner set that override's slack deliberately, and a late weekly node backup isn't
    urgent. A fixture at 8 days and 90 minutes records the difference.
  - `LonghornBackupStale` covers every volume with a backup history: 21 today, exactly Argus's
    `expectedPVCs`. Argus's tighter limit (30 h against 36 h) and its inventory dimension, which
    pages for a backup-labelled volume outside that list, cover the rest.
  - For Argo CD, Argus's 15-minute and 7-day windows are the intended behaviour (design.md
    round 2.10), so a manual app OutOfSync for between 6 hours and 7 days stops paging on purpose.
  - `CertificateExpiringSoon` (under 14 days, for 1 h) matches Argus's `expiry` with the
    `certificates` policy.
- **Dropped at milestone 2's cutover:** `VictoriaLogsDown`, covered by the `pipeline` probe on
  `up{job="victorialogs"}`. `TargetDown` (`up == 0` for every job) excludes `job="victorialogs"`
  from then on, or it would page the same condition.
- **Kept in vmalert permanently**, because they watch signals Argus doesn't:
  - `LonghornBackupFailed`: each backup object in `Error`. Argus checks the last successful
    backup's age.
  - `PvcFillingUp`: kubelet stats for every StorageClass. Argus watches `longhorn` claims.
  - `LonghornVolumeDegraded` and `LonghornVolumeFaulted`: every Longhorn volume, after 10 and 5
    minutes. Argus evaluates `robustness` only for its backup inventory (`expectedPVCs`); 24 live
    claims are outside it, including PostgreSQL data volumes. Argus's `robustness` is therefore
    `notify: none`: shown on the status page, never paged, so the signal has one owner.
  - `CertificateExpired`: past expiry, after 5 minutes, at critical severity. Argus uses one
    `expiry` dimension for both "expires soon" and "expired", so an expiry during an open warning
    would not page again. The rare certificate that expires without a prior warning pages from
    both; that duplicate is accepted.

vmalert also keeps its trend and resource rules: fill rates, host disk, temperature, throttling,
crash loops, OOMs, evictions, CronJob retries, UPS, and the platform and Gatehouse groups.

### Workloads

The `workloads` check (design.md, deferred to v2) is dropped. vmalert already covers crash loops,
OOMs, evictions and CronJob retries from kube-state-metrics.

## Repo changes (zekihan/argus)

```
internal/store            SQLite (modernc.org/sqlite): samples, incidents, notifications, outbox, ledger, meta; migrations; retention; ledger import
internal/state            ConfigMap ledger backend, kept for configs without store and for the import
internal/probe            scheduler and the tcp kind (milestone 1, for the self-test); kinds http, tls, dns, ssh, domain; identities, OAuth2 token cache, resolvers
internal/checks/probes    probe groups as collections; built-in internet gate; self-test; groupFiles loading
internal/checks/upstreams GitHub GraphQL batch, Forgejo REST, catalog file, staleness
internal/alert            alert units, dependency graph, incidents, policies, maintenance, mute, outbox
internal/notify/telegram  batching, splitting, retries, collapse, getChat health, weekly test message
internal/ui               ui and public listeners: status page, item page, notification log, /watchdog
internal/server           /v1/summary, /v1/incidents, /v1/history, /v1/store/ledger, per-consumer tokens
internal/dnsmsg           DNS message codec shared by doh and probe/dns, with AAAA and TCP fallback
charts/argus              ReadWriteOncePod PVC and /data mount; not-ready and unreachable tolerationSeconds 30; probe groups and catalog rendered into the config ConfigMap; argus-ui and argus-public Services; mounts for identities, OAuth, Telegram, GitHub, CA bundle; egress values; argus-state removed after import
```

`AGENTS.md` records the `modernc.org/sqlite` exception to the stdlib-only convention.

Tests:
- one fixture server per probe kind, covering every reason code;
- TLS refusal under TLS 1.2 and 1.3: a refusal after a CertificateRequest, no request, an accepted
  request, an invalid server certificate, a protocol mismatch, TCP refused, a refusal alert read
  before any request is written, and a listener with optional client authentication that accepts
  the empty certificate and then closes (`inconclusive`, failing) while its control passes;
- body assertions: `invalid_json` without `nonJSON: allow`, and an HTML fallback that must fail
  the header-stripping check;
- SSH: no authentication request is ever sent, and `[host]:port` pins select the right key;
- HTTP redirects with and without credentials (an `auth` probe never follows one), `exists: false`
  on a non-JSON body, and DNS exact and allowed sets, AAAA, truncation;
- the scheduler: the generated inventory with every public path timing out, measuring a LAN
  probe's end-to-end paging delay and the gates' reserved capacity;
- the incident engine with a fake clock:
  - windows and `minFailures` counted on samples, collection units with rotating item failures,
    quiet updates for new items;
  - a stalled collector reaching `stale` through the timed transition;
  - a page-level dimension that must not borrow a quiet dimension's matured window;
  - gates flapping mid-window, and an attempt that straddles a gate's recovery;
  - a gate failing one sample in three: it fires `flapping`, and its dependent fires at the cap;
    a gate continuously down beyond the cap: only the gate pages;
  - maintenance boundaries, and a restart inside maintenance;
  - restarts after short and long gaps, and resolve windows across a restart;
  - escalation, removed items;
  - shadow: a full would-send sequence (firing, reminder, escalation, resolution) from simulated
    delivery, then promotion;
  - promotion from shadow: a rejected promotion message, partial acknowledgement, an incident that
    recovered during the restart, a subject still unsampled at the deadline, and the delivery
    test;
  - per-scope modes: probes and `doh` in shadow while an `apiserver` incident still pages;
  - a gate outage long enough to page: its slowed dependents never go `stale`, and its recovery
    sends no storm;
  - `control` pairing: the LAN refusal attaches to the LAN control, not the public one;
- the self-test: a deliberately broken evaluator (always healthy, or never resolving) fails
  `/watchdog` within one cycle, a restored incident can't satisfy it, and a Sunday maintenance
  window doesn't interrupt it;
- test messages: sent in `shadow`, the setup message on a credential change, and the pending state
  of the "real send" signal before the first one;
- the store:
  - a crash before the send, after the send and before the acknowledgement, and recovery while a
    send is in flight;
  - a store write failure during an `apiserver` incident still sends, and a restart during that
    failure;
  - a replacement pod on the same node stays pending until the old one releases the volume;
  - outbox overflow, a split message with partial acknowledgement, a `429` with `retry_after`, a
    permanent `400`, a valid bot with a rejected chat, a token rotated for the same bot and chat,
    and a Monday message missed by a restart;
  - migrations up from every released schema; the previous release's binary reading and writing
    the new schema after a pending page, an acknowledgement and a changed ledger entry; a binary
    below `minReaderVersion` leaving the file untouched;
    retention pruning and rollups, including observed seconds behind a slowed gate;
  - volume loss after the ConfigMap is gone: no import is attempted, and the check evaluates;
  - the ledger import from a real exported backrestwatch ledger, as design.md requires: every
    entry survives with no new `NotBefore` barrier; a crash mid-import is repeated from scratch;
    and rebuilding from Jobs after volume loss;
- upstream fixtures:
  - archived, missing (one alias `NOT_FOUND` among found ones) and renamed repositories; private
    entries never queried;
  - stale by commit and by release;
  - a catalog override;
  - no activity and future dates;
  - per-dimension `notify`;
- hygiene fixtures for every new external body;
- both release compatibility checks (*Configuration*).

## Rollout (separate pushes; each step waits for its change to reconcile before the next)

There is no overlap period (owner decision 12): no week of a silent Gatus kept for rollback. Each
cutover follows the same order:
1. Argus proves delivery with the synthetic `argus/delivery-test` incident (*Shadow and
   promotion*), so nothing in production has to fail.
2. In the next push, Gatus stops paging for that scope.

Between those two pushes, both may page for a real failure; a few minutes of duplicates are
preferred to a gap. Both Applications auto-sync with self-heal, so each push is confirmed
reconciled (live config and Application `Synced`) before the next step.

Milestone 1 is easy to roll back, because Gatus keeps running for the probes. After milestone 2's
retirement begins, rollback means redeploying Gatus from Git history.

### Milestone 1: Argus pages for its own collections

1. **Engine release.** The store with the ledger import; incidents, the outbox, dependencies,
   maintenance and mutes; the notifier with the test messages; the probe scheduler and the `tcp`
   kind, enabled only for the self-test; the status page,
   `/v1/summary`, `/v1/incidents` and `/v1/history`; the `ui` and `public` listeners and
   `/watchdog`; per-consumer tokens.
2. **Homelab deploy in shadow.** Add the `ReadWriteOncePod` Longhorn volume and set
   `mode: shadow` with the retuned policies for the existing collections, and `modes.doh:
   shadow`. Set `checks.hosts` to `intervalSeconds: 300` (from 600), `collectionTimeoutSeconds:
   120` and `maxSampleAgeSeconds: 900` (at least 540 under the existing validation), so the
   `hosts` policy's 15 minutes holds.
   - Verify the ledger import (entry counts match).
   - Remove `argus-state` from the chart, with its `ignoreDifferences` rule and RBAC, and confirm
     that reconciled.
   - Then delete the live ConfigMap in an approved step.
   - Measure the downtime of a rollout (detach and attach of the `ReadWriteOncePod` volume) and of
     a powered-off-node drill. If rollouts exceed about a minute, the UptimeRobot monitor confirms
     over two polls, so nightly edge rollouts don't email.
3. **Telegram (owner).** Create the Argus bot, add it to the chat, and store its token and chat ID
   in `selfhosted/argus/cluster-1`. The "notifier configured" message must arrive, and the
   `notifier_chat` check must be green, before the watchdog is published.
4. **Watchers.**
   - Publish `argus.noqer.com/watchdog`. That needs:
     - a Gatehouse host entry, and `files/backend-ports.cluster-1.json` regenerated with
       `generate_backend_ports.py`;
     - an HTTPRoute and ListenerSet whose external-dns target is `cluster-1.noqer.com`;
     - a `proxyDomains` entry in `apps/cloudflared/values.yaml`, as `gatus` has;
     - a Technitium LAN record.

     Then the owner adds an UptimeRobot monitor for Argus.
   - Install the vmalert rules: Argus absent and down, `ArgusNotifierFailing`, the self-test rule.
   - Prove each path in bounded windows:
     - Scale Argus to zero: UptimeRobot and vmalert both fire, then resolve.
     - Point Argus at an invalid chat ID for at least 20 minutes (detection, vmalert's 10-minute
       `for`, Alertmanager's grouping): `/watchdog` and `ArgusNotifierFailing` both fire, then
       resolve after the fix.
5. **Freeze the Gatus baseline.** Before anything is removed from Gatus, record the rendered
   Gatus configuration with its source revision and value-file list. The port script classifies
   every key of this baseline once: ported, moved to vmalert, or replaced. Milestone 2 generates
   from it, since the relays and possibly the log checks will be gone from the live render by
   then. It also reads the live render and fails on any key the baseline lacks, and a homelab
   test fails on a Gatus config change without a mapping entry, so a check added after the
   freeze can't slip through.
6. **Status page.** Detach the live Gatus `status` route and move `status.noqer.com` to the Argus
   UI (*Status page, watchdog and API consumers*). The Argus route gets its own frps-target
   ListenerSet, since `status.noqer.com` sits on `gatus-frps` today. Then set `statusURL`.
7. **Shadow, 1 day.** Compare Argus's would-send log with the pages Gatus sends for the same
   collections. Make deliberate failures: cordon a node briefly, suspend a CronJob. Weekly
   thresholds (PBS weekly groups at 698,400 s) and the Sunday window are proven by fixtures, not
   observation.
8. **Cutover.**
   - Set `mode: on` for the collections. The promotion message lists incidents already firing,
     and the delivery test's firing and resolved messages must both arrive.
   - In the next push, silence Gatus's paging relays: the aggregates and the `argus` gate get
     `alerts: []`; they aren't removed. homelab-watch reads every Gatus endpoint and suite, and only
     pgBackRest and hosts have per-item relays. Removing the aggregates would hide PVC usage,
     certificates, PKI, External Secrets, Longhorn, PBS, CronJobs, nodes, Postgres and Argo CD
     from it until milestone 2. DoH stays relayed and paging from Gatus until milestone 2, still
     behind both gates. The silenced relays are removed with the SDash and skills switch
     (step 13).
   - In the same step, a Semaphore run of the vmalert role drops the rules covered at milestone
     1's cutover (*One owner per signal*).
   - Rollback reverses the order: revert that one-line silencing and the vmalert rules and confirm
     they reconciled, then set Argus's collections back to `shadow`.

### Milestone 2: probes and Gatus retirement

9. **Probe release.** The probe kinds, the `upstreams` collection and the `pipeline` group, all
   disabled by default.
10. **Homelab wiring, in shadow with the retuned policies.**
   - Generate the probe groups and the mapping file from the frozen baseline (step 5).
   - Set `internet` to `shadow` alongside `probes/*` in `alerting.modes`.
   - Add the route-coverage test with its 3 new probes and 8 exemptions.
   - Add the Argus identity with exact-path constraints, the OAuth subject, the CA mount and the
     network grants, alongside Gatus's.
   - Set up the vmauth read proxy on CT 116, the `Watchdog` and `WatchdogLogs` rules with their
     null receiver, and the Grafana dashboard.
   - Move the log checks to vmalert-logs, if that hasn't already happened.
   - Add Argus's user agent to GoAccess's agent list (`apps/goaccess/values.yaml`,
     `tests/browsers.expected`), since the probes start sending it in this step.
11. **Shadow, 1 day.**
   - **Execution counts.** Compare execution counters, not gauges: `gatus_results_total` and
     `gatus_suite_results_total` against `argus_item_samples_total`, in 5-minute buckets, for
     every pair whose Gatus side is still active. Completeness is checked against the frozen
     baseline, not the live render. Report every unmapped, unsampled or one-sided pair.
   - **Suites.** A Gatus suite fails when a gate step or its subject fails. Compare that with the
     Argus gates and subject, and compare subject results on their own only for windows where all
     gates passed.
   - **Incidents.** Verdicts must agree. Page times differ on purpose, so incidents are compared
     by occurrence, not timing.
   - **Deliberate failures.** At least one per probe kind, in bounded windows: scale whoami to
     zero, point a test DNS record at a wrong address, present an unknown SSH host key, stop
     vmalert-logs.
12. **Cutover.**
    - Set the probe groups, `internet`, `upstreams` and `doh` to `on` in `alerting.modes`. DoH's
      `cloudflare` gate pages from now on. `/v1/checks` reports each scope's effective mode, and
      all of them must read `on` before Gatus is silenced. The delivery test must deliver its
      firing and resolved messages.
    - In the next push, set every Gatus alert to `[]` and confirm it reconciled. The consumers move
      and retirement follow without an overlap period. In the same step, a Semaphore run drops
      `VictoriaLogsDown` from vmalert (*One owner per signal*).
    - Until the first retirement step, rollback is reverting that Gatus push and confirming it
      reconciled, then setting the probe scopes, `internet` and `doh` back to `shadow`.
13. **Consumers.**
    - SDash adapter release, its values, service tile and egress;
    - the two skills;
    - the silenced Gatus relays removed with the SDash and skills switch.
14. **Retire Gatus**, following `docs/application-retirement.md`, one approved step at a time:
    1. Set `autoSync: false` for Gatus and confirm the Application has no automated sync policy.
    2. Remove the membership and confirm the ApplicationSet retained the Application, then delete
       it with `argocd app delete --cascade=false`. Generated Applications carry
       `resources-finalizer.argocd.argoproj.io`, so a plain delete would cascade.
    3. In separately approved steps, delete the live workload objects and, as its own destructive
       step, the PostgresCluster together with its pgBackRest backups in the
       `noqer-postgres-gatus` buckets, then the buckets themselves
       (`terraform/backblaze/b2_bucket_noqer-postgres-gatus.tf` and its output in
       `terraform/backblaze/outputs.tf`, `terraform/rustfs/buckets.tf`),
       and finally the namespace. As the runbook requires, record what is removed before each
       destructive delete. Nothing in them is needed: VictoriaMetrics keeps 60 days of Gatus's
       metrics.
    4. Remove `gatus` from Argus's inventories in the same push as the *live* deletion, not when
       the Git change lands, because `Prune=false` keeps the objects running. That covers the
       pgBackRest and Postgres inventories and the three `gatus` certificates in
       `checks.pki.expectedCertificates`. Otherwise Argus pages `inventory: missing`.
    5. Remove Gatus's grants:
       - the `gatus-cluster-1` identity from `libs/mtls-policy` first, then, once those
         RoutePolicies have reconciled, from the Gatehouse host lists, and its mtls-pki
         deliveries (*Rollout notes*, 5);
       - `oauth2:client:gatus-monitor` from all 16 Authelia rules that name it, 12 of them for
         hosts no Gatus check sends a bearer to, and its client. Argus is added only to the four
         machine-probe rules;
       - rename the `gatus-bearer` forwardAuth class, the `/api/authz/gatus` endpoint, and the
         `gatus-machine` endpoint behind the `machine-bearer` class;
       - the SDash egress peer to Gatus (`apps/sdash/values.cluster-1.yaml`);
       - the `kube-api-health` objects;
       - the `gatus` peers from the NetworkPolicies and the network-baseline, trust-manager and
         reloader lists;
       - Argus's own ingress from Gatus (`platform/argus/values.yaml`), and the `gatus`
         destination in `platform/argus/argocd/project.yaml` with the Role Argus renders there;
       - the `default` API token, which is the `argus-monitor` key Gatus shares, revoked and
         rotated.
    6. Remove the `gatus.noqer.com` Technitium record (`terraform/technitium/dns.tf`, a Terraform
       apply) and its Gatehouse host entry. The owner deletes the Gatus UptimeRobot monitor.
    7. Move the Alertmanager bot token and chat ID to their own SOPS document and re-point the
       `alertmanager` role (a Semaphore run) before deleting the `gatus` document.
    8. Update the tests that reference Gatus:
       `tests/gitops/test_gitops_{approver_policy,cronjob_coverage,postgres_names}.py`,
       `libs/mtls-policy`, `platform/{mtls-pki,gatehouse}` and the app tests that `grep -rl gatus`
       lists. Remove Gatus's Renovate groups (`renovate.json`), and `gatus-.*` from the Grafana
       `homelab-ingress.json` dashboard's service regex. Update the docs as well:
       `docs/{bootstrap-plan.json,bootstrap-dependencies.md,network-dependency-graph.md}`.
    9. Archive the `zekihan/gatus` fork.

## Review log

**Owner decisions (2026-11-30)**, all as proposed:
1. **Telegram:** a separate bot for Argus, not a reused Gatus bot → *Security*.
2. **Log-derived checks:** they go to `vmalert-logs` on CT 116. A `logs` collection in Argus was
   rejected → *Not in Argus*.
3. **vmalert duplicates:** dropped once Argus pages natively. A delayed backstop was rejected
   because it doubles messages in long incidents → *One owner per signal*. Refined in round 1 and
   on 2026-12-01: rules Argus doesn't cover stay in vmalert.
4. **Watchdog:** it is served on a new hostname, `argus.noqer.com/watchdog`, not under
   `gatus.noqer.com` → *Status page, watchdog and API consumers*.
5. **Silences:** the Git `mute` list is enough for the first cut; `POST /v1/silences` stays a
   later option → *Maintenance windows and mutes*.
6. **Upstreams:** a quiet `stale` result with weekly reminders was added → *Upstreams*,
   *Policies*.

**Round 1 (GPT-6.2 Sol 4/10, GPT-6.2 Astra 5/10)**, all accepted. The two reviews were
independent and overlapped on most points:
1. Rollout couldn't page: `notify: none` everywhere, the bot created after the test page, and the
   watchers installed after Gatus went silent → shadow uses real policies, the bot and the
   watchers come before cutover, and cutover needs a received firing and resolved message.
2. A restart or an Argo re-apply could lose a page, and ConfigMap writes during an API outage could
   block the `apiserver` page → incidents with separate delivery state, an at-least-once outbox,
   send-before-persist when writes fail, and alert state outside Argo. *(The ConfigMap store is
   superseded by the SQLite store, owner decision 2026-12-01.)*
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
   the unauthenticated UI → per-item freshness with a startup grace, store health, a separate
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
    directly, and kept no notification record → counters, suites as gates plus subject, a
    completeness report, the incident log and the store's notification log. *(The 7-day shadow
    is superseded by a 1-day shadow, owner decision 2026-12-01.)*
15. Retirement skipped the runbook (auto-sync, non-cascading delete), the three expected Gatus
    certificates, live-versus-Git inventory timing, the Technitium record, and a rollback order →
    retirement rewritten. *(The rollback week is superseded by no overlap, owner decision
    2026-12-01.)*
16. RDAP status values use spaces (`client hold`), not EPP spellings → RDAP values, `ldhName` check,
    normalised nameservers, a missing expiry fails.
17. SSH pins: the generator only selects the hosts check's addresses, and the client must stop
    before authentication → generator extended to `[host]:port`, a sentinel callback.
18. SDash would double-count `/v1/checks` routes or need one history call per item; its service
    tile and egress were missed → `/v1/summary` with coverage, and the tile and egress moved.
19. The edge-compatibility check can't exercise a candidate chart's new files, mounts, Services and
    RBAC → a second check renders the candidate chart with everything enabled.

**Owner decisions (2026-12-01, design interview):**
1. **Milestones:** two. Milestone 1 makes Argus page for its own collections and removes Gatus's
   paging relays; milestone 2 adds probes and retires Gatus → *Rollout*.
2. **Release channel:** Argus stays on nightly edge images, guarded by a self-test and a weekly
   test message → *Watching the watchers*.
3. **Topology:** one Deployment → *Decisions*.
4. **Channels:** Telegram only; no email fallback → *Decisions*.
5. **Status page:** built into Argus, with Grafana for the long view → *Status page*.
6. **Alert unit:** one incident per collection for Argus's collections, with quiet updates when an
   item joins an open incident → *Alert unit*.
7. **Uncovered vmalert rules:** `LonghornBackupFailed` and `PvcFillingUp` stay in vmalert
   permanently → *One owner per signal*.
8. **Route coverage:** a homelab CI test instead of a runtime Argus check; four hostnames get
   probes and seven are exempted with reasons → *Route coverage*. *(Amended in round 2.10 to three
   probes and eight exemptions: `gatehouse-ready-cluster-1` turned out to be pod-local.)*
9. **History:** SQLite on a Longhorn volume, 7 days, holding history, the notification log,
   incidents, the outbox and the pgBackRest ledger; `modernc.org/sqlite`; no volume backups;
   Argus may not start while its volume can't attach. This supersedes design.md's ConfigMap state
   → *Store*.
10. **Ledger migration:** import once from `argus-state`, then delete the ConfigMap; a volume loss
    may leave a few repositories red for up to a day → *Store*.
11. **Timings:** retuned during the migration, per the policy table → *Policies*.
12. **Shadow and rollback:** 1 day of shadow per milestone, no overlap period after cutover →
    *Rollout*.
13. **mTLS:** the Argus identity is constrained to the exact paths it probes → *Security*.
14. **Gatus database:** deleted with its backups at retirement → *Rollout*.
15. **Defaults the owner accepted:**
    - daily reminders (weekly for `stale`);
    - the weekly test message on Mondays at 06:00 UTC;
    - the Sunday 03:25–03:50 UTC maintenance window for everything;
    - a 2 GiB volume pruned hourly;
    - a closed loopback port for the self-test;
    - `argus once -state` for a copied database *(amended in round 2.8: a ledger file from
      `/v1/store/ledger`)*.

**Round 2 (GPT-6.2 Sol, xhigh, 4/10)**, all accepted:
1. One global `alerting.mode` couldn't shadow milestone 2's probes while milestone 1's collections
   page; `apiserver` had no policy; DoH needed a gate that only exists in milestone 2 →
   per-scope `alerting.modes`, policies for the built-in gates, DoH relayed by Gatus until
   milestone 2.
2. vmauth matches paths, not methods, and Alertmanager's `/api/v2/alerts` both reads and writes;
   vmauth also serves its own endpoints on the proxy listener → the proxy forwards only
   VictoriaMetrics' `/api/v1/query` and `/health`, internal endpoints on loopback, and every
   Alertmanager and vmalert signal comes from series in VictoriaMetrics.
3. Argus's `robustness` covers only the backup inventory (24 live claims are outside it), and
   `CertificateExpired` pages in 5 minutes on a dimension Argus shares with "expires soon" →
   `LonghornVolumeDegraded`, `LonghornVolumeFaulted` and `CertificateExpired` stay in vmalert,
   and Argus's `robustness` is `notify: none`. This applies owner decision 3's refinement; the
   decision stands.
4. Cutover needed a real production failure while Gatus could still page, and auto-sync made push
   order matter → a synthetic delivery test, reconciliation checks between pushes, rollback in
   reverse order. Owner decision 12 is read as "no rollback week"; a few minutes of duplicates
   between two pushes remain preferred to a gap.
5. Shadow rows could be replayed, and promotion marked incidents delivered before the message was
   accepted → shadow records never enter the outbox, delivery follows the acknowledgement of the
   part carrying each incident, and the memory fallback is best effort.
6. A stalled collector couldn't advance a sample-only window; a page-level dimension could borrow
   a quiet one's matured window; an attempt straddling a gate's recovery counted → a timed
   `stale` transition, severity from matured dimensions only, healthy gate generations.
7. A same-origin redirect could carry an OAuth or service-account token off its exact path;
   Gatehouse needs its own `identityConstraints` → `auth` probes never follow redirects, and both
   renderers carry the constraints, with `whoami-mtls` the one recorded exception.
8. `Recreate` plus `ReadWriteOnce` doesn't guarantee one writer, durability wasn't specified, and
   copying `argus.db` alone can miss WAL transactions → `ReadWriteOncePod`, `synchronous=FULL`,
   bounded reads, `/v1/store/ledger` for `argus once`, and the ConfigMap deleted only after the
   chart change reconciles.
9. A restored `firing` self-test incident could mask a broken evaluator, and `getChat` doesn't
   prove posting rights. This challenged owner decision 15 (closed-port self-test) → kept, and
   made to cycle through firing and resolution in process-local state; chat health adds
   `getChatMember` and a real send within 8 days.
10. `gatehouse-ready-cluster-1` is a pod-local route on port 8447 with no DNS record, already
    exercised by the kubelet; the Gatehouse session checks can get a plain-text `401`; Gatus's own
    health checks had no disposition → that hostname is exempted instead of probed (it was offered
    to the owner as a "readiness host", which was inaccurate), `exists: false` holds for non-JSON
    bodies, and the converter must classify every Gatus check.
11. With `Prune=false` the old `gatus/status` route stays live; SDash's tile uses its own health
    client; the ops job can't tell a fresh flap from an old one → an explicit route detach, the
    tile pointed at the UI listener's `/healthz`, `lastFailureAt` and `failures24h` in
    `/v1/summary`.
12. Four probe workers can't sustain the one-minute cohort under timeouts → a coalescing queue, 16
    workers plus reserved gate capacity, slower sampling of suppressed dependents, a mass-timeout
    test.
13. The etcd rule left two numeric columns, so one failing member fired two alerts → each
    expression ends with one numeric column.

**Round 3 (Grok 4.7, xhigh, 6/10)**, all accepted:
1. The Sunday maintenance window could swallow a self-test cycle and take `/watchdog` down weekly,
   and "the state its phase demands" was ambiguous. This challenged owner decisions 15 and
   2026-12-01's Sunday window → both kept: the self-test is exempt from maintenance and mutes, and
   the watchdog requires a firing and a resolution within 45 minutes.
2. Dependents slowed to five intervals behind a failing gate broke the watchdog's freshness bound
   and would turn `stale`, then storm on recovery → freshness and `stale` use the effective
   interval, suppressed dependents are exempt from the watchdog, and they return to their interval
   at once on recovery.
3. In shadow nothing is sent, so the "real send within 8 days" signal kept the newly published
   watchdog down for the whole shadow day → a setup message on new credentials and the weekly
   message are sent in every mode, and the signal is pending until the first real send.
4. A 10-minute invalid-chat test can't outlast detection, `for: 10m` and grouping → held for at
   least 20 minutes.
5. Milestone 1's `mode: on` would page DoH without its `cloudflare` gate while Gatus still relays
   it → `modes.doh: shadow` until milestone 2.
6. The vmalert rules Argus already covers would double-page from milestone 1 until step 12 → each
   is dropped in the push where Argus starts paging that signal.
7. `LonghornBackupStale` was in neither list → dropped at milestone 1; it covers exactly the 21
   `expectedPVCs`, and Argus's inventory pages any other backup-labelled volume.
8. Gatus's VictoriaLogs `/health` probe would need port 9428, and `VictoriaLogsDown` duplicates the
   `pipeline` probe → replaced by the `up` probe without opening 9428; `VictoriaLogsDown` dropped
   at milestone 2's cutover.
9. Alertmanager has no null route, so the always-firing watchdog rules would page every 4 hours →
   a `null` receiver and first child route, with a test.
10. `control` wasn't a dependency edge, and the two refusal pairs share a URL → `control` names an
    item, and pairs match on URL, resolver and `connectTo`.
11. `ipFamily: 6` was attached to the AAAA DNS checks, which query IPv4 servers → it goes on the
    HTTP `LAN IPv6` probe, a path Gatus never really tested over IPv6.
12. Messages linked to `status.noqer.com` while it still showed Gatus → the hostname moves in
    milestone 1 before cutover, and `statusURL` is set only then.
13. A crash mid-import left a partial ledger that was never retried → the import and its marker in
    one transaction, and the pgBackRest check waits for it.
14. The hosts check still runs every 600 s, so the `hosts` policy would page at 20 minutes, not 15
    → milestone 1 sets it to 300 s.
15. A URL list can't bind a SAN that differs from the dial host → `serviceAccountTargets` entries
    are `{origin, dial, san, path}`.
16. Stale texts: the status line, owner decision 8's count, and design.md's "ingress only from
    Gatus" → updated.

**Round 4 (Claude Opus 5.5, xhigh, 6/10)**, all accepted:
1. A gate failing one sample in three would keep resetting its dependents' windows without ever
   paging itself, silencing a real outage behind it (likeliest for `apiserver`) → a gate's state
   is its last sample, a `flapping` incident at 3 of 10, and a dependent cap at three times its
   window.
2. vmalert's remote write has never worked (`-remoteWrite.url` already ends in `/api/v1/write`;
   live `ALERTS` is empty with 2,018 errors), so the `ALERTS`-based watchdog probes would stay red
   → the probes use `vmalert_alerts_sent_total`; fixing the flag and its test becomes a milestone 2
   prerequisite. *(Superseded by round 5.9 and 5.10: the fix is a prerequisite of vmalert-logs, and
   the probes use each watchdog's own `ALERTS` series.)*
3. Forward-only migrations with nightly edge images meant a rollback to the previous digest closed
   the store → expand-only migrations with `minReaderVersion`, two-release contractions, a
   pre-migration snapshot, and an N-1 compatibility test. This refines owner decision 2's edge
   channel without changing it.
4. After the ConfigMap's deletion, a fresh volume would wait forever for an import → the import
   runs only while `store.importLedgerFrom` is set, and a 404 is an empty import.
5. One `NOT_FOUND` repository failed the whole upstreams collection → per-alias `found: missing`;
   private entries are never queried.
6. Traefik is retired, and Gatehouse enforces mTLS from two policy sources → the mTLS model,
   egress, ingress and tests are restated for Gatehouse only.
7. A wrapper-rendered probe ConfigMap wouldn't restart Argus → groups and the catalog are values of
   the Argus chart, inside its checksummed config.
8. The self-test needs the probe scheduler and `tcp` kind from milestone 2 → both ship in milestone
   1, enabled only for the self-test.
9. Under TLS 1.3 a refusal can surface as a reset or write error through `http.Transport` → a raw
   `tls.Conn`, an empty certificate from `GetClientCertificate`, and a reset after an observed
   CertificateRequest counted as refusal.
10. The summary and status page would scan 7 days of raw samples on every SDash poll → hourly
    rollups, a 15 s cache.
11. SQLite can't spill to a read-only root, and 128 Mi doesn't fit the new load → `temp_store`
    in memory, batched writes, resources from a load test.
12. Several delivery paths were unspecified → a permanent `400` path, a missed Monday message,
    credential files re-read on rotation, firing on suppression end only for undelivered incidents,
    per-scope modes persisted, and a fresh store counted as a promotion.
13. The upstreams `collection` dimension and the `pipeline` group had no policy → two passes for
    `collection`, `service` for `pipeline`, and the alerting fields shown for existing collections.
14. Staleness had two definitions → each check's configured maximum sample age everywhere, at most
    one synthetic `stale` sample per interval.
15. Gatus's `network: ip4` applies only to ICMP, so Gatus already dials IPv6, and round 3.11's
    premise was wrong → dual-stack `any` default, explicit 6 on the IPv6 probe and 4 on the AAAA DNS
    queries to IPv4 servers.
16. Removing the `argus` gate would break Gatus's DoH relay → the same push drops it from that
    relay. *(Superseded by round 6.5: the gate is silenced, not removed.)*
17. Publishing `argus.noqer.com` and moving `status.noqer.com` need Gatehouse, backend ports, a
    ListenerSet, cloudflared and Technitium entries → listed in milestone 1.
18. vmauth isn't extracted by the `installs` role, the firewall is Proxmox's in Terraform with a
    pod-network ipset, and the metrics ADR assumes one alert path → each stated, with an ADR
    amendment.
19. `TargetDown` would keep paging VictoriaLogs after `VictoriaLogsDown` is dropped, and
    `PveBackupStale` already used Argus's metric → `TargetDown` excludes that job; noted.
20. The NetworkPolicy list was wrong (Syncthing has none; three entries are Gatehouse bearer
    routes), and retirement missed Argus's own Gatus grants, the shared token, the catalog
    scripts, Renovate groups, Terraform buckets, baseline lists and the namespace → corrected.
21. After a node loss, default tolerations kept Argus down over 5 minutes → 30-second tolerations.
22. Nits: the access-control count, bare `known_hosts` hosts on port 22, clock skew for
    `maxAgeSeconds`, Authelia's `requested_audience_mode: implicit`, and two stale design.md lines.

**Round 5 (GPT-6.2 Astra, high, 6/10)**, all accepted:
1. Milestone 2's cutover promoted the probes and upstreams but left `doh` in shadow, so DoH would
   have no paging owner → `doh` is promoted with them, `/v1/checks` reports effective modes, and
   cutover verifies them.
2. Restoring the pre-migration snapshot automatically on rollback could discard committed pages,
   acknowledgements and ledger evidence → the live database is authoritative, N-1 must read and
   write N's schema, a binary below `minReaderVersion` stops without touching the file, and
   restoring a snapshot is an explicit `store.restoreFrom`. This replaces round 4.3's automatic
   restore.
3. Shadow couldn't reproduce resolutions, reminders or escalations, which follow delivery →
   simulated delivery state for shadow transitions only.
4. The dependent cap also fired behind a continuously down gate, fanning out one page per app →
   the cap needs at least two gate recoveries, and it respects maintenance and mutes.
5. A listener with optional client authentication that closes after an empty certificate would
   pass on EOF → the probe reads before writing so the alert can't be lost, and a bare EOF or reset
   is `inconclusive` and fails. This replaces round 4.9's reset rule.
6. A global "`exists: false` holds for non-JSON" let an HTML fallback pass the header-stripping
   check → `nonJSON: allow` only on the two session checks, and absence checks assert the
   response's shape.
7. Moving `status.noqer.com` in milestone 1 broke Gatus's still-paging `/health` check → the UI
   serves `/health`, and the move completes only when that check is green.
8. ConfigMap keys can't contain `/` → flat `probes-<group>.json` keys, and the chart test validates
   the rendered objects.
9. The second vmalert would collide on port 8880, and its `for` restoration depended on a fix
   scheduled later → its own `127.0.0.1:8881` listener and scrape target, and the remote-write
   fix as its prerequisite.
10. Send counts stay green after a watchdog rule disappears if another alert fires → each
    vmalert's own watchdog `ALERTS` series, with a freshness bound.
11. The weekly PBS threshold pages up to 90 minutes later than `PveBackupStale` → recorded as a
    timing exception with a fixture. The owner's override and one-owner policy stand.
12. Promotion listed stored incidents before fresh samples, and a fresh store has nothing to
    announce → promotion waits for fresh subject and gate samples (bounded), and a fresh store just
    starts in its configured mode. This replaces round 4.12's fresh-store promotion.
13. Milestone 2 couldn't prove completeness from a render that milestone 1 had already changed → a
    frozen baseline before the first removal.
14. Hourly counts can't give `lastFailureAt` or coverage behind a slowed gate → rollups in observed
    and healthy seconds, an `items` table, and `failures24h` defined.
15. A token rotated for the same bot and chat skipped the setup message → a keyed fingerprint of
    the credential contents.
16. "Nothing else there" on CT 116 would drop the hosts check's SSH grant → vmauth is the only new
    destination, with a rendered-policy test.

**Round 6 (Claude Fable 5.2, high, 7/10)**, all accepted:
1. The "persistent for" timers are in memory, and Argus restarted 11 times in 8 days, so the 7-day
   manual Argo CD window would never elapse once `ArgoAppOutOfSync` is dropped. This challenged
   how owner decision 3 applies to that rule → those timers are stored and resume under the same
   rule as incident windows (now at most 10 minutes or two intervals of downtime), superseding
   design.md's in-memory first-seen times.
2. A `notify: none` dimension could hold a collection incident open, and nothing de-escalated, so
   resolutions were never sent and new page-level failures arrived as quiet updates → only
   alerting dimensions count, a de-escalation event, and a louder new item escalates.
3. "3 of the last 10 samples" also matched any ordinary outage, contradicted the gate's policy and
   had no resolution, and `apiserver` has no samples → two failing-to-healthy transitions with no
   open incident, fired at once, resolved after 10 healthy samples; `apiserver` sampled by the
   existing probe.
4. The maintenance section and the Firing rule gave different page times after a window → observed
   state runs through maintenance and mutes, and an undelivered firing incident is sent at the end.
5. Removing Gatus's aggregates in milestone 1 would hide ten collections from homelab-watch until
   milestone 2 → the relays and the `argus` gate are silenced, not removed, and go with the
   consumer switch. Rollback is a one-line revert.
6. Promotion could wait hours for a slow probe, and delivery tests per scope were undefined →
   affected subjects are queued at once, the wait is capped at 120 s, and there is one delivery
   test per restart.
7. The store estimate inverted one-minute and slower items → probes store every sample,
   collection items only changes.
8. A Gatus check added after the baseline freeze would slip past the converter → the live render
   is checked against the baseline, and a homelab test requires a mapping entry for every change.
9. Same-origin redirects could reach paths outside an identity's exact constraints → followed
   chains are recorded and every hop is allowed.
10. Public TCP 22 egress was copied from Gatus but nothing uses it → dropped.
11. Moving `status.noqer.com` also needs the Argus wrapper's own `mtls-policy` entry and
    `mtlsAuthz`, the second identity anchor, and Gatus's identity kept on the host → stated.
12. Retirement missed 15 more `gatus-monitor` Authelia rules, the `gatus-machine` endpoint, the
    SDash egress peer, a Terraform output and a Grafana regex → listed.
13. An unquoted `null` receiver is YAML null and inherits `telegram` → `blackhole`, checked with
    `amtool check-config`.
14. Outbox contents, overflow delivery and permanently rejected parts were under-specified, and an
    older binary could meet an unknown row kind → rows hold rendered text and incident ids;
    collapsed and dropped incidents are marked.
15. The watchdog used three intervals while staleness used the configured maximum age → both use
    `maxSampleAgeSeconds`; milestone 1 states the `hosts` values.
16. A mute glob had no effect on a collection incident → muted items leave the aggregate.
17. `ReadWriteOncePod` is new on this Longhorn, and rollouts now detach and attach → stated, with
    downtime and node-loss measurements and a two-poll UptimeRobot confirmation if needed.
18. Over-engineering: the slower sampling of suppressed dependents and the pre-migration snapshots
    → both cut. Sixteen workers finish a full public timeout inside a minute, and a rollback
    beyond N-1 is a fresh store, as a volume loss already is. This supersedes round 3.2's slowdown
    and round 5.2's `store.restoreFrom`.
19. Stale text: the VictoriaLogs exemption reason, the `argus once -state` default, round 4.2, the
    retirement wording, when the `internet` gate turns on, and when GoAccess learns the agent →
    fixed.
20. Small specifications: refusal alerts per TLS version, the message time zone, private-chat
    health, the self-test's internal expectation, and `mode: off` → stated.

**Rollout notes (2026-12-01)**, from milestone 1 steps 1–6 and milestone 2 steps 9–10:
1. The UptimeRobot plan allows only HEAD monitors, so the `/watchdog` monitor judges by status
   code, not by the `"status":"up"` keyword. `/watchdog` answers HEAD with the same verdict (200
   or 503), and the route serves only that exact path.
2. Milestone 2's shadow started before milestone 1's cutover, because the cutover waited for the
   Telegram bot and the shadow day. Shadow sends nothing, so the order changes no page. The
   built-in `internet` gate followed the global mode and would have paged from milestone 1's
   cutover on; 0.7.1 lets an exact `modes` key name `internet` or `apiserver`, and the homelab
   keeps `internet: shadow` until milestone 2's cutover.
3. The homelab SOPS store (`sops-cluster-secret-store`, a webhook store) ignores
   `remoteRef.property` and returns the whole document. A single field is projected with
   `dataFrom.extract` and a `target.template` with `mergePolicy: Replace`.
4. Argo CD's ApplicationSet restores a live `syncPolicy` change within a second. The watcher
   drills paused auto-sync through `autoSync: false` in Git and restored it the same way.
5. Adding `argus-cluster-1` to RoutePolicies before Gatehouse's host registry knew the identity
   made Gatehouse reject 22 RoutePolicies with `InvalidMTLS`. For about eight minutes 24 mTLS
   routes failed until Gatehouse was synced. A new identity reaches Gatehouse's registry first;
   removing one reverses the order. Retirement step 14.5 removes `gatus-cluster-1` from the
   RoutePolicies and `libs/mtls-policy` first and from Gatehouse's host lists after they have
   reconciled.
6. The step 4 drills passed on every path: Argus scaled to zero fired `/watchdog` (502/503),
   UptimeRobot (3.5 min) and `ArgusAbsent` (6.8 min); an invalid chat ID fired `/watchdog` (36 s),
   UptimeRobot (5 min) and `ArgusNotifierFailing` (12.6 min). All resolved after the fix.

**Rollout notes (2026-12-02)**, from milestone 1 step 8 through milestone 2 step 14:
1. **Shorter shadow (owner decision).** The owner ended both shadow periods early and asked for the
   decisions to rest on the evidence already collected. Milestone 1's final comparison covered
   10:36–21:19 UTC on Dec 1 with no miss, and paging went on at 21:20. Milestone 2's step 11 ran on
   14:45–21:19 UTC without deliberate failures:
   - every mapped pair was sampled in every 5-minute bucket on both sides;
   - Gatus caught nothing Argus missed, and Argus would have paged nothing Gatus stayed quiet on,
     apart from two renamed upstream repositories it correctly flagged;
   - real failures proved only the HTTP status and upstream rename paths. The DNS, TCP/TLS, SSH
     and pipeline kinds saw no outage in the window.

   Milestone 2 paging went on at 21:32.
2. **Fixes found in shadow.**
   - **Longhorn locality (0.7.3):** a `best-effort` Longhorn volume whose only scheduling failure
     is its local replica no longer fails `scheduled`.
   - **Chat checks (0.7.4):** one transient Telegram chat check failure no longer takes
     `/watchdog` down. It had flapped twice on Dec 1, and UptimeRobot saw the 503s both times.
3. **Stacked drafts.** The four cutover drafts were stacked on each other's branches. After the
   squash merges of #512 and #513, #514 and #515 conflicted with `main`. They were rebuilt from
   their own commits as #518 and #519 rather than force-pushed. Stacked drafts need rebuilding
   after each squash merge below them.
4. **SDash.** SDash 4.0.0 replaces the `gatus` section with `argus`, a breaking config change. The
   homelab runs SDash's `edge` image, which Renovate auto-merges, so the new build arrived before
   its wiring. SDash ignores the unknown top-level `gatus` key, so only the widget was empty in the
   meantime. The consumer PR was split into the platform side (#520) and the SDash switch (#521):
   - the platform side covers the `sdash` and `operator` tokens, the `argus-api-ca` bundle and the
     admission policy;
   - one ExternalSecret template projects each named consumer's token.
5. **Retirement findings.**
   - Deleting Gatus's route made ExternalDNS remove the public `gatus.noqer.com` record.
   - Argus doesn't prune, so its reader Role and RoleBinding in `gatus` were deleted live.
   - The `gatus` namespace outlives the workloads until reloader, trust-manager and
     network-baseline stop rendering into it.
   - The RustFS bucket block carries `prevent_destroy` for every bucket. Removing one bucket needed
     an uncommitted local override for that single apply. The homelab's
     `terraform/rustfs/AGENTS.md` now documents that procedure (homelab #538).
6. **After retirement.** The probe groups are no longer generated from the frozen Gatus baseline.
   `platform/argus/values.probes.yaml` is edited directly, and the converter, the baseline and the
   parity mapping are deleted (homelab #539). Two checks that lived in them moved:
   - the Gatehouse route test requires `probe-redirects.yaml` to hold exactly the identity probes
     that follow redirects;
   - the vmalert log rule test checks each rule's firing condition and hold time instead of
     comparing queries with Gatus's.

**Upstream collection shadow findings (0.7.1):** The 100-repository GitHub queries took
9.9–11.5 s and sometimes returned 502. Batches of 25 took 3.4–3.8 s. A Codeberg branch request
took 14.6 s, exceeding the shared 10 s request budget. Use smaller batches and separate
upstream timeouts. The runner exposes an optional next-poll delay so upstreams can back off
and honor GitHub rate limits on its existing serialized poll loop. The collection policy
requires six hours of continuous failure and at least two failed passes so the shorter retry
interval preserves the paging window.

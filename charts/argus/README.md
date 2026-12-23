# argus chart

Installs `oci://ghcr.io/zekihan/charts/argus`: one Argus pod (`Recreate`, a
single replica), its API Service, ServiceAccount, RBAC rendered from the enabled
checks, an optional NetworkPolicy and cert-manager Certificate, the config
ConfigMap, the legacy `argus-state` ledger ConfigMap, and optional SQLite,
alerting, status page and watchdog support.

Every check is disabled by default and receives permissions only when enabled.
`ci/default-values.yaml` shows the required values; `ci/all-checks-values.yaml`
enables every check with an illustrative inventory.

```yaml
accessControl:
  existingSecret: argus-monitor   # key "token": the API bearer token
tls:
  certificate:
    create: true
    issuerRef: {name: selfsigned-ca-issuer}
checks:
  pgbackrest:
    enabled: true
    clusters:
      - {namespace: database, name: database, repos: {repo1: {}, repo2: {maxAgeSeconds: 36000}}}
networkPolicy:
  enabled: true
  apiPeers: [10.43.0.1/32]
  ingressFrom:
    - namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: gatus}}
      podSelector: {matchLabels: {app.kubernetes.io/name: gatus}}
```

| values | default / behaviour |
| --- | --- |
| `image.repository`, `tag`, `digest` | GHCR; tag defaults to appVersion; digest takes precedence |
| `accessControl.existingSecret`, `secretKey` | legacy source of the `default` API bearer token; the key defaults to `token` |
| `accessControl.tokens` | extra API bearer tokens as `{name, existingSecret, secretKey}`; names are `default`, `operator` and `sdash`. An explicit `default` takes precedence over the legacy source. |
| `tls.enabled`, `existingSecret` | native TLS on 8443 from a Secret with `tls.crt`/`tls.key`, re-read when it changes |
| `tls.certificate.create`, `issuerRef`, `dnsNames` | optional cert-manager Certificate `<fullname>-tls`; DNS names default to the Service names |
| `ssh.existingSecret`, `secretKey`, `knownHosts` | the hosts check's private key and reviewed known_hosts; required only with `checks.hosts` |
| `pbs.existingSecret`, `secretKey`, `ca` | the PBS API token (`user@realm!tokenid:secret`) and an optional PEM CA; required only with `checks.pbs`. `checks.pbs.fingerprint` or `pbs.ca` pins the server certificate |
| `truenas.existingSecret`, `secretKey`, `caBundle.existingConfigMap`, `caBundle.key` | the TrueNAS API key (`api_key`) of a user whose privilege needs only the `CLOUD_SYNC_READ`, `POOL_READ`, `SNAPSHOT_TASK_READ` and `REPLICATION_TASK_READ` roles, and an optional ConfigMap holding the CA of the TrueNAS certificate, mounted at `/etc/argus/truenas-ca/ca.crt`; required only with `checks.truenas`. `checks.truenas.fingerprint` or the CA bundle pins the server certificate; `checks.truenas.serverName` names the certificate when `url` is an address |
| `state.configMap.enabled`, `state.configMapName` | true; create the legacy pgBackRest ledger ConfigMap named `argus-state` |
| `state.existingConfigMap` | unset; name of an externally managed ledger ConfigMap in the release namespace, usable when `state.configMap.enabled` is false and SQLite is disabled |
| `store.enabled` | false; enable SQLite and mount its claim at `/data` |
| `store.path`, `store.retentionDays` | `/data/argus.db`, 7 days; the file must be under `/data` in a directory that already exists |
| `store.importLedgerFrom` | null; set to `{}` for a one-time import from `state.configMapName` in the release namespace, or set `namespace` and/or `name` to select another source |
| `store.nodeLossTolerationSeconds` | 30; with SQLite enabled, append `NoExecute` tolerations for `node.kubernetes.io/not-ready` and `node.kubernetes.io/unreachable` after any entries under `tolerations` |
| `store.persistence.size`, `accessModes` | `2Gi`, `[ReadWriteOncePod]`; provision `<fullname>-data` |
| `store.persistence.storageClassName` | unset to use the cluster default; `""` selects storage without a class |
| `store.persistence.existingClaim` | unset; name an existing writable claim in the release namespace to skip PVC creation |
| `store.persistence.annotations`, `labels` | extra metadata for the generated PVC |
| `alerting.mode`, `alerting.modes` | alerting is disabled by default; set `off`, `shadow` or `on` globally or override by scope glob |
| `alerting.source`, `alerting.statusURL` | source label and status page link for notifications |
| `alerting.runbookURL` | page linked from every firing notification, with the collection as its fragment (`probes/core` is `#probes-core`) |
| `alerting.weeklyTest`, `alerting.groupWaitSeconds` | weekly test at Monday 06:00 UTC and a 30-second group wait by default |
| `alerting.policies`, `alerting.maintenance`, `alerting.mute` | tune built-in policies and their dimensions, schedule UTC maintenance, or mute item globs through an RFC3339 timestamp; `maintenance: []` disables the default Sunday window |
| `alerting.telegram.existingSecret`, `botTokenKey`, `chatIDKey` | optional Secret with credentials; keys default to `token` and `chat_id` |
| `ui.enabled` | false; serve the private status page and `/healthz` on `<fullname>-ui:8080`; pod probes use this listener when enabled |
| `public.enabled` | false; serve `/watchdog` on `<fullname>-public:8081`; requires `store.enabled` |
| `config.*` | global poll interval, sample lifetime, request and collection timeouts |
| `config.metricsAddress` | `:9090`, the internal Prometheus listener (`/metrics`); empty disables it; never routed through the ingress |
| `checks.<name>.enabled` | false; remaining keys configure the check |
| `checks.<name>.alert`, `alertUnit`, `dependsOn`, `gate` | built-in policy, `collection` or `item` alert unit, dependency gate names, and the gate provided by this check |
| `probes.groups` | empty by default. Each group supplies `defaults` and `items` |
| `probes.userAgent`, `maxConcurrentProbes`, `resolvers` | HTTP User-Agent, worker count, and separate public DNS and internet gate endpoint lists |
| `probes.identities`, `oauth2` | named client certificate and OAuth client Secret references |
| `probes.serviceAccountTargets`, `caBundle` | exact Kubernetes `/readyz` targets and optional additional CA bundle ConfigMap |
| `checks.upstreams.catalog` | inline repository entries for the upstream check |
| `upstreams.existingSecret`, `secretKey` | GitHub token Secret required for monitored public GitHub entries. The key defaults to `token` |
| `networkPolicy.probeEgress` | additive target and port rules for probe groups and upstreams |
| `checks.ct.domains`, `cloudflareIssuers`, `cloudflareNames`, `acknowledged` | Certificate Transparency: domains searched with their subdomains, the Cloudflare edge rule and reviewed certificate SHA-256s; requires `store.enabled` and `checks.certificates` |
| `checks.ct.keyGraceSeconds`, `maxStalenessSeconds`, `maxPagesPerPoll`, `requestTimeoutSeconds` | 3 h, 4 h, 5 pages and 30 s; `intervalSeconds` defaults to and must be at least 900 |
| `ct.existingSecret`, `secretKey` | optional Cert Spotter API key Secret; the key defaults to `token`. Without it the check polls unauthenticated |
| `networkPolicy.ctEgress` | public HTTPS (IPv4 outside RFC 1918, and `2000::/3`) on TCP 443 for api.certspotter.com, rendered only while `checks.ct` is enabled; set `[]` when `extraEgress` already allows it |
| `serviceAccount.*`, `rbac.create` | dedicated account; RBAC from enabled checks |
| `networkPolicy.*` | ingress TCP 8443 from `ingressFrom`; egress to `apiPeers`, DNS, and TCP to each host (IPv4 addresses are derived, others need `sshPeers`) |
| `networkPolicy.uiIngressFrom`, `publicIngressFrom` | peers for TCP 8080 and 8081 when the respective listener is enabled; empty lists grant no access through this policy |
| `podSecurityContext`, `securityContext` | non-root UID/GID 25120, RuntimeDefault seccomp, read-only root, no capabilities |

## RBAC

| Check | Permission |
| --- | --- |
| nodes | ClusterRole get/list `nodes`, metrics.k8s.io `nodes`; Role list `nodes.longhorn.io` in `longhornNamespace` |
| postgres, pgbackrest | ClusterRole get/list `postgresclusters` (inventory drift) |
| pgbackrest | Role list `jobs`, `cronjobs` in each cluster namespace; get/update the named ledger ConfigMap when SQLite is disabled |
| SQLite ledger import | Role get the named source ConfigMap in its namespace |
| cronjobs | Role list `jobs`, `cronjobs` in each inventory namespace |
| longhorn | Role list `volumes`, `replicas`, `backuptargets`, `systembackups` in the Longhorn namespace |
| certificates | ClusterRole get/list `certificates`, `certificaterequests`, `issuers`, `clusterissuers` |
| pki | ClusterRole get/list `certificates`, `certificaterequests`, and `bundles` when bundles are expected |
| externalsecrets | ClusterRole get/list ExternalSecrets, ClusterExternalSecrets, SecretStores, ClusterSecretStores |
| argocd | Role list `applications` in the Argo CD namespace |
| hosts | none |
| pbs | none (PBS API token from `pbs.existingSecret`; certificate pinned by fingerprint or `pbs.ca`) |
| truenas | none (TrueNAS API key from `truenas.existingSecret`; certificate pinned by fingerprint or the `truenas.caBundle` ConfigMap) |

No rule grants Secrets, pods or `nodes/proxy`. The service-account token is
projected only into the Argus container. Every Role namespace must be a
destination of the Argo CD project that deploys the chart.

## The state ConfigMap under Argo CD

`argus-state` is created once with an empty ledger and carries
`helm.sh/resource-policy: keep` and `argocd.argoproj.io/sync-options:
Prune=false,Delete=false`. Argus then owns its data, so the Application must
ignore it by name, and apply server-side so a 200 KiB ledger fits:

```yaml
ignoreDifferences:
  - kind: ConfigMap
    jqPathExpressions: ['select(.metadata.name == "argus-state") | .data']
syncPolicy:
  syncOptions: [ServerSideApply=true, RespectIgnoreDifferences=true]
```

A bare `.data` rule would also freeze the config ConfigMap.

## Enable SQLite and migrate the ledger

1. Deploy with `store.enabled: true` and `store.importLedgerFrom: {}`. Keep
   `state.configMap.enabled: true` during the import. Set
   `store.persistence.storageClassName` if needed to select a CSI StorageClass
   that supports `ReadWriteOncePod`, such as Longhorn 1.13. Use the same
   access mode on a supplied claim to prevent overlapping writers when a pod
   is replaced. The default pod `fsGroup: 25120` gives the non-root Argus
   process write access on storage that supports volume ownership management.
2. Wait for Argus to log `Store ledger imported` and compare its `entries`
   count with the number of keys in the `entries` object in the ConfigMap's
   `pgbackrest.json` before proceeding.
3. In a subsequent upgrade, set `store.importLedgerFrom: null` and
   `state.configMap.enabled: false`. Remove the Argo CD `ignoreDifferences`
   entry for the ledger in the same change. Confirm the change has reconciled
   before separately deleting the preserved ConfigMap.

## Enable native alerting and status listeners

1. [Enable SQLite and migrate the ledger](#enable-sqlite-and-migrate-the-ledger).
2. Set `alerting.mode: shadow` and keep `alerting.modes.doh: shadow` during the
   milestone 1 rollout. Apply policy overrides and any check-specific alert
   fields. Shadow mode records the incident notifications Argus would send.
3. Create the Argus Telegram bot, add it to the chat, and supply both credentials
   in the existing `argus` Secret. Set `alerting.telegram.existingSecret: argus`
   and the two key overrides if needed. The read-only mount allows credential
   updates to take effect without restarting the pod. If NetworkPolicy is
   enabled, allow Telegram HTTPS egress through `networkPolicy.extraEgress`.
   Verify the notifier's chat check before publishing the watchdog.
4. Enable `ui` and `public`. For release `argus` they create `argus-ui` and
   `argus-public`. Admit Gatehouse to the UI Service through
   `networkPolicy.uiIngressFrom` and the watchdog ingress through
   `networkPolicy.publicIngressFrom`. Protect the unauthenticated UI with the
   private mTLS route. Route public traffic to the watchdog Service.
5. Add a separate Secret and token entry for each API consumer. Keep the legacy
   default Secret or add an explicit `default` entry. Argus reads each token
   file on every request. The `operator` token can read the SQLite ledger at
   `/v1/store/ledger`.

`ci/full-config-values.yaml` enables the complete setup in shadow mode with
example Secret names, check inventory and ingress peers. `make chart-test` checks
the rendered configuration with the local binary. `make container-test` uses
Docker, Helm and Python with `tests/helm/requirements.txt` to validate the same
render with the candidate image and fixture volume contents.

## Configure scheduled probe groups and upstreams

Set `probes.groups.<name>.items` to enable a group. Items inherit group defaults
field by field, including individual expectations. An item list replaces the
corresponding default list. The chart projects each group to
`/config/probes-<name>.json`, and a group change updates the pod checksum.
`serve -check-config` validates every group, reference and dependency before
startup. Argus exposes `/v1/probes/<group>` and `/v1/probes/<group>/<item>`.
Each item evaluates its own incident policy, and SQLite retains every attempt.

- Literal HTTP header values are stored in Git and must never contain real
  credentials. A probe can send a literal `Cookie` alongside `auth`. Literal
  `Authorization` is allowed only without `auth`.
- Set `probes.identities.<name>.existingSecret` for a client certificate. The
  Secret keys default to `tls.crt` and `tls.key`.
- Set `probes.oauth2.<name>.existingSecret`, `tokenURL` and `allowedURLs` for an
  OAuth client. `clientIDKey` and `clientSecretKey` default to `client_id` and
  `client_secret`.
- A service-account probe selects a `probes.serviceAccountTargets` entry with
  `origin`, `dial`, `san` and `path: /readyz`. It uses the pod's existing
  projected token and CA.
- Set `probes.caBundle.existingConfigMap` and optionally `key` for internal
  HTTPS trust. Reference `/etc/argus/probe-ca/ca.crt` from the probe's
  `caFile`.
- For an SSH probe, put its reviewed key in `ssh.knownHosts`. The probe uses
  the mounted file at `/config/known_hosts` by default. The chart requires
  `ssh.knownHosts` for probes using that path, and `serve -check-config` verifies
  each SSH probe's known_hosts file can be parsed.

With NetworkPolicy enabled, put each destination and port pair into
`networkPolicy.probeEgress` as a Kubernetes egress rule containing `to` and
`ports`. Grant TCP 53 to each configured public and internet resolver, the
configured HTTPS destinations and ports, and the vmauth proxy port for the
pipeline group. `ci/full-config-values.yaml` exercises those rules with
documentation addresses and shows HTTP JSON assertions for successful and
empty VictoriaMetrics query results.

Enable `checks.upstreams` and set its `catalog` to monitor repositories.
Upstreams default to one incident per repository. The rendered ConfigMap
contains the catalog and file paths for credentials. Kubernetes mounts the
credential values from the named Secrets. Use `alerting.modes` to stage
`probes/*` and `upstreams` in shadow independently of existing collections.
The built-in gates `internet` and `apiserver` follow `alerting.mode` unless
`alerting.modes` names them exactly. Set `internet: shadow` alongside
`probes/*: shadow` to stage public probes and their gate together. Each
dependent's mode must be at least as quiet as the gates it depends on.

## Certificate Transparency

Enable `checks.ct` with `domains` to poll Cert Spotter for every certificate
issued for those domains and their subdomains. An issuance passes when its key
is one cert-manager requested or holds (the certificates check records these
in the store from CertificateRequests), or when a `cloudflareIssuers` issuer
issued it for names that are all listed in `cloudflareNames` (compared
literally: `*.example.com` is the wildcard name itself, not every host under it). Anything else is an item
of `/v1/ct`, keyed by the certificate's SHA-256, after `keyGraceSeconds`. It
stays failing until it expires or its SHA-256 is listed in `acknowledged`.
The check pages per item through the built-in `ct` policy. A forged
certificate from a Cloudflare issuer for exactly those names is
indistinguishable from Cloudflare's own and is not caught.

## Compatibility

An `edge` image runs against the latest released chart. Every configuration
field added after a release is optional, and Argus CI renders each released
chart's `ci/*-values.yaml` and validates the result with the new binary. A check
whose permissions the released chart does not grant reports
`collection: forbidden` on its own routes; the process keeps serving.

### PVC filesystem usage

Enable `checks.pvcs`, set `storageClasses` and every `expectedNodes` name, and allow TCP 10250 to those nodes with `networkPolicy.extraEgress`. The check discovers all matching claims and optionally monitors `expected` namespace/name pairs from other classes. The default threshold is strictly above 80%; statistics older than 300 seconds, missing statistics, and invalid samples fail closed. Missing measurements retain the same PVC UID’s last valid sample only until its original timestamp expires, bridging brief remount gaps without hiding high usage. An optional `allowUnmounted` namespace/name list covers scheduled workloads: only a successful VolumeAttachment inventory with no attachment for the bound PV allows `n/a` when no fresh measurement exists. A permitted claim with a new attachment has a bounded first-sample grace period, ending `maxStatsAgeSeconds` after the attachment was created. Older attachments require statistics; malformed or future attachment timestamps fail. Fresh high, invalid or future measurements never get this exception. Short jobs may finish before their first kubelet measurement and remain `n/a`; this is not evidence that their usage is low. Raw-block claims report `n/a` for filesystem usage. The chart grants only `get nodes/stats` for the listed nodes, plus node and PVC discovery, and VolumeAttachment reads only when `allowUnmounted` is configured. Empty node or storage-class inventories fail chart rendering before RBAC can be applied. Kubelet serving certificates must verify with the Kubernetes CA and contain the InternalIP SAN. No insecure TLS or nodes/proxy fallback exists.

Enable `checks.doh` with an HTTPS URL, a positive A query name and an expected IPv4 address. The check rejects redirects, unexpected content types, malformed DNS messages, non-NOERROR replies, and responses without the expected address. Set `dnsResolver` to an IP address with port 53 to resolve the HTTPS host through a public resolver; allow that resolver and the HTTPS destination in the network policy. The result is available as `results.answer` on `/v1/doh`.

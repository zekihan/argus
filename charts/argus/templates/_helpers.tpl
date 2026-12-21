{{- define "argus.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- define "argus.fullname" -}}
{{- default .Release.Name .Values.fullnameOverride | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- define "argus.rbacName" -}}
{{- $root := index . 0 -}}
{{- $fullname := include "argus.fullname" $root -}}
{{- $identity := toJson (list $root.Release.Namespace $fullname) -}}
{{- $hash := sha256sum $identity | trunc 16 -}}
{{- $suffix := printf "-%s%s" $hash (index . 1) -}}
{{- $prefixLimit := sub 63 (len $suffix) | int -}}
{{- $prefix := printf "%s-%s" $root.Release.Namespace $fullname | trunc $prefixLimit | trimSuffix "-" -}}
{{- printf "%s%s" $prefix $suffix -}}
{{- end -}}
{{- define "argus.selectorLabels" -}}
app.kubernetes.io/name: {{ include "argus.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}
{{- define "argus.labels" -}}
{{ include "argus.selectorLabels" . }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | quote }}
{{- end -}}
{{- define "argus.serviceAccount" -}}
{{- if .Values.serviceAccount.create -}}
{{- default (include "argus.fullname" .) .Values.serviceAccount.name -}}
{{- else -}}
{{- required "serviceAccount.name is required when create=false" .Values.serviceAccount.name -}}
{{- end -}}
{{- end -}}
{{- define "argus.image" -}}
{{- if .Values.image.digest -}}
{{- printf "%s@%s" .Values.image.repository .Values.image.digest -}}
{{- else -}}
{{- printf "%s:%s" .Values.image.repository (default .Chart.AppVersion .Values.image.tag) -}}
{{- end -}}
{{- end -}}
{{- define "argus.tlsSecret" -}}
{{- if .Values.tls.certificate.create -}}
{{- printf "%s-tls" (include "argus.fullname" .) -}}
{{- else -}}
{{- required "tls.existingSecret must name a Secret with tls.crt and tls.key, or set tls.certificate.create" .Values.tls.existingSecret -}}
{{- end -}}
{{- end -}}
{{- define "argus.scheme" -}}
{{- if .Values.tls.enabled }}HTTPS{{ else }}HTTP{{ end -}}
{{- end -}}

{{- define "argus.ledgerConfigMap" -}}
{{- if .Values.state.configMap.enabled -}}
{{- .Values.state.configMapName -}}
{{- else -}}
{{- .Values.state.existingConfigMap -}}
{{- end -}}
{{- end -}}

{{- define "argus.storeImport" -}}
{{- if and .Values.store.enabled (kindIs "map" .Values.store.importLedgerFrom) -}}
{{- $source := .Values.store.importLedgerFrom -}}
{{- dict "namespace" (default .Release.Namespace $source.namespace) "name" (default .Values.state.configMapName $source.name) | toJson -}}
{{- end -}}
{{- end -}}

{{- define "argus.storeClaim" -}}
{{- default (printf "%s-data" (include "argus.fullname" .)) .Values.store.persistence.existingClaim -}}
{{- end -}}

{{- define "argus.statusPorts" -}}
{{- $ports := dict -}}
{{- if get (.Values.ui | default dict) "enabled" -}}
{{- $_ := set $ports "ui" 8080 -}}
{{- end -}}
{{- if get (.Values.public | default dict) "enabled" -}}
{{- if not .Values.store.enabled -}}
{{- fail "public.enabled requires store.enabled" -}}
{{- end -}}
{{- $_ := set $ports "public" 8081 -}}
{{- end -}}
{{- $ports | toJson -}}
{{- end -}}

{{- define "argus.legacyAuthSecret" -}}
{{- $explicitDefault := false -}}
{{- range .Values.accessControl.tokens -}}
{{- if eq .name "default" -}}
{{- $explicitDefault = true -}}
{{- end -}}
{{- end -}}
{{- if not $explicitDefault -}}
{{- required "accessControl.existingSecret or a named default token is required" .Values.accessControl.existingSecret -}}
{{- end -}}
{{- end -}}

{{- define "argus.consumerTokenDir" -}}
/var/run/argus-consumers/{{ . }}
{{- end -}}

{{/*
argus.config renders the strict JSON configuration: the global timing, the
chart-managed paths, and one section per enabled check.
*/}}
{{- define "argus.config" -}}
{{- $config := deepCopy .Values.config -}}
{{- $_ := set $config "listenAddress" ":8443" -}}
{{- $_ := set $config "tokenFile" "/var/run/argus-auth/token" -}}
{{- range $name, $port := include "argus.statusPorts" . | fromJson -}}
{{- $_ := set $config (printf "%sAddress" $name) (printf ":%d" ($port | int)) -}}
{{- end -}}
{{- with .Values.accessControl.tokens -}}
{{- $tokens := list -}}
{{- $names := dict -}}
{{- range . -}}
{{- if hasKey $names .name -}}
{{- fail (printf "accessControl.tokens has duplicate name %s" .name) -}}
{{- end -}}
{{- $_ := set $names .name true -}}
{{- $tokens = append $tokens (dict "name" .name "file" (printf "%s/token" (include "argus.consumerTokenDir" .name))) -}}
{{- end -}}
{{- $_ := set $config "accessControl" (dict "tokens" $tokens) -}}
{{- end -}}
{{- with .Values.alerting -}}
{{- $alerting := omit . "telegram" -}}
{{- if .telegram -}}
{{- $_ := set $alerting "telegram" (dict "botTokenFile" "/etc/argus/telegram/token" "chatIDFile" "/etc/argus/telegram/chat_id") -}}
{{- end -}}
{{- $_ := set $config "alerting" $alerting -}}
{{- end -}}
{{- if and .Values.state.configMap.enabled .Values.state.existingConfigMap -}}
{{- fail "state.existingConfigMap requires state.configMap.enabled=false" -}}
{{- end -}}
{{- $ledgerConfigMap := include "argus.ledgerConfigMap" . -}}
{{- if $ledgerConfigMap -}}
{{- $_ := set $config "state" (dict "namespace" .Release.Namespace "name" $ledgerConfigMap) -}}
{{- else if and .Values.checks.pgbackrest.enabled (not .Values.store.enabled) -}}
{{- fail "checks.pgbackrest requires state.configMap.enabled, state.existingConfigMap, or store.enabled" -}}
{{- end -}}
{{- if .Values.store.enabled -}}
{{- $store := pick .Values.store "path" "retentionDays" -}}
{{- with include "argus.storeImport" . -}}
{{- $_ := set $store "importLedgerFrom" (fromJson .) -}}
{{- end -}}
{{- $_ := set $config "store" $store -}}
{{- end -}}
{{- if .Values.tls.enabled -}}
{{- $_ := set $config "tls" (dict "certFile" "/var/run/argus-tls/tls.crt" "keyFile" "/var/run/argus-tls/tls.key") -}}
{{- end -}}
{{- with .Values.probes.groups -}}
{{- $_ := set $config "probes" (include "argus.probeConfig" $ | fromJson) -}}
{{- end -}}
{{- $checks := dict -}}
{{- range $name, $section := .Values.checks -}}
{{- if $section.enabled -}}
{{- $copy := omit (deepCopy $section) "enabled" -}}
{{- if eq $name "hosts" -}}
{{- $_ := set $copy "privateKeyFile" "/var/run/argus-ssh/ssh_private_key" -}}
{{- $_ := set $copy "knownHostsFile" "/config/known_hosts" -}}
{{- end -}}
{{- if eq $name "pbs" -}}
{{- $_ := set $copy "tokenFile" "/var/run/argus-pbs/token" -}}
{{- if $.Values.pbs.ca -}}
{{- $_ := set $copy "caFile" "/config/pbs-ca.pem" -}}
{{- end -}}
{{- end -}}
{{- if eq $name "truenas" -}}
{{- $_ := set $copy "apiKeyFile" "/var/run/argus-truenas/api_key" -}}
{{- if $.Values.truenas.caBundle.existingConfigMap -}}
{{- $_ := set $copy "caFile" "/etc/argus/truenas-ca/ca.crt" -}}
{{- end -}}
{{- end -}}
{{- if eq $name "upstreams" -}}
{{- $_ := set $copy "enabled" true -}}
{{- with $.Values.upstreams.existingSecret -}}
{{- $_ := set $copy "githubTokenFile" "/etc/argus/github/token" -}}
{{- end -}}
{{- end -}}
{{- if eq $name "ct" -}}
{{- if not $.Values.store.enabled -}}
{{- fail "checks.ct requires store.enabled" -}}
{{- end -}}
{{- if not $.Values.checks.certificates.enabled -}}
{{- fail "checks.ct requires checks.certificates, which records cert-manager keys" -}}
{{- end -}}
{{- with $.Values.ct.existingSecret -}}
{{- $_ := set $copy "apiTokenFile" "/etc/argus/certspotter/token" -}}
{{- end -}}
{{- end -}}
{{- $_ := set $checks $name $copy -}}
{{- end -}}
{{- end -}}
{{- $_ := set $config "checks" $checks -}}
{{- $config | toPrettyJson -}}
{{- end -}}

{{- define "argus.probeConfig" -}}
{{- $values := .Values.probes -}}
{{- $config := pick $values "userAgent" "maxConcurrentProbes" "resolvers" "serviceAccountTargets" -}}
{{- $files := list -}}
{{- range $name := keys $values.groups | sortAlpha -}}
{{- $files = append $files (printf "/config/probes-%s.json" $name) -}}
{{- end -}}
{{- $_ := set $config "groupFiles" $files -}}
{{- with $values.identities -}}
{{- $identities := dict -}}
{{- range $name := keys . | sortAlpha -}}
{{- $dir := printf "/etc/argus/probe-identities/%s" $name -}}
{{- $_ := set $identities $name (dict "certFile" (printf "%s/tls.crt" $dir) "keyFile" (printf "%s/tls.key" $dir)) -}}
{{- end -}}
{{- $_ := set $config "identities" $identities -}}
{{- end -}}
{{- with $values.oauth2 -}}
{{- $clients := dict -}}
{{- range $name, $values := . -}}
{{- $dir := printf "/etc/argus/probe-oauth/%s" $name -}}
{{- $client := pick $values "tokenURL" "scopes" "allowedURLs" "caFile" -}}
{{- $_ := set $client "clientIDFile" (printf "%s/client_id" $dir) -}}
{{- $_ := set $client "clientSecretFile" (printf "%s/client_secret" $dir) -}}
{{- $_ := set $clients $name $client -}}
{{- end -}}
{{- $_ := set $config "oauth2" $clients -}}
{{- end -}}
{{- $config | toJson -}}
{{- end -}}

{{/*
argus.namespaceRules maps namespace -> apiGroup -> resources for the
namespaced list permissions of the enabled checks, as JSON.
*/}}
{{- define "argus.namespaceRules" -}}
{{- $rules := dict -}}
{{- $checks := .Values.checks -}}
{{- if $checks.pgbackrest.enabled -}}
{{- range $checks.pgbackrest.clusters -}}
{{- include "argus.addRule" (list $rules .namespace "batch" "jobs" "cronjobs") -}}
{{- end -}}
{{- end -}}
{{- if $checks.cronjobs.enabled -}}
{{- range $checks.cronjobs.items -}}
{{- include "argus.addRule" (list $rules .namespace "batch" "jobs" "cronjobs") -}}
{{- end -}}
{{- end -}}
{{- if $checks.longhorn.enabled -}}
{{- include "argus.addRule" (list $rules $checks.longhorn.namespace "longhorn.io" "volumes" "replicas" "backuptargets" "systembackups") -}}
{{- end -}}
{{- if and $checks.nodes.enabled $checks.nodes.longhornNamespace -}}
{{- include "argus.addRule" (list $rules $checks.nodes.longhornNamespace "longhorn.io" "nodes") -}}
{{- end -}}
{{- if $checks.argocd.enabled -}}
{{- include "argus.addRule" (list $rules $checks.argocd.namespace "argoproj.io" "applications") -}}
{{- end -}}
{{- $rules | toJson -}}
{{- end -}}

{{- define "argus.addRule" -}}
{{- $rules := index . 0 -}}
{{- $namespace := required "every inventory entry needs a namespace" (index . 1) -}}
{{- $group := index . 2 -}}
{{- $groups := get $rules $namespace | default dict -}}
{{- $resources := get $groups $group | default list -}}
{{- range (slice . 3) -}}
{{- $resources = append $resources . -}}
{{- end -}}
{{- $_ := set $groups $group ($resources | uniq | sortAlpha) -}}
{{- $_ := set $rules $namespace $groups -}}
{{- end -}}

{{/*
argus.clusterRules maps apiGroup -> resources for the cluster-wide get/list
permissions of the enabled checks, as JSON.
*/}}
{{- define "argus.clusterRules" -}}
{{- $groups := dict -}}
{{- $checks := .Values.checks -}}
{{- if $checks.pvcs.enabled -}}
{{- include "argus.addGroup" (list $groups "" "nodes" "persistentvolumeclaims") -}}
{{- if $checks.pvcs.allowUnmounted -}}
{{- include "argus.addGroup" (list $groups "storage.k8s.io" "volumeattachments") -}}
{{- end -}}
{{- end -}}
{{- if $checks.nodes.enabled -}}
{{- include "argus.addGroup" (list $groups "" "nodes") -}}
{{- if ne (toString $checks.nodes.metrics) "false" -}}
{{- include "argus.addGroup" (list $groups "metrics.k8s.io" "nodes") -}}
{{- end -}}
{{- end -}}
{{- if or $checks.postgres.enabled $checks.pgbackrest.enabled -}}
{{- include "argus.addGroup" (list $groups "postgres-operator.crunchydata.com" "postgresclusters") -}}
{{- end -}}
{{- if $checks.certificates.enabled -}}
{{- include "argus.addGroup" (list $groups "cert-manager.io" "certificates" "certificaterequests" "issuers" "clusterissuers") -}}
{{- end -}}
{{- if $checks.pki.enabled -}}
{{- include "argus.addGroup" (list $groups "cert-manager.io" "certificates" "certificaterequests") -}}
{{- if $checks.pki.expectedBundles -}}
{{- include "argus.addGroup" (list $groups "trust.cert-manager.io" "bundles") -}}
{{- end -}}
{{- end -}}
{{- if $checks.externalsecrets.enabled -}}
{{- include "argus.addGroup" (list $groups "external-secrets.io" "externalsecrets" "clusterexternalsecrets" "secretstores" "clustersecretstores") -}}
{{- end -}}
{{- $groups | toJson -}}
{{- end -}}

{{- define "argus.addGroup" -}}
{{- $groups := index . 0 -}}
{{- $group := index . 1 -}}
{{- $resources := get $groups $group | default list -}}
{{- range (slice . 2) -}}
{{- $resources = append $resources . -}}
{{- end -}}
{{- $_ := set $groups $group ($resources | uniq | sortAlpha) -}}
{{- end -}}

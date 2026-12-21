import copy
import http.server
import json
import os
import subprocess
import sys
import tempfile
import threading
import unittest
from pathlib import Path

import yaml

ROOT = Path(__file__).resolve().parents[2]
CHART = ROOT / "charts/argus"
HELM = os.environ.get("HELM", "helm")
DEFAULTS = CHART / "ci/default-values.yaml"
ALL_CHECKS = CHART / "ci/all-checks-values.yaml"
FULL_CONFIG = CHART / "ci/full-config-values.yaml"
STORE = CHART / "ci/store-values.yaml"
CHECKS = ["doh", "pvcs", "hosts", "nodes", "postgres", "pgbackrest", "longhorn", "cronjobs", "certificates", "pki", "externalsecrets", "argocd", "pbs", "truenas"]


def run(*args, release="argus", namespace="argus"):
    return subprocess.run([HELM, "template", release, str(CHART), "-n", namespace, *args], text=True, capture_output=True)


def render(*args, release="argus", namespace="argus", values=DEFAULTS):
    result = run("-f", str(values), *args, release=release, namespace=namespace)
    if result.returncode != 0:
        raise AssertionError(result.stderr)
    return [d for d in yaml.safe_load_all(result.stdout) if d]


def render_values(values, *args):
    with tempfile.NamedTemporaryFile(mode="w", suffix=".yaml") as f:
        yaml.safe_dump(values, f)
        f.flush()
        return render("-f", f.name, *args)


def all_checks_values():
    return yaml.safe_load(ALL_CHECKS.read_text())


def kind(docs, name):
    return [d for d in docs if d["kind"] == name]


def config_data(docs):
    return next(d["data"] for d in kind(docs, "ConfigMap") if "config.json" in d["data"])


def config_of(docs):
    return json.loads(config_data(docs)["config.json"])


def check_config(config, data=None):
    config = copy.deepcopy(config)
    with tempfile.TemporaryDirectory() as tmp:
        directory = Path(tmp)
        probes = config.get("probes", {})
        if "groupFiles" in probes:
            paths = []
            for path in probes["groupFiles"]:
                source = Path(path)
                assert source.parent == Path("/config")
                target = directory / source.name
                target.write_text(data[source.name])
                paths.append(str(target))
            probes["groupFiles"] = paths
        path = directory / "config.json"
        path.write_text(json.dumps(config))
        result = subprocess.run([str(ROOT / "dist/argus"), "serve", "-config", str(path), "-check-config"],
                                text=True, capture_output=True)
        if result.returncode != 0:
            raise AssertionError(result.stderr)


def pod_of(docs):
    return kind(docs, "Deployment")[0]["spec"]["template"]["spec"]


def check_container_config(image):
    docs = render(values=FULL_CONFIG)
    pod = pod_of(docs)
    container = pod["containers"][0]
    volumes = {volume["name"]: volume for volume in pod["volumes"]}
    config_maps = {cm["metadata"]["name"]: cm["data"] for cm in kind(docs, "ConfigMap")}
    args = ["docker", "run", "--rm", "--network=none", "--read-only",
            "--cap-drop=ALL", "--security-opt=no-new-privileges"]
    with tempfile.TemporaryDirectory() as tmp:
        for mount in container["volumeMounts"]:
            volume = volumes[mount["name"]]
            destination = mount["mountPath"]
            if "persistentVolumeClaim" in volume:
                uid, gid = (pod["securityContext"][key] for key in ("runAsUser", "runAsGroup"))
                args.extend(["--tmpfs", f"{destination}:rw,uid={uid},gid={gid},mode=0770"])
                continue
            if "projected" in volume:
                # Kubelet supplies the API projection, which -check-config does not use.
                continue
            directory = Path(tmp) / volume["name"]
            directory.mkdir(mode=0o755)
            if "configMap" in volume:
                source = volume["configMap"]
                if "items" in source:
                    data = {item["path"]: f"chart-validation-{item['key']}\n" for item in source["items"]}
                else:
                    data = config_maps[source["name"]]
            else:
                data = {item["path"]: f"chart-validation-{volume['name']}-{item['path']}\n"
                        for item in volume["secret"]["items"]}
            for path, content in data.items():
                file = directory / path
                file.write_text(content)
                file.chmod(0o444)
            args.extend(["--mount", f"type=bind,source={directory},target={destination},readonly"])
        subprocess.run([*args, image, *container["args"], "-check-config"], check=True)


def rules(docs):
    out = []
    for role in kind(docs, "ClusterRole") + kind(docs, "Role"):
        for rule in role["rules"]:
            out.append((role["kind"], role["metadata"].get("namespace"), rule))
    return out


def permissions(docs):
    """Every (kind, namespace, group, resource, verb) a render grants."""
    return {(k, ns, rule["apiGroups"][0], resource, verb) for k, ns, rule in rules(docs) for resource in rule["resources"] for verb in rule["verbs"]}


class RecordingAPI(http.server.BaseHTTPRequestHandler):
    """A Kubernetes API that answers every read and records what was asked."""

    requests = []

    def do_GET(self):
        path = self.path.split("?", 1)[0]
        RecordingAPI.requests.append(path)
        if path == "/version":
            body = {"gitVersion": "v1.0.0"}
        elif path.endswith("/configmaps/argus-state"):
            body = {"apiVersion": "v1", "kind": "ConfigMap", "metadata": {"name": "argus-state", "namespace": "argus", "resourceVersion": "1"},
                    "data": {"pgbackrest.json": '{"version":2,"entries":{}}'}}
        else:
            body = {"metadata": {"resourceVersion": "1"}, "items": []}
        data = json.dumps(body).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def log_message(self, *args):
        pass


def granted(docs, path):
    """Whether the rendered RBAC grants the read the binary made at path."""
    parts = path.strip("/").split("/")
    if parts[0] == "api":
        group, rest = "", parts[2:]
    else:
        group, rest = parts[1], parts[3:]
    namespace = None
    if rest[0] == "namespaces" and len(rest) > 2:
        namespace, rest = rest[1], rest[2:]
    resource = rest[0]
    name = rest[1] if len(rest) > 1 else None
    verb = "get" if name else "list"
    for kind_, role_namespace, rule in rules(docs):
        if kind_ == "Role" and role_namespace != namespace:
            continue
        if group in rule["apiGroups"] and resource in rule["resources"] and verb in rule["verbs"]:
            if name and rule.get("resourceNames") and name not in rule["resourceNames"]:
                continue
            return True
    return False


class ChartTests(unittest.TestCase):
    def test_rbac_grants_every_read_the_checks_make(self):
        """Run every Kubernetes check against a recording API with the
        all-checks configuration, then require each read to be granted by
        the chart's rendered RBAC as Argus's own service account."""
        values = all_checks_values()
        values["networkPolicy"]["enabled"] = False
        docs = render_values(values)
        config = config_of(docs)
        server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), RecordingAPI)
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        self.addCleanup(server.server_close)
        self.addCleanup(server.shutdown)
        origin = f"http://127.0.0.1:{server.server_port}"
        with tempfile.NamedTemporaryFile(mode="w", suffix=".json") as f:
            json.dump(config, f)
            f.flush()
            for check in CHECKS:
                if check in ("hosts", "doh", "pbs", "truenas"):
                    continue
                RecordingAPI.requests = []
                subprocess.run([str(ROOT / "dist/argus"), "once", "-config", f.name, "-check", check, "-api-url", origin], capture_output=True)
                paths = [p for p in RecordingAPI.requests if p != "/version"]
                self.assertTrue(paths, check)
                for path in paths:
                    self.assertTrue(granted(docs, path), f"{check} reads {path}, which the chart does not grant")

    def test_security_strategy_probes_and_image(self):
        docs = render()
        deployment = kind(docs, "Deployment")[0]
        self.assertEqual(deployment["spec"]["replicas"], 1)
        self.assertEqual(deployment["spec"]["strategy"]["type"], "Recreate")
        pod = deployment["spec"]["template"]["spec"]
        container = pod["containers"][0]
        self.assertTrue(pod["securityContext"]["runAsNonRoot"])
        self.assertEqual(pod["securityContext"]["runAsUser"], 25120)
        self.assertTrue(container["securityContext"]["readOnlyRootFilesystem"])
        self.assertFalse(container["securityContext"]["allowPrivilegeEscalation"])
        self.assertEqual(container["securityContext"]["capabilities"]["drop"], ["ALL"])
        for probe in ("startupProbe", "readinessProbe", "livenessProbe"):
            self.assertEqual(container[probe]["httpGet"], {"path": "/healthz", "port": "api", "scheme": "HTTPS"})
        self.assertEqual(container["image"], f"ghcr.io/zekihan/argus:{(ROOT / 'VERSION').read_text().strip()}")
        self.assertEqual(container["args"], ["serve", "-config=/config/config.json"])
        service = kind(docs, "Service")[0]
        self.assertEqual(service["spec"]["selector"], deployment["spec"]["selector"]["matchLabels"])
        self.assertEqual(service["spec"]["ports"][0]["name"], "https")
        digest = "sha256:" + "a" * 64
        pod = kind(render("--set", f"image.digest={digest}"), "Deployment")[0]["spec"]["template"]["spec"]
        self.assertTrue(pod["containers"][0]["image"].endswith("@" + digest))

    def test_default_has_no_checks_and_no_permissions(self):
        docs = render()
        self.assertEqual(rules(docs), [])
        self.assertFalse(kind(docs, "ClusterRoleBinding") or kind(docs, "RoleBinding"))
        config = config_of(docs)
        self.assertEqual(config["checks"], {})
        self.assertEqual(config["state"], {"namespace": "argus", "name": "argus-state"})
        for section in ("store", "alerting", "uiAddress", "publicAddress", "accessControl", "probes"):
            self.assertNotIn(section, config)
        self.assertFalse(kind(docs, "PersistentVolumeClaim"))
        self.assertEqual([s["metadata"]["name"] for s in kind(docs, "Service")], ["argus"])
        pod = pod_of(docs)
        self.assertNotIn("tolerations", pod)
        self.assertEqual({port["name"] for port in pod["containers"][0]["ports"]}, {"api", "metrics"})
        self.assertEqual({v["name"] for v in pod["volumes"]}, {"kubernetes-api-access", "config", "api-auth", "tls"})
        self.assertEqual(config["tls"], {"certFile": "/var/run/argus-tls/tls.crt", "keyFile": "/var/run/argus-tls/tls.key"})
        check_config(config)

    def test_all_checks_config_loads_in_the_binary(self):
        docs = render(values=ALL_CHECKS)
        config = config_of(docs)
        self.assertEqual(sorted(config["checks"]), sorted(CHECKS))
        self.assertNotIn("enabled", json.dumps(config))
        self.assertEqual(config["checks"]["hosts"]["privateKeyFile"], "/var/run/argus-ssh/ssh_private_key")
        self.assertEqual(config["checks"]["hosts"]["knownHostsFile"], "/config/known_hosts")
        self.assertEqual(config["checks"]["pbs"]["tokenFile"], "/var/run/argus-pbs/token")
        self.assertNotIn("caFile", config["checks"]["pbs"])
        self.assertEqual(config["checks"]["truenas"]["apiKeyFile"], "/var/run/argus-truenas/api_key")
        self.assertEqual(config["checks"]["truenas"]["caFile"], "/etc/argus/truenas-ca/ca.crt")
        check_config(config)
        known_hosts = next(d for d in kind(docs, "ConfigMap") if "config.json" in d["data"])["data"]["known_hosts"]
        self.assertIn("ssh-ed25519", known_hosts)

    def test_full_config_passes_every_field_through(self):
        values = yaml.safe_load(FULL_CONFIG.read_text())
        docs = render(values=FULL_CONFIG)
        config = config_of(docs)
        check_config(config, config_data(docs))
        for key, value in values["config"].items():
            self.assertEqual(config[key], value)
        self.assertEqual(config["store"], {k: v for k, v in values["store"].items() if k != "enabled"})
        self.assertEqual(config["uiAddress"], ":8080")
        self.assertEqual(config["publicAddress"], ":8081")
        self.assertEqual(config["alerting"], {
            **values["alerting"],
            "telegram": {
                "botTokenFile": "/etc/argus/telegram/token",
                "chatIDFile": "/etc/argus/telegram/chat_id",
            },
        })
        self.assertEqual(config["accessControl"], {"tokens": [
            {"name": "operator", "file": "/var/run/argus-consumers/operator/token"},
            {"name": "sdash", "file": "/var/run/argus-consumers/sdash/token"},
        ]})
        self.assertEqual(config["tokenFile"], "/var/run/argus-auth/token")
        for name, section in values["checks"].items():
            expected = {k: v for k, v in section.items() if k != "enabled"}
            if name == "hosts":
                expected.update(privateKeyFile="/var/run/argus-ssh/ssh_private_key", knownHostsFile="/config/known_hosts")
            if name == "pbs":
                expected.update(tokenFile="/var/run/argus-pbs/token", caFile="/config/pbs-ca.pem")
            if name == "upstreams":
                expected.update(enabled=True, githubTokenFile="/etc/argus/github/token")
            if name == "ct":
                expected.update(apiTokenFile="/etc/argus/certspotter/token")
            if name == "truenas":
                expected.update(apiKeyFile="/var/run/argus-truenas/api_key", caFile="/etc/argus/truenas-ca/ca.crt")
            self.assertEqual(config["checks"][name], expected, name)

    def test_probe_groups_mounts_egress_and_checksum(self):
        values = yaml.safe_load(FULL_CONFIG.read_text())
        docs = render(values=FULL_CONFIG)
        data = config_data(docs)
        config = config_of(docs)
        settings = config["probes"]
        groups = values["probes"]["groups"]
        self.assertEqual(settings["groupFiles"], [f"/config/probes-{name}.json" for name in sorted(groups)])
        for name, group in groups.items():
            self.assertEqual(json.loads(data[f"probes-{name}.json"]), {"name": name, **group})
        self.assertEqual(settings["identities"]["allowed"], {
            "certFile": "/etc/argus/probe-identities/allowed/tls.crt",
            "keyFile": "/etc/argus/probe-identities/allowed/tls.key",
        })
        self.assertEqual(settings["oauth2"]["authelia"]["clientSecretFile"],
                         "/etc/argus/probe-oauth/authelia/client_secret")
        self.assertNotIn("existingSecret", json.dumps(settings))
        self.assertNotIn("argus-upstreams", data["config.json"])
        pod = pod_of(docs)
        volumes = {volume["name"]: volume for volume in pod["volumes"]}
        mounts = {mount["name"]: mount for mount in pod["containers"][0]["volumeMounts"]}
        for name, path, secret in (
            ("probe-identity-allowed", "/etc/argus/probe-identities/allowed", "argus-probe-mtls"),
            ("probe-oauth-authelia", "/etc/argus/probe-oauth/authelia", "argus-probe-oauth"),
            ("github", "/etc/argus/github", "argus-upstreams"),
            ("certspotter", "/etc/argus/certspotter", "argus-certspotter"),
        ):
            self.assertEqual(mounts[name]["mountPath"], path)
            self.assertTrue(mounts[name]["readOnly"])
            self.assertEqual(volumes[name]["secret"]["secretName"], secret)
        self.assertEqual(volumes["probe-ca"]["configMap"],
                         {"name": "postgres-ca", "items": [{"key": "bundle.pem", "path": "ca.crt"}]})
        self.assertEqual(mounts["probe-ca"]["mountPath"], "/etc/argus/probe-ca")
        self.assertIn({"serviceAccountToken": {"path": "token", "expirationSeconds": 3600}},
                      volumes["kubernetes-api-access"]["projected"]["sources"])
        egress = kind(docs, "NetworkPolicy")[0]["spec"]["egress"]
        for rule in values["networkPolicy"]["probeEgress"]:
            self.assertIn(rule, egress)
        self.assertFalse(any(port["port"] in (8428, 9428, 8880, 9093)
                             for rule in egress for port in rule.get("ports", [])))
        def checksum(documents):
            return kind(documents, "Deployment")[0]["spec"]["template"]["metadata"]["annotations"]["checksum/config"]
        groups["pipeline"]["items"][0]["url"] += "?reload=1"
        self.assertNotEqual(checksum(docs), checksum(render_values(values)))
        groups["pipeline"]["items"][0]["misspelled"] = True
        with self.assertRaisesRegex(AssertionError, "misspelled"):
            render_values(values)

    def test_ssh_probe_known_hosts(self):
        values = {"probes": {"groups": {"ssh": {
            "defaults": {"kind": "ssh"},
            "items": [{"name": "bastion", "address": "192.0.2.10:22"}],
        }}}}
        group = values["probes"]["groups"]["ssh"]
        item = group["items"][0]
        with self.assertRaisesRegex(AssertionError, "ssh.knownHosts"):
            render_values(values)

        group["defaults"]["knownHostsFile"] = "/etc/ssh/known_hosts"
        self.assertNotIn("known_hosts", config_data(render_values(values)))
        item["knownHostsFile"] = "/config/known_hosts"
        with self.assertRaisesRegex(AssertionError, "ssh.knownHosts"):
            render_values(values)

        pin = "192.0.2.10 ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
        values["ssh"] = {"knownHosts": pin}
        self.assertEqual(config_data(render_values(values))["known_hosts"].strip(), pin)

        with tempfile.TemporaryDirectory() as tmp:
            pins = Path(tmp) / "known_hosts"
            item["knownHostsFile"] = str(pins)
            docs = render_values(values)
            config, data = config_of(docs), config_data(docs)
            with self.assertRaisesRegex(AssertionError, "SSH known_hosts"):
                check_config(config, data)
            for content in ("", "not a valid host key"):
                pins.write_text(content)
                with self.assertRaisesRegex(AssertionError, "SSH known_hosts"):
                    check_config(config, data)
            pins.write_text(pin + "\n")
            check_config(config, data)

    def test_tcp_probe_contains_expectation(self):
        docs = render_values({"probes": {"groups": {"core": {"items": [{
            "name": "redis", "kind": "tcp", "resolver": "cluster",
            "address": "redis-haproxy.redis.svc.cluster.local:6379",
            "send": "PING\r\n", "expect": {"expectContains": "NOAUTH"},
        }]}}}})
        check_config(config_of(docs), config_data(docs))

    def test_status_listeners_get_separate_services_and_ingress(self):
        docs = render(values=FULL_CONFIG)
        values = yaml.safe_load(FULL_CONFIG.read_text())
        services = {s["metadata"]["name"]: s["spec"] for s in kind(docs, "Service")}
        self.assertEqual(set(services), {"argus", "argus-ui", "argus-public"})
        container = pod_of(docs)["containers"][0]
        ports = {port["name"]: port["containerPort"] for port in container["ports"]}
        ingress = kind(docs, "NetworkPolicy")[0]["spec"]["ingress"]
        self.assertEqual({p["port"] for rule in ingress for p in rule["ports"]}, {8443, 8080, 8081})
        for listener, port in (("ui", 8080), ("public", 8081)):
            self.assertEqual(ports[listener], port)
            self.assertEqual(services[f"argus-{listener}"]["ports"], [
                {"name": "http", "port": port, "targetPort": listener, "protocol": "TCP"},
            ])
            self.assertEqual(services[f"argus-{listener}"]["selector"], services["argus"]["selector"])
            self.assertIn({
                "from": values["networkPolicy"][f"{listener}IngressFrom"],
                "ports": [{"port": port, "protocol": "TCP"}],
            }, ingress)
        for probe in ("startupProbe", "readinessProbe", "livenessProbe"):
            self.assertEqual(container[probe]["httpGet"], {"path": "/healthz", "port": "ui", "scheme": "HTTP"})

        values["ui"]["enabled"] = False
        values["networkPolicy"]["publicIngressFrom"] = []
        docs = render_values(values)
        self.assertNotIn("uiAddress", config_of(docs))
        self.assertEqual({s["metadata"]["name"] for s in kind(docs, "Service")}, {"argus", "argus-public"})
        ingress = kind(docs, "NetworkPolicy")[0]["spec"]["ingress"]
        self.assertEqual(ingress, [{"from": values["networkPolicy"]["ingressFrom"], "ports": [{"port": 8443, "protocol": "TCP"}]}])
        self.assertEqual(pod_of(docs)["containers"][0]["readinessProbe"]["httpGet"]["port"], "api")

    def test_alerting_and_consumer_secret_mounts(self):
        docs = render(values=FULL_CONFIG)
        config = config_of(docs)
        pod = pod_of(docs)
        volumes = {volume["name"]: volume for volume in pod["volumes"]}
        mounts = {mount["name"]: mount for mount in pod["containers"][0]["volumeMounts"]}
        paths = [
            ("api-auth", "chart-validation-only", "token", config["tokenFile"]),
            ("api-auth-operator", "argus-operator", "operator-token", config["accessControl"]["tokens"][0]["file"]),
            ("api-auth-sdash", "argus-sdash", "sdash-token", config["accessControl"]["tokens"][1]["file"]),
            ("telegram", "argus", "telegram_bot_token", config["alerting"]["telegram"]["botTokenFile"]),
            ("telegram", "argus", "telegram_chat_id", config["alerting"]["telegram"]["chatIDFile"]),
        ]
        for name, secret, key, path in paths:
            mount, source = mounts[name], volumes[name]["secret"]
            self.assertTrue(mount["readOnly"])
            self.assertNotIn("subPath", mount)
            self.assertEqual(source["secretName"], secret)
            self.assertEqual(source["defaultMode"], 0o440)
            self.assertIn({"key": key, "path": Path(path).name}, source["items"])
            self.assertEqual(Path(mount["mountPath"]), Path(path).parent)

    def test_explicit_default_replaces_the_legacy_secret(self):
        values = {
            "accessControl": {"tokens": [{"name": "default", "existingSecret": "new-default", "secretKey": "bearer"}]},
            "tls": {"existingSecret": "test-tls"},
        }
        for legacy in ("", "old-default"):
            with self.subTest(legacy=legacy):
                values["accessControl"]["existingSecret"] = legacy
                docs = render_values(values)
                secret_volumes = {v["name"]: v["secret"] for v in pod_of(docs)["volumes"] if "secret" in v}
                self.assertNotIn("api-auth", secret_volumes)
                self.assertEqual(secret_volumes["api-auth-default"]["secretName"], "new-default")
                self.assertTrue(secret_volumes["api-auth-default"]["optional"])
                config = config_of(docs)
                self.assertEqual(config["accessControl"]["tokens"], [
                    {"name": "default", "file": "/var/run/argus-consumers/default/token"},
                ])
                check_config(config)

    def test_status_config_changes_roll_the_pod(self):
        def checksum(docs):
            return kind(docs, "Deployment")[0]["spec"]["template"]["metadata"]["annotations"]["checksum/config"]

        initial = checksum(render(values=FULL_CONFIG))
        for override in ("ui.enabled=false", "public.enabled=false", "alerting.maintenance=[]",
                         "alerting.source=another-cluster", "accessControl.tokens=[]"):
            with self.subTest(override=override):
                self.assertNotEqual(checksum(render("--set-json" if override.endswith("=[]") else "--set",
                                                    override, values=FULL_CONFIG)), initial)
        config = config_of(render("--set-json", "alerting.maintenance=[]", values=FULL_CONFIG))
        self.assertEqual(config["alerting"]["maintenance"], [])

    def test_rbac_matches_the_design(self):
        docs = render(values=ALL_CHECKS)
        cluster = kind(docs, "ClusterRole")[0]["rules"]
        self.assertEqual(
            {(r["apiGroups"][0], res) for r in cluster for res in r["resources"]},
            {
                ("", "nodes"), ("", "persistentvolumeclaims"), ("", "nodes/stats"), ("storage.k8s.io", "volumeattachments"), ("metrics.k8s.io", "nodes"),
                ("postgres-operator.crunchydata.com", "postgresclusters"),
                ("cert-manager.io", "certificates"), ("cert-manager.io", "certificaterequests"),
                ("cert-manager.io", "issuers"), ("cert-manager.io", "clusterissuers"),
                ("trust.cert-manager.io", "bundles"),
                ("external-secrets.io", "externalsecrets"), ("external-secrets.io", "clusterexternalsecrets"),
                ("external-secrets.io", "secretstores"), ("external-secrets.io", "clustersecretstores"),
            },
        )
        self.assertTrue(all(r["verbs"] == ["get", "list"] for r in cluster if r["resources"] != ["nodes/stats"]))
        self.assertIn({"apiGroups": [""], "resources": ["nodes/stats"], "resourceNames": ["worker"], "verbs": ["get"]}, cluster)
        roles = {(r["metadata"]["namespace"], r["metadata"]["name"]): r["rules"] for r in kind(docs, "Role")}
        readers = {ns: {(rule["apiGroups"][0], res) for rule in rs for res in rule["resources"]} for (ns, name), rs in roles.items() if name.endswith("-reader")}
        self.assertEqual(readers, {
            "database": {("batch", "jobs"), ("batch", "cronjobs")},
            "app": {("batch", "jobs"), ("batch", "cronjobs")},
            "longhorn-system": {("longhorn.io", r) for r in ("volumes", "replicas", "nodes", "backuptargets", "systembackups")},
            "argocd": {("argoproj.io", "applications")},
        })
        for (ns, name), rs in roles.items():
            if name.endswith("-reader"):
                self.assertTrue(all(rule["verbs"] == ["list"] for rule in rs))
        state = roles[("argus", "argus-state")]
        self.assertEqual(state, [{"apiGroups": [""], "resources": ["configmaps"], "resourceNames": ["argus-state"], "verbs": ["get", "update"]}])
        for _, _, rule in rules(docs):
            self.assertNotIn("secrets", rule["resources"])
            self.assertNotIn("pods", rule["resources"])
            self.assertNotIn("nodes/proxy", rule["resources"])
            self.assertNotIn("*", rule["resources"] + rule["verbs"])
        bindings = kind(docs, "RoleBinding") + kind(docs, "ClusterRoleBinding")
        self.assertEqual(len(bindings), len(kind(docs, "Role")) + len(kind(docs, "ClusterRole")))
        for binding in bindings:
            self.assertEqual(binding["subjects"], [{"kind": "ServiceAccount", "name": "argus", "namespace": "argus"}])

    def test_a_disabled_check_gets_no_permissions(self):
        everything = permissions(render(values=ALL_CHECKS))
        only = {}
        for check in CHECKS:
            values = all_checks_values()
            values["checks"][check]["enabled"] = False
            docs = render_values(values)
            config = config_of(docs)
            self.assertNotIn(check, config["checks"])
            check_config(config)
            self.assertTrue(permissions(docs) <= everything, check)
            values = copy.deepcopy(all_checks_values())
            for other in CHECKS:
                values["checks"][other]["enabled"] = other == check
            docs = render_values(values)
            only[check] = permissions(docs)
            check_config(config_of(docs))
        # The union of single-check grants is exactly the all-checks grant.
        self.assertEqual(set().union(*only.values()), everything)
        self.assertEqual(only["hosts"], set())
        self.assertEqual(only["pbs"], set())
        self.assertEqual(only["truenas"], set())
        self.assertEqual(only["argocd"], {("Role", "argocd", "argoproj.io", "applications", "list")})
        self.assertEqual({p for p in everything if p[3] == "configmaps"}, {("Role", "argus", "", "configmaps", "get"), ("Role", "argus", "", "configmaps", "update")})
        self.assertTrue({p for p in everything if p[3] == "configmaps"} <= only["pgbackrest"])

    def test_pvc_inventory_required_before_permissions_render(self):
        for values in (
            {"checks": {"pvcs": {"enabled": True}}},
            {"checks": {"pvcs": {"enabled": True, "expectedNodes": ["worker"], "storageClasses": []}}},
            {"rbac": {"create": False}, "checks": {"pvcs": {"enabled": True}}},
        ):
            with self.assertRaises(AssertionError):
                render_values(values)
        values = all_checks_values()
        values["checks"]["pvcs"]["allowUnmounted"] = []
        self.assertFalse(any(p[3] == "volumeattachments" for p in permissions(render_values(values))))

    def test_bundle_rbac_only_when_bundles_are_expected(self):
        values = all_checks_values()
        self.assertTrue(any(p[2] == "trust.cert-manager.io" for p in permissions(render_values(values))))
        values["checks"]["pki"]["expectedBundles"] = []
        docs = render_values(values)
        self.assertFalse(any(p[2] == "trust.cert-manager.io" for p in permissions(docs)))
        self.assertTrue(any(p[3] == "certificaterequests" for p in permissions(docs)))

    def test_state_configmap_is_created_once_and_kept(self):
        docs = render()
        state = next(d for d in kind(docs, "ConfigMap") if d["metadata"]["name"] == "argus-state")
        self.assertEqual(json.loads(state["data"]["pgbackrest.json"]), {"version": 2, "entries": {}})
        self.assertEqual(state["metadata"]["annotations"]["helm.sh/resource-policy"], "keep")
        self.assertEqual(state["metadata"]["annotations"]["argocd.argoproj.io/sync-options"], "Prune=false,Delete=false")

    def test_store_uses_a_writable_single_pod_claim_after_cutover(self):
        docs = render(values=STORE)
        config = config_of(docs)
        self.assertIn("pgbackrest", config["checks"])
        self.assertEqual(config["store"], {"path": "/data/argus.db", "retentionDays": 7})
        self.assertNotIn("state", config)
        check_config(config)
        self.assertEqual([cm["metadata"]["name"] for cm in kind(docs, "ConfigMap")], ["argus-config"])
        self.assertFalse(any(p[3] == "configmaps" for p in permissions(docs)))
        self.assertFalse(any(b["metadata"]["name"] == "argus-state" for b in kind(docs, "RoleBinding")))
        claim, = kind(docs, "PersistentVolumeClaim")
        self.assertEqual(claim["metadata"]["name"], "argus-data")
        self.assertEqual(claim["spec"], {"accessModes": ["ReadWriteOncePod"], "resources": {"requests": {"storage": "2Gi"}}})
        deployment = kind(docs, "Deployment")[0]["spec"]
        self.assertEqual(deployment["replicas"], 1)
        self.assertEqual(deployment["strategy"], {"type": "Recreate"})
        pod = deployment["template"]["spec"]
        self.assertEqual(pod["securityContext"]["fsGroup"], pod["securityContext"]["runAsGroup"])
        self.assertIn({"name": "data", "persistentVolumeClaim": {"claimName": "argus-data"}}, pod["volumes"])
        self.assertIn({"name": "data", "mountPath": "/data"}, pod["containers"][0]["volumeMounts"])
        self.assertEqual(pod["tolerations"], [
            {"key": "node.kubernetes.io/not-ready", "operator": "Exists", "effect": "NoExecute", "tolerationSeconds": 30},
            {"key": "node.kubernetes.io/unreachable", "operator": "Exists", "effect": "NoExecute", "tolerationSeconds": 30},
        ])

    def test_store_persistence_and_toleration_overrides(self):
        extra = {"key": "dedicated", "operator": "Equal", "value": "monitoring", "effect": "NoSchedule"}
        values = {
            "store": {
                "enabled": True, "path": "/data/custom.db", "retentionDays": 14, "nodeLossTolerationSeconds": 45,
                "persistence": {
                    "size": "4Gi", "storageClassName": "longhorn", "accessModes": ["ReadWriteOnce"],
                    "annotations": {"example.com/annotation": "set"}, "labels": {"example.com/label": "set"},
                },
            },
            "tolerations": [extra],
        }
        docs = render_values(values)
        config = config_of(docs)
        self.assertEqual(config["store"], {"path": "/data/custom.db", "retentionDays": 14})
        check_config(config)
        claim, = kind(docs, "PersistentVolumeClaim")
        self.assertEqual(claim["spec"], {
            "accessModes": ["ReadWriteOnce"], "storageClassName": "longhorn", "resources": {"requests": {"storage": "4Gi"}},
        })
        self.assertEqual(claim["metadata"]["annotations"], {"example.com/annotation": "set"})
        self.assertEqual(claim["metadata"]["labels"]["example.com/label"], "set")
        pod = kind(docs, "Deployment")[0]["spec"]["template"]["spec"]
        self.assertEqual(pod["tolerations"][0], extra)
        self.assertEqual([t["tolerationSeconds"] for t in pod["tolerations"][1:]], [45, 45])
        values["store"]["persistence"]["storageClassName"] = ""
        self.assertEqual(kind(render_values(values), "PersistentVolumeClaim")[0]["spec"]["storageClassName"], "")
        values["store"]["persistence"]["existingClaim"] = "existing-data"
        docs = render_values(values)
        self.assertFalse(kind(docs, "PersistentVolumeClaim"))
        pod = kind(docs, "Deployment")[0]["spec"]["template"]["spec"]
        self.assertIn({"name": "data", "persistentVolumeClaim": {"claimName": "existing-data"}}, pod["volumes"])
        values["store"]["enabled"] = False
        pod = kind(render_values(values), "Deployment")[0]["spec"]["template"]["spec"]
        self.assertEqual(pod["tolerations"], [extra])

    def test_store_import_uses_read_only_rbac_for_the_configured_source(self):
        for overrides, source, managed in (
            (("--set", "state.configMapName=legacy", "--set-json", "store.importLedgerFrom={}"),
             {"namespace": "monitoring", "name": "legacy"}, "legacy"),
            (("--set", "state.configMap.enabled=false", "--set", "store.importLedgerFrom.namespace=archive",
              "--set", "store.importLedgerFrom.name=old.ledger"),
             {"namespace": "archive", "name": "old.ledger"}, None),
        ):
            with self.subTest(source=source):
                docs = render("--set", "store.enabled=true", *overrides, namespace="monitoring")
                config = config_of(docs)
                self.assertEqual(config["store"]["importLedgerFrom"], source)
                check_config(config)
                self.assertEqual([cm["metadata"]["name"] for cm in kind(docs, "ConfigMap") if "pgbackrest.json" in cm["data"]],
                                 [managed] if managed else [])
                role, = kind(docs, "Role")
                self.assertEqual(role["metadata"]["namespace"], source["namespace"])
                self.assertEqual(role["rules"], [{"apiGroups": [""], "resources": ["configmaps"],
                                                  "resourceNames": [source["name"]], "verbs": ["get"]}])
                binding, = kind(docs, "RoleBinding")
                self.assertEqual(binding["metadata"]["namespace"], source["namespace"])
                self.assertEqual(binding["roleRef"]["name"], role["metadata"]["name"])
                self.assertEqual(binding["subjects"], [{"kind": "ServiceAccount", "name": "argus", "namespace": "monitoring"}])

    def test_pgbackrest_requires_a_ledger_and_can_use_an_existing_configmap(self):
        disabled = ("--set", "state.configMap.enabled=false")
        for rbac in ("true", "false"):
            result = run("-f", str(ALL_CHECKS), *disabled, "--set", f"rbac.create={rbac}")
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("checks.pgbackrest requires", result.stderr)
        docs = render(*disabled, "--set", "state.existingConfigMap=external-ledger", values=ALL_CHECKS)
        config = config_of(docs)
        self.assertEqual(config["state"], {"namespace": "argus", "name": "external-ledger"})
        check_config(config)
        self.assertEqual([cm["metadata"]["name"] for cm in kind(docs, "ConfigMap")], ["argus-config"])
        ledger_rules = [rule for _, _, rule in rules(docs) if "configmaps" in rule["resources"]]
        self.assertEqual(ledger_rules, [{"apiGroups": [""], "resources": ["configmaps"],
                                         "resourceNames": ["external-ledger"], "verbs": ["get", "update"]}])

    def test_token_projected_only_into_the_argus_container(self):
        docs = render(values=ALL_CHECKS)
        pod = kind(docs, "Deployment")[0]["spec"]["template"]["spec"]
        self.assertFalse(pod["automountServiceAccountToken"])
        self.assertFalse(kind(docs, "ServiceAccount")[0]["automountServiceAccountToken"])
        self.assertEqual([c["name"] for c in pod["containers"]], ["argus"])
        mounts = {m["name"]: m for m in pod["containers"][0]["volumeMounts"]}
        self.assertEqual(mounts["kubernetes-api-access"]["mountPath"], "/var/run/secrets/kubernetes.io/serviceaccount")
        self.assertTrue(all(m["readOnly"] for m in mounts.values()))
        volumes = {v["name"]: v for v in pod["volumes"]}
        sources = volumes["kubernetes-api-access"]["projected"]["sources"]
        self.assertEqual(sources[0]["serviceAccountToken"]["path"], "token")
        self.assertEqual(volumes["api-auth"]["secret"], {"secretName": "chart-validation-only", "defaultMode": 0o440, "items": [{"key": "token", "path": "token"}]})
        self.assertEqual(volumes["tls"]["secret"]["secretName"], "argus-tls")
        self.assertEqual(volumes["ssh"]["secret"]["items"], [{"key": "ssh_private_key", "path": "ssh_private_key"}])
        self.assertEqual(volumes["pbs"]["secret"]["items"], [{"key": "token", "path": "token"}])
        self.assertEqual(volumes["pbs"]["secret"]["secretName"], "argus-pbs")
        self.assertEqual(volumes["truenas"]["secret"], {"secretName": "argus-truenas", "defaultMode": 0o440, "items": [{"key": "api_key", "path": "api_key"}]})
        self.assertEqual(volumes["truenas-ca"]["configMap"], {"name": "device-ca", "items": [{"key": "ca.crt", "path": "ca.crt"}]})
        self.assertEqual(mounts["truenas"]["mountPath"], "/var/run/argus-truenas")
        self.assertEqual(mounts["truenas-ca"]["mountPath"], "/etc/argus/truenas-ca")
        self.assertFalse(kind(docs, "Secret"))
        config = config_of(docs)
        self.assertEqual(config["tokenFile"], mounts["api-auth"]["mountPath"] + "/token")

    def test_optional_certificate(self):
        self.assertFalse(kind(render(), "Certificate"))
        cert = kind(render(values=ALL_CHECKS), "Certificate")[0]["spec"]
        self.assertEqual(cert["secretName"], "argus-tls")
        self.assertEqual(cert["issuerRef"], {"name": "example-ca-issuer", "kind": "ClusterIssuer", "group": "cert-manager.io"})
        self.assertIn("argus.argus.svc", cert["dnsNames"])
        plain = render("--set", "tls.enabled=false")
        container = kind(plain, "Deployment")[0]["spec"]["template"]["spec"]["containers"][0]
        self.assertEqual(container["livenessProbe"]["httpGet"]["scheme"], "HTTP")
        self.assertNotIn("tls", config_of(plain))

    def test_network_policy(self):
        self.assertFalse(kind(render(), "NetworkPolicy"))
        policy = kind(render(values=ALL_CHECKS), "NetworkPolicy")[0]["spec"]
        self.assertEqual(policy["policyTypes"], ["Ingress", "Egress"])
        self.assertEqual(policy["ingress"], [{"from": [{"namespaceSelector": {"matchLabels": {"kubernetes.io/metadata.name": "monitoring"}}}], "ports": [{"port": 8443, "protocol": "TCP"}]}])
        egress = policy["egress"]
        self.assertEqual(egress[0]["to"], [{"ipBlock": {"cidr": "10.43.0.1/32"}}])
        self.assertEqual([p["port"] for p in egress[1]["ports"]], [53, 53])
        self.assertEqual(egress[2:], [
            {"to": [{"ipBlock": {"cidr": "192.0.2.10/32"}}], "ports": [{"port": 22, "protocol": "TCP"}]},
            {"to": [{"ipBlock": {"cidr": "192.0.2.11/32"}}], "ports": [{"port": 2222, "protocol": "TCP"}]},
        ])
        values = all_checks_values()
        values["checks"]["hosts"]["hosts"].append({"name": "named", "address": "host.example.internal"})
        with tempfile.NamedTemporaryFile(mode="w", suffix=".yaml") as f:
            yaml.safe_dump(values, f)
            f.flush()
            result = run("-f", f.name)
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("networkPolicy.sshPeers", result.stderr)
            policy = kind([d for d in yaml.safe_load_all(subprocess.run(
                [HELM, "template", "argus", str(CHART), "-n", "argus", "-f", f.name, "--set", "networkPolicy.sshPeers[0].cidr=198.51.100.0/24", "--set", "networkPolicy.sshPeers[0].port=22"],
                check=True, text=True, capture_output=True).stdout) if d], "NetworkPolicy")[0]["spec"]
            self.assertEqual(policy["egress"][-1]["to"], [{"ipBlock": {"cidr": "198.51.100.0/24"}}])

    def test_ct_needs_store_and_certificates_and_gets_its_own_egress(self):
        values = all_checks_values()
        values["checks"]["ct"] = {"enabled": True, "domains": ["example.com"]}
        no_certificates = copy.deepcopy(values)
        no_certificates["store"] = {"enabled": True}
        no_certificates["checks"]["certificates"]["enabled"] = False
        for candidate, message in (
            (values, "checks.ct requires store.enabled"),
            (no_certificates, "checks.ct requires checks.certificates"),
        ):
            with tempfile.NamedTemporaryFile(mode="w", suffix=".yaml") as f:
                yaml.safe_dump(candidate, f)
                f.flush()
                result = run("-f", f.name)
            self.assertNotEqual(result.returncode, 0, message)
            self.assertIn(message, result.stderr)
        values["store"] = {"enabled": True}
        docs = render_values(values)
        config = config_of(docs)
        self.assertEqual(config["checks"]["ct"], {
            "domains": ["example.com"], "keyGraceSeconds": 10800, "maxStalenessSeconds": 14400,
            "cloudflareIssuers": [], "cloudflareNames": [], "acknowledged": [],
        })
        check_config(config)
        pod = pod_of(docs)
        self.assertNotIn("certspotter", {volume["name"] for volume in pod["volumes"]})
        egress = kind(docs, "NetworkPolicy")[0]["spec"]["egress"]
        public_https = {"to": [{"ipBlock": {"cidr": "0.0.0.0/0", "except": ["10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16"]}},
                               {"ipBlock": {"cidr": "2000::/3"}}],
                        "ports": [{"protocol": "TCP", "port": 443}]}
        self.assertIn(public_https, egress)
        self.assertNotIn(public_https, kind(render(values=ALL_CHECKS), "NetworkPolicy")[0]["spec"]["egress"])
        values["ct"] = {"existingSecret": "argus-certspotter"}
        docs = render_values(values)
        self.assertEqual(config_of(docs)["checks"]["ct"]["apiTokenFile"], "/etc/argus/certspotter/token")
        volumes = {volume["name"]: volume for volume in pod_of(docs)["volumes"]}
        self.assertEqual(volumes["certspotter"]["secret"]["items"], [{"key": "token", "path": "token"}])

    def test_truenas_needs_a_secret_and_a_pin(self):
        base = all_checks_values()
        no_secret = copy.deepcopy(base)
        no_secret["truenas"]["existingSecret"] = ""
        shared = copy.deepcopy(base)
        shared["truenas"]["existingSecret"] = shared["pbs"]["existingSecret"]
        unpinned = copy.deepcopy(base)
        unpinned["truenas"]["caBundle"]["existingConfigMap"] = ""
        bad_key = copy.deepcopy(base)
        bad_key["checks"]["truenas"]["expected"] = ["vm/100"]
        for candidate, message in (
            (no_secret, "truenas.existingSecret must name"),
            (shared, "truenas.existingSecret must differ"),
            (unpinned, "must pin the TrueNAS certificate"),
            (bad_key, "expected"),
        ):
            with tempfile.NamedTemporaryFile(mode="w", suffix=".yaml") as f:
                yaml.safe_dump(candidate, f)
                f.flush()
                result = run("-f", f.name)
            self.assertNotEqual(result.returncode, 0, message)
            self.assertIn(message, result.stderr)
        pinned = copy.deepcopy(unpinned)
        pinned["checks"]["truenas"]["fingerprint"] = "a" * 64
        docs = render_values(pinned)
        config = config_of(docs)
        self.assertNotIn("caFile", config["checks"]["truenas"])
        self.assertNotIn("truenas-ca", {volume["name"] for volume in pod_of(docs)["volumes"]})
        check_config(config)

    def test_required_values_fail_closed(self):
        for args, message in (
            ((), "accessControl.existingSecret"),
            (("--set", "accessControl.existingSecret=x"), "tls.existingSecret"),
            (("-f", str(DEFAULTS), "--set", "checks.hosts.enabled=true", "--set", "checks.hosts.hosts[0].name=a", "--set", "checks.hosts.hosts[0].address=192.0.2.1"), "ssh.knownHosts"),
            (("-f", str(DEFAULTS), "--set", "checks.hosts.enabled=true", "--set", "ssh.knownHosts=x"), "ssh.existingSecret"),
            (("-f", str(DEFAULTS), "--set", "networkPolicy.enabled=true"), "networkPolicy.apiPeers"),
            (("-f", str(DEFAULTS), "--set", "tls.certificate.create=true"), "tls.certificate.issuerRef.name"),
        ):
            result = run(*args)
            self.assertNotEqual(result.returncode, 0, args)
            self.assertIn(message, result.stderr, args)
        for override in ("checks.unknown.enabled=true", "config.unknown=1", "checks.pki.rootSHA256=abc", "image.digest=latest",
                         "checks.cronjobs.itemz[0].name=x", "checks.hosts.hosts[0].adress=x", "checks.argocd.windowSeconds=1",
                         "checks.pgbackrest.clusters[0].namespace=db", "service.port=0",
                         "state.configMap.unknown=true", "store.unknown=true", "store.importLedgerFrom.key=pgbackrest.json",
                         "store.persistence.accessModes[0]=RWOP", "store.path=/data/../db", "store.retentionDays=367"):
            self.assertNotEqual(run("-f", str(DEFAULTS), "--set", override).returncode, 0, override)

    def test_status_values_are_validated(self):
        for setting, override, message in (
            ("--set", "public.enabled=true", "public.enabled requires store.enabled"),
            ("--set", "ui.port=8082", "port"),
            ("--set", "alerting.mode=quiet", "mode"),
            ("--set", "alerting.telegram.chatIDKey=chat_id", "existingSecret"),
            ("--set", "alerting.policies.fast.dimensions.collection.minFailures=0", "minFailures"),
            ("--set", "alerting.policies.fast.notifyLevel=page", "notifyLevel"),
            ("--set", "checks.doh.alertUnit=group", "alertUnit"),
            ("--set", "networkPolicy.uiIngressFrom=gatehouse", "uiIngressFrom"),
            ("--set-json", 'accessControl.tokens=[{"name":"other","existingSecret":"bearer","secretKey":"token"}]', "name"),
            ("--set-json", 'accessControl.tokens=[{"name":"operator","existingSecret":"one","secretKey":"token"},'
             '{"name":"operator","existingSecret":"two","secretKey":"token"}]', "duplicate name operator"),
        ):
            with self.subTest(override=override):
                result = run("-f", str(DEFAULTS), setting, override)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn(message, result.stderr)

    def test_cluster_rbac_names_are_collision_resistant(self):
        first = kind(render(release="c", namespace="a-b", values=ALL_CHECKS), "ClusterRole")[0]
        second = kind(render(release="b-c", namespace="a", values=ALL_CHECKS), "ClusterRole")[0]
        self.assertNotEqual(first["metadata"]["name"], second["metadata"]["name"])
        self.assertLessEqual(len(first["metadata"]["name"]), 63)
        docs = render(values=ALL_CHECKS)
        role, binding = kind(docs, "ClusterRole")[0], kind(docs, "ClusterRoleBinding")[0]
        self.assertEqual(role["metadata"]["name"], binding["roleRef"]["name"])

    def test_reader_rbac_names_are_unique_across_release_namespaces(self):
        names = []
        for namespace in ("argus", "argus-preview"):
            docs = render(namespace=namespace, values=ALL_CHECKS)
            role = next(d for d in kind(docs, "Role") if d["metadata"]["namespace"] == "argocd")
            binding = next(d for d in kind(docs, "RoleBinding") if d["metadata"]["namespace"] == "argocd")
            name = role["metadata"]["name"]
            self.assertEqual(binding["metadata"]["name"], name)
            self.assertEqual(binding["roleRef"]["name"], name)
            self.assertEqual(binding["subjects"], [{"kind": "ServiceAccount", "name": "argus", "namespace": namespace}])
            names.append(name)
        self.assertNotEqual(names[0], names[1])


if __name__ == "__main__":
    if len(sys.argv) == 3 and sys.argv[1] == "--container-config":
        check_container_config(sys.argv[2])
    else:
        unittest.main()

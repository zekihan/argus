package config

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/zekihan/argus/internal/probe"
)

// fieldPaths lists every JSON field path of t: struct fields by name, map
// values under "*", slice elements under "[]".
func fieldPaths(t reflect.Type, prefix string, out map[string]bool) {
	switch t.Kind() { //nolint:exhaustive // default covers scalar kinds.
	case reflect.Pointer, reflect.Slice:
		next := prefix
		if t.Kind() == reflect.Slice {
			next += "[]"
		}
		fieldPaths(t.Elem(), next, out)
	case reflect.Map:
		fieldPaths(t.Elem(), prefix+".*", out)
	case reflect.Struct:
		for f := range t.Fields() {
			if f.Anonymous {
				fieldPaths(f.Type, prefix, out)
				continue
			}
			name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
			if name == "" || name == "-" {
				continue
			}
			out[prefix+"."+name] = true
			fieldPaths(f.Type, prefix+"."+name, out)
		}
	default:
		// Scalar kinds have no JSON fields: nothing to list.
	}
}

// presentPaths lists the field paths a JSON document sets, guided by t.
func presentPaths(t reflect.Type, value any, prefix string, out map[string]bool) {
	switch t.Kind() { //nolint:exhaustive // default covers scalar kinds.
	case reflect.Pointer:
		presentPaths(t.Elem(), value, prefix, out)
	case reflect.Slice:
		items, _ := value.([]any)
		for _, item := range items {
			presentPaths(t.Elem(), item, prefix+"[]", out)
		}
	case reflect.Map:
		object, _ := value.(map[string]any)
		for _, item := range object {
			presentPaths(t.Elem(), item, prefix+".*", out)
		}
	case reflect.Struct:
		object, _ := value.(map[string]any)
		for f := range t.Fields() {
			if f.Anonymous {
				presentPaths(f.Type, value, prefix, out)
				continue
			}
			name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
			if v, ok := object[name]; ok {
				out[prefix+"."+name] = true
				presentPaths(f.Type, v, prefix+"."+name, out)
			}
		}
	default:
		// Scalar kinds have no field paths: nothing to list.
	}
}

type fullChartValues struct {
	Config   map[string]any            `json:"config"`
	Store    map[string]any            `json:"store"`
	Checks   map[string]map[string]any `json:"checks"`
	Alerting map[string]any            `json:"alerting"`
	Probes   fullChartProbeValues      `json:"probes"`
	UI       struct {
		Enabled bool `json:"enabled"`
	} `json:"ui"`
	Public struct {
		Enabled bool `json:"enabled"`
	} `json:"public"`
	AccessControl struct {
		Tokens []struct {
			Name string `json:"name"`
		} `json:"tokens"`
	} `json:"accessControl"`
}

func (v fullChartValues) addStatusConfig(rendered map[string]any) {
	if v.UI.Enabled {
		rendered["uiAddress"] = ":8080"
	}
	if v.Public.Enabled {
		rendered["publicAddress"] = ":8081"
	}
	if len(v.AccessControl.Tokens) > 0 {
		tokens := make([]any, 0, len(v.AccessControl.Tokens))
		for _, token := range v.AccessControl.Tokens {
			tokens = append(tokens, map[string]any{
				"name": token.Name,
				"file": "/var/run/argus-consumers/" + token.Name + "/token",
			})
		}
		rendered["accessControl"] = map[string]any{"tokens": tokens}
	}
	if len(v.Alerting) > 0 {
		if _, ok := v.Alerting["telegram"]; ok {
			v.Alerting["telegram"] = map[string]any{ //nolint:gosec // These are fixture mount paths.
				"botTokenFile": "/etc/argus/telegram/token",
				"chatIDFile":   "/etc/argus/telegram/chat_id",
			}
		}
		rendered["alerting"] = v.Alerting
	}
}

type fullChartProbeValues struct {
	UserAgent             string                        `json:"userAgent"`
	MaxConcurrentProbes   int                           `json:"maxConcurrentProbes"`
	Resolvers             ProbeResolvers                `json:"resolvers"`
	ServiceAccountTargets []probe.ServiceAccountTarget  `json:"serviceAccountTargets"`
	Groups                map[string]map[string]any     `json:"groups"`
	Identities            map[string]any                `json:"identities"`
	OAuth2                map[string]probe.OAuth2Config `json:"oauth2"`
}

func (v fullChartProbeValues) config(t *testing.T) Probes {
	t.Helper()
	out := Probes{
		UserAgent: v.UserAgent, MaxConcurrentProbes: v.MaxConcurrentProbes,
		Resolvers: v.Resolvers, ServiceAccountTargets: v.ServiceAccountTargets,
		GroupFiles: make([]string, 0, len(v.Groups)),
		Identities: make(map[string]probe.IdentityFiles, len(v.Identities)),
		OAuth2:     make(map[string]probe.OAuth2Config, len(v.OAuth2)),
	}
	dir := t.TempDir()
	for name, group := range v.Groups {
		group["name"] = name
		data, err := json.Marshal(group)
		if err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(dir, "probes-"+name+".json")
		if err := os.WriteFile(file, data, 0o600); err != nil {
			t.Fatal(err)
		}
		out.GroupFiles = append(out.GroupFiles, file)
	}
	for name := range v.Identities {
		dir := "/etc/argus/probe-identities/" + name
		out.Identities[name] = probe.IdentityFiles{
			CertFile: dir + "/tls.crt",
			KeyFile:  dir + "/tls.key",
		}
	}
	for name, client := range v.OAuth2 {
		dir := "/etc/argus/probe-oauth/" + name
		client.ClientIDFile, client.ClientSecretFile = dir+"/client_id", dir+"/client_secret"
		out.OAuth2[name] = client
	}
	return out
}

func (v fullChartValues) checkConfig(t *testing.T) map[string]any {
	t.Helper()
	checks := map[string]any{}
	for name, section := range v.Checks {
		if section["enabled"] != true {
			t.Fatalf("check %s is not enabled in the full-config values", name)
		}
		delete(section, "enabled")
		switch name {
		case "hosts":
			section["privateKeyFile"], section["knownHostsFile"] = "/var/run/argus-ssh/ssh_private_key", "/config/known_hosts"
		case "pbs":
			section["tokenFile"], section["caFile"] = "/var/run/argus-pbs/token", "/config/pbs-ca.pem"
		case checkTrueNAS:
			section["apiKeyFile"], section["caFile"] = "/var/run/argus-truenas/api_key", "/etc/argus/truenas-ca/ca.crt"
		case "upstreams":
			section["githubTokenFile"] = "/etc/argus/github/token"
			section["enabled"] = true
		case checkCT:
			section["apiTokenFile"] = "/etc/argus/certspotter/token"
		}
		checks[name] = section
	}
	return checks
}

// An edge image must accept every configuration a released chart renders. The
// released-chart check renders the chart's ci values, so the full-config ci
// values must set every field the configuration has.
func TestFullChartValuesSetEveryConfigField(t *testing.T) {
	data, err := os.ReadFile("../../charts/argus/ci/full-config-values.yaml")
	if err != nil {
		t.Fatal(err)
	}
	// The file is JSON after its comment header.
	data = data[bytes.IndexByte(data, '{'):]
	var values fullChartValues
	if err := json.Unmarshal(data, &values); err != nil {
		t.Fatal(err)
	}
	// Mirror the chart's argus.config template.
	rendered := values.Config
	rendered["listenAddress"], rendered["tokenFile"] = ":8443", "/var/run/argus-auth/token"
	rendered["tls"] = map[string]any{
		"certFile": "/var/run/argus-tls/tls.crt",
		"keyFile":  "/var/run/argus-tls/tls.key",
	}
	rendered["state"] = map[string]any{"namespace": "argus", "name": "argus-state"}
	values.addStatusConfig(rendered)
	rendered["probes"] = values.Probes.config(t)
	if values.Store["enabled"] != true {
		t.Fatal("store is not enabled in the full-config values")
	}
	delete(values.Store, "enabled")
	rendered["store"] = values.Store
	rendered["checks"] = values.checkConfig(t)
	encoded, err := json.Marshal(rendered)
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := Parse(encoded)
	if err != nil {
		t.Fatal("full-config values do not load:", err)
	}
	if !slices.ContainsFunc(loaded.Enabled(), func(check EnabledCheck) bool {
		return check.Name == checkUpstreams && check.Alerts().AlertUnit == UnitItem
	}) {
		t.Fatal("rendered upstream configuration did not enable item alerting")
	}
	all, present := map[string]bool{}, map[string]bool{}
	fieldPaths(reflect.TypeFor[Config](), "", all)
	var renderedJSON map[string]any
	if err := json.Unmarshal(encoded, &renderedJSON); err != nil {
		t.Fatal(err)
	}
	presentPaths(reflect.TypeFor[Config](), renderedJSON, "", present)
	var missing []string
	for path := range all {
		if !present[path] && path != ".checks.upstreams.catalogFile" {
			missing = append(missing, path)
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Fatalf(
			"charts/argus/ci/full-config-values.yaml does not set: %s",
			strings.Join(missing, ", "),
		)
	}
}

// chartManaged are configuration fields the chart sets itself; they are not
// chart values.
var chartManaged = map[string]bool{
	".checks.hosts.privateKeyFile": true, ".checks.hosts.knownHostsFile": true,
	".checks.pbs.tokenFile": true, ".checks.pbs.caFile": true,
	".checks.upstreams.githubTokenFile": true, ".checks.upstreams.catalogFile": true,
	".checks.ct.apiTokenFile":    true,
	".checks.truenas.apiKeyFile": true, ".checks.truenas.caFile": true,
}

// matchSchema requires every struct in t to be a closed schema object whose
// properties are exactly the struct's JSON fields, so a typo in a check
// section fails helm rendering instead of crash-looping the pod.
func matchSchema(
	t *testing.T,
	typ reflect.Type,
	schema map[string]any,
	path string,
	extra map[string]bool,
) {
	t.Helper()
	switch typ.Kind() { //nolint:exhaustive // default covers scalar kinds.
	case reflect.Pointer:
		matchSchema(t, typ.Elem(), schema, path, extra)
	case reflect.Slice:
		items, ok := schema["items"].(map[string]any)
		if !ok {
			t.Fatalf("%s: schema has no items", path)
		}
		matchSchema(t, typ.Elem(), items, path+"[]", nil)
	case reflect.Map:
		patterns, _ := schema["patternProperties"].(map[string]any)
		if len(patterns) != 1 || schema["additionalProperties"] != false {
			t.Fatalf("%s: map must be closed with one patternProperties entry", path)
		}
		for _, value := range patterns {
			pattern, ok := value.(map[string]any)
			if !ok {
				t.Fatalf("%s: pattern is not an object", path)
			}
			matchSchema(t, typ.Elem(), pattern, path+".*", nil)
		}
	case reflect.Struct:
		matchObject(t, typ, schema, path, extra)
	default:
		// Scalars have no schema shape to match.
	}
}

// matchObject matches the schema against one configuration object.
func matchObject(
	t *testing.T,
	typ reflect.Type,
	schema map[string]any,
	path string,
	extra map[string]bool,
) {
	t.Helper()
	if schema["additionalProperties"] != false {
		t.Fatalf("%s: schema object is not closed", path)
	}
	properties, _ := schema["properties"].(map[string]any)
	want := map[string]reflect.Type{}
	collectFields(typ, path, want)
	matchPropertyShapes(t, properties, want, path, extra)
	matchPropertySchemas(t, properties, want, path)
}

// collectFields records each JSON field (recursively through embedded types).
func collectFields(typ reflect.Type, path string, want map[string]reflect.Type) {
	for f := range typ.Fields() {
		if f.Anonymous {
			collectFields(f.Type, path, want)
			continue
		}
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name != "" && name != "-" && !chartManaged[path+"."+name] {
			want[name] = f.Type
		}
	}
}

func matchPropertyShapes(
	t *testing.T,
	properties map[string]any,
	want map[string]reflect.Type,
	path string,
	extra map[string]bool,
) {
	t.Helper()
	for name := range properties {
		if _, ok := want[name]; !ok && !extra[name] {
			t.Errorf("%s.%s: schema property has no configuration field", path, name)
		}
	}
}

func matchPropertySchemas(
	t *testing.T,
	properties map[string]any,
	want map[string]reflect.Type,
	path string,
) {
	t.Helper()
	for name, field := range want {
		child, ok := properties[name].(map[string]any)
		if !ok {
			t.Errorf("%s.%s: configuration field missing from the chart schema", path, name)
			continue
		}
		matchSchema(t, field, child, path+"."+name, nil)
	}
}

func TestChartSchemaClosesEveryCheckSection(t *testing.T) {
	data, err := os.ReadFile("../../charts/argus/values.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	var schema map[string]any
	if err := json.Unmarshal(data, &schema); err != nil {
		t.Fatal(err)
	}
	properties, ok := schema["properties"].(map[string]any)
	if !ok {
		t.Fatal("schema properties is not an object")
	}
	checks, ok := properties["checks"].(map[string]any)
	if !ok {
		t.Fatal("checks is not an object")
	}
	if checks["additionalProperties"] != false {
		t.Fatal("checks is not closed")
	}
	sections, ok := checks["properties"].(map[string]any)
	if !ok {
		t.Fatal("checks properties is not an object")
	}
	typ := reflect.TypeFor[Checks]()
	wantCount := typ.NumField()
	for f := range typ.Fields() {
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		raw := sections[name]
		section, ok := raw.(map[string]any)
		if !ok {
			t.Errorf("check %s missing from the chart schema", name)
			continue
		}
		matchSchema(t, f.Type, section, ".checks."+name, map[string]bool{"enabled": true})
	}
	if len(sections) != wantCount {
		t.Errorf(
			"chart schema has %d check sections, configuration has %d",
			len(sections),
			wantCount,
		)
	}
}

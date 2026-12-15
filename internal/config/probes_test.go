package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func probeConfigFiles(t *testing.T, settings string, files map[string]string) (Config, error) {
	t.Helper()
	dir := t.TempDir()
	paths := make([]string, 0, len(files))
	for name, body := range files {
		path := filepath.Join(dir, "probes-"+name+".json")
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, path)
	}
	encoded, err := json.Marshal(paths)
	if err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(dir, "config.json")
	content := strings.ReplaceAll(settings, "GROUP_FILES", string(encoded))
	if err := os.WriteFile(configPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return Load(configPath)
}

const configWithGroups = `{"probes":{"groupFiles":GROUP_FILES}}`

func TestProbeDefaultsOverrideAndInternetPaths(t *testing.T) {
	cfg, err := probeConfigFiles(t, configWithGroups, map[string]string{
		"ingress": `{"name":"ingress",
		  "defaults":{"kind":"tcp","dependsOn":["lan-gate"],"expect":{"maxLatencyMs":500}},
		  "items":[
		    {"name":"lan-gate","address":"10.0.0.1:443","gate":"lan-gate","dependsOn":[]},
		    {"name":"public-resolver","address":"public.example.com:443","expect":{"expectPrefix":"pong"}},
		    {"name":"cluster-resolver","address":"8.8.8.8:443","resolver":"cluster"},
		    {"name":"cluster-name","address":"lan.cluster.local:443","resolver":"cluster"},
		    {"name":"cluster-ip","address":"192.168.1.2:443","resolver":"cluster"},
		    {"name":"system-resolver","address":"public.example.com:443","resolver":"system"},
		    {"name":"public-ip","address":"8.8.8.8:443","resolver":"system"},
		    {"name":"public-override","address":"lan.cluster.local:443","connectTo":"2606:4700::1"},
		    {"name":"lan-override","address":"public.example.com:443","connectTo":"fd00::1"}
		  ]}`,
		"domain": `{"name":"domain","items":[
		    {"name":"example","kind":"domain","domain":"example.com","baseURL":"https://registry.example/",
		     "expect":{"nameservers":["ns1.example.com"]}}
		  ]}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	wantInternet := []string{
		"cluster-resolver",
		"public-ip",
		"public-override",
		"public-resolver",
		"example",
	}
	var gotInternet []string
	for _, group := range cfg.Probes.Groups() {
		for _, item := range group.Items {
			if slices.Contains(item.DependsOn, InternetGate) {
				gotInternet = append(gotInternet, item.Name)
			}
			assertProbeDefaults(t, item)
		}
	}
	slices.Sort(gotInternet)
	slices.Sort(wantInternet)
	if !slices.Equal(gotInternet, wantInternet) {
		t.Fatalf("internet dependents = %v, want %v", gotInternet, wantInternet)
	}
}

func assertProbeDefaults(t *testing.T, item ProbeItem) {
	t.Helper()
	switch item.Name {
	case "lan-gate":
		if len(item.DependsOn) != 0 || item.Alert != "ingress" {
			t.Fatalf("LAN gate defaults: %#v", item)
		}
	case "public-resolver":
		if item.Expect.MaxLatencyMs != 500 || item.Expect.ExpectPrefix != "pong" ||
			!slices.Equal(item.DependsOn, []string{"lan-gate", InternetGate}) {
			t.Fatalf("inherited expectations or dependencies not applied: %#v", item)
		}
	case "example":
		if item.Alert != "domain" || item.Schedule("example").Interval != time.Hour {
			t.Fatalf("RDAP defaults: %#v", item)
		}
	}
}

func TestProbeRefusalsPairWithTheirOwnPath(t *testing.T) {
	cfg, err := probeConfigFiles(t, `{"probes":{"groupFiles":GROUP_FILES,"identities":{
	    "allowed":{"certFile":"/identity/tls.crt","keyFile":"/identity/tls.key"}
	  }}}`, map[string]string{
		"access": `{"name":"access","defaults":{"kind":"http","url":"https://mtls.example.org/"},
		  "items":[
		    {"name":"public-allowed","identity":"allowed"},
		    {"name":"lan-allowed","identity":"allowed","resolver":"cluster","connectTo":"192.168.1.5"},
		    {"name":"public-refusal","identity":"none","control":"public-allowed","expect":{"tls":"client_cert_required"}},
		    {"name":"lan-refusal","identity":"none","control":"lan-allowed","expect":{"tls":"client_cert_required"},
		     "resolver":"cluster","connectTo":"192.168.1.5"}
		  ]}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	items := cfg.Probes.Groups()[0].Items
	for i := range 2 {
		control := items[i]
		refusal := items[i+2]
		if !control.Schedule(control.Name).Gate ||
			!slices.Contains(refusal.DependsOn, control.Gate) ||
			slices.Contains(refusal.DependsOn, items[1-i].Gate) ||
			refusal.Alert != "access" {
			t.Fatalf("incorrect control edge for %s: %v", refusal.Name, refusal.DependsOn)
		}
	}
}

func TestInvalidProbeGroups(t *testing.T) {
	for _, tc := range []struct{ label, items, problem string }{
		{"duplicate field", `{"name":"a","Name":"b","kind":"tcp","address":"test:80"}`, "duplicate"},
		{"unknown field", `{"name":"a","kind":"tcp","address":"test:80","invalidOption":true}`, "unknown field"},
		{"irrelevant option", `{"name":"a","kind":"tcp","address":"test:80","url":"https://example.org/"}`, "unsupported"},
		{"unbound bearer file", `{"name":"a","kind":"http","url":"https://example.org/","auth":{"bearerFile":"/var/run/token"}}`, "unknown field"},
		{"unknown assertion", `{"name":"a","kind":"http","url":"http://test","expect":{"body":[{"pat":"status","exists":true}]}}`, "unknown field"},
		{"null field", `{"name":"a","kind":"tcp","address":"test:80","ipFamily":null}`, "cannot be null"},
		{"invalid resolver", `{"name":"a","kind":"tcp","address":"test:80","resolver":"any"}`, "resolver"},
		{"invalid family", `{"name":"a","kind":"tcp","address":"test:80","ipFamily":"0"}`, "ipFamily"},
		{"invalid connectTo", `{"name":"a","kind":"tcp","address":"test:80","connectTo":"test:80"}`, "connectTo"},
		{"unknown policy", `{"name":"a","kind":"tcp","address":"test:80","alert":"typo"}`, "policy"},
		{"unknown gate", `{"name":"a","kind":"tcp","address":"test:80","dependsOn":["unregistered"]}`, "unknown alert gate"},
		{"gate cycle", `{"name":"a","kind":"tcp","address":"test:80","gate":"a","dependsOn":["b"]},
		    {"name":"b","kind":"tcp","address":"test:80","gate":"b","dependsOn":["a"]}`, "dependency cycle"},
		{"LAN internet edge", `{"name":"a","kind":"tcp","address":"192.168.1.2:80","dependsOn":["internet"]}`, "does not use"},
		{"missing control", `{"name":"a","kind":"http","url":"https://test/","expect":{"tls":"client_cert_required"}}`, "control is required"},
		{"unexpected control", `{"name":"a","kind":"http","url":"https://test/","control":"b"}`, "control is required"},
		{"unknown key exchange", `{"name":"a","kind":"tls","address":"test:443","expect":{"keyExchange":"classical"}}`, "keyExchange"},
		{"unknown certificate key", `{"name":"a","kind":"http","url":"https://test/","expect":{"certificateKey":"strong"}}`, "certificateKey"},
		{"key exchange on tcp", `{"name":"a","kind":"tcp","address":"test:80","expect":{"keyExchange":"hybrid"}}`, "unsupported"},
		{"key exchange on plain HTTP", `{"name":"a","kind":"http","url":"http://test/","expect":{"keyExchange":"hybrid"}}`, "invalid HTTP probe URL"},
		{"refusal with key exchange", `{"name":"a","kind":"http","url":"https://test/","control":"b","expect":{"tls":"client_cert_required","keyExchange":"hybrid"}}`, "cannot expect"},
	} {
		t.Run(tc.label, func(t *testing.T) {
			_, err := probeConfigFiles(t, configWithGroups, map[string]string{
				"valid":   `{"name":"valid","items":[{"name":"valid","kind":"tcp","address":"127.0.0.1:80"}]}`,
				"invalid": `{"name":"invalid","items":[` + tc.items + `]}`,
			})
			if err == nil || !strings.Contains(err.Error(), tc.problem) {
				t.Fatalf("got %v, want %q", err, tc.problem)
			}
		})
	}
}

func TestInvalidProbeControlPath(t *testing.T) {
	for _, tc := range []struct{ label, changed, problem string }{
		{"wrong URL", `"url":"https://other.example/"`, "same URL"},
		{"wrong resolver", `"resolver":"public"`, "same URL"},
		{"wrong dial", `"connectTo":"192.168.1.7"`, "same URL"},
		{"wrong identity", `"identity":"none"`, "allowed identity"},
		{"cycle through control", `"gate":"control","dependsOn":["a"]`, "dependency cycle"},
	} {
		t.Run(tc.label, func(t *testing.T) {
			_, err := probeConfigFiles(t, `{"probes":{"groupFiles":GROUP_FILES,"identities":{
			    "allowed":{"certFile":"/identity/tls.crt","keyFile":"/identity/tls.key"}
			  }}}`, map[string]string{
				"access": `{"name":"access","defaults":{
				  "kind":"http","url":"https://test/","resolver":"cluster","connectTo":"192.168.1.5","identity":"allowed"},
				  "items":[
				    {"name":"a","identity":"none","gate":"a","control":"b","expect":{"tls":"client_cert_required"}},
				    {"name":"b",` + tc.changed + `}]}`,
			})
			if err == nil || !strings.Contains(err.Error(), tc.problem) {
				t.Fatalf("got %v, want %q", err, tc.problem)
			}
		})
	}
}

func TestCheckMayDependOnProbeGateWithMatchingMode(t *testing.T) {
	body := `{"name":"ingress","items":[{"name":"public","kind":"tcp","address":"example.com:443","gate":"cloudflare"}]}`
	settings := `{
	  "probes":{"groupFiles":GROUP_FILES},
	  "checks":{"doh":{"url":"https://dns.example.org/dns-query","name":"example.org","expectedIPv4":"192.0.2.1",
	                   "dependsOn":["cloudflare"]}},
	  "alerting":{"mode":"on","modes":{"probes/*":"shadow","doh":"MODE"}}
	}`
	for _, mode := range []string{"shadow", "on"} {
		_, err := probeConfigFiles(t, strings.ReplaceAll(settings, "MODE", mode),
			map[string]string{"ingress": body})
		if mode == "shadow" && err != nil || mode == "on" &&
			(err == nil || !strings.Contains(err.Error(), "exceeds gate cloudflare")) {
			t.Fatalf("mode %s: %v", mode, err)
		}
	}
}

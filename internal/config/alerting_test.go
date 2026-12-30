package config

import (
	"strings"
	"testing"
	"time"
)

func TestAlertingDefaultsAndDimensionOverrides(t *testing.T) {
	cfg, err := Parse([]byte(`{
		"alerting": {
			"mode": "on",
			"modes": {"probes/*": "shadow", "probes/local": "off"},
			"policies": {"upstream": {"afterSeconds": 60, "dimensions": {"stale": {"minFailures": 2}}}}
		},
		"checks": {"doh": {"url": "https://dns.example/dns-query", "name": "check.example", "expectedIPv4": "192.0.2.1"}}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	a := cfg.Alerting
	if a.GroupWait() != 30*time.Second || a.WeeklyTest != (WeeklyTest{"mon", "06:00"}) ||
		len(a.Maintenance) != 1 {
		t.Fatal(a)
	}
	if a.EffectiveMode("probes/public", "") != ModeShadow ||
		a.EffectiveMode("probes/local", "") != ModeOff ||
		a.EffectiveMode("doh", "") != ModeOn {
		t.Fatal("effective mode")
	}
	assertDimensionOverrides(t, a)
	if check := cfg.Enabled()[0].Alerts(); check.Alert != "fast" ||
		check.AlertUnit != UnitCollection ||
		len(check.DependsOn) != 0 {
		t.Fatal(check)
	}
}

func assertDimensionOverrides(t *testing.T, a *Alerting) {
	t.Helper()
	policies := a.ResolvedPolicies()
	if p := policies[policyBackups].ForDimension("robustness"); p.Notify != NotifyNone {
		t.Fatal(p)
	}
	if p := policies[policyCluster]; p.ForDimension("available").After != 3*time.Minute ||
		p.ForDimension("instances").After != 10*time.Minute {
		t.Fatal(p)
	}
	if p := policies["upstream"].ForDimension("stale"); p.Notify != NotifyQuiet ||
		p.After != time.Minute || p.MinFailures != 2 || p.Reminder != 7*24*time.Hour {
		t.Fatal(p)
	}
	if p := policies["upstream"].ForDimension("source"); p.Notify != NotifyPage ||
		p.After != 6*time.Hour || p.MinFailures != 2 {
		t.Fatal(p)
	}
}

func TestRejectInvalidAlerting(t *testing.T) {
	for _, fields := range []string{
		`"mode":"invalid"`,
		`"modes":{"[":"shadow"}`,
		`"policies":{"bad":{}}`,
		`"policies":{"fast":{"minFailures":0}}`,
		`"policies":{"fast":{"dimensions":{"api":{"minFailures":-1}}}}`,
		`"policies":{"fast":{"dimensions":{"api":{"unexpected":1}}}}`,
		`"runbookURL":"ftp://docs.example/runbook"`,
		`"runbookURL":"https://docs.example/runbook#section"`,
		`"weeklyTest":{"time":"6:00"}`,
		`"weeklyTest":{"weekday":"monday"}`,
		`"maintenance":[{"name":"bad","weekdays":["sun"],"start":"24:00","minutes":10}]`,
		`"mute":[{"item":"doh","until":"invalid","reason":"work"}]`,
	} {
		t.Run(fields, func(t *testing.T) {
			if _, err := Parse([]byte(`{"alerting":{` + fields + `}}`)); err == nil {
				t.Fatal("invalid alerting accepted")
			}
		})
	}
}

func TestRejectInvalidCheckAlertSettings(t *testing.T) {
	const doh = `"url":"https://dns.example/dns-query","name":"example.com","expectedIPv4":"192.0.2.1",`
	for _, fields := range []string{
		`"alert":"not-a-policy"`,
		`"alertUnit":"unknown"`,
		`"dependsOn":["unknown"]`,
		`"gate":"same","dependsOn":["same"]`,
		`"gate":"apiserver"`,
	} {
		t.Run(fields, func(t *testing.T) {
			if _, err := Parse([]byte(`{"checks":{"doh":{` + doh + fields + `}}}`)); err == nil {
				t.Fatal("invalid check alerting accepted")
			}
		})
	}
}

func TestUpstreamChecksDefaultToIndependentItemAlerts(t *testing.T) {
	cfg, err := Parse([]byte(`{"checks":{"upstreams":{
		"enabled":true,
		"catalog":[{"repository":"owner/repo","host":"codeberg.org"}]
	}}}`))
	if err != nil {
		t.Fatal(err)
	}
	check := cfg.Enabled()[0]
	a := check.Alerts()
	if a.Alert != "upstream" || a.AlertUnit != UnitItem ||
		len(a.DependsOn) != 0 || check.UsesKubernetes() {
		t.Fatal(a, check.UsesKubernetes())
	}
}

func TestModeGlobPrecedenceAndNamespacedMutes(t *testing.T) {
	for pattern, name := range map[string]string{
		"cronjobs/*": "cronjobs/ns/backup", "pgbackrest/*": "pgbackrest/ns/repo",
		"longhorn/volumes/*": "longhorn/volumes/ns/pvc",
		"probes?public":      "probes/public", "probes?pub*": "probes/public",
	} {
		if !Match(pattern, name) {
			t.Fatalf("%q does not match %q", pattern, name)
		}
	}
	a := Alerting{Modes: map[string]string{
		"*": ModeOn, "*volumes*": ModeOn, "longhorn/*": ModeOff,
		"longhorn/volumes/*": ModeShadow, "longhorn/volumes/ns/one": ModeOn,
	}}
	if got := a.EffectiveMode("longhorn/volumes/ns/two", "longhorn"); got != ModeShadow {
		t.Fatal(got)
	}
	if got := a.EffectiveMode("longhorn/volumes/ns/one", "longhorn"); got != ModeOn {
		t.Fatal(got)
	}
	a.Modes["longhorn"] = ModeOff
	if got := a.EffectiveMode("longhorn/volumes/ns/two", "longhorn"); got != ModeOff {
		t.Fatal(got)
	}
}

func TestRejectAlertModeLouderThanGate(t *testing.T) {
	for _, scope := range []string{"pgbackrest", "longhorn/volumes"} {
		cfg := `{"alerting":{"mode":"shadow","modes":{"` + scope + `":"on"}},
			"checks":{
				"pgbackrest":{"clusters":[{"namespace":"database","name":"pg","repos":{"repo1":{}}}]},
				"longhorn":{"namespace":"longhorn-system","maxBackupAgeSeconds":3600,"systemBackupMaxAgeSeconds":3600,"expectedPVCs":["app/data"]}
			}}`
		if _, err := Parse(
			[]byte(cfg),
		); err == nil ||
			!strings.Contains(err.Error(), "alert mode exceeds gate apiserver") {
			t.Fatal(err)
		}
	}
}

func TestBuiltInGateModeOrdering(t *testing.T) {
	for _, tc := range []struct{ name, modes, wantError string }{
		{"Kubernetes check louder than API gate", `"apiserver":"shadow"`, "nodes: alert mode exceeds gate apiserver"},
		{"Kubernetes check shadows API gate", `"apiserver":"shadow","nodes":"shadow"`, ""},
		{"public probe louder than internet gate", `"internet":"shadow"`, "probes/public/tcp: alert mode exceeds gate internet"},
		{"public probe shadows internet gate", `"internet":"shadow","probes/*":"shadow"`, ""},
		{"broad glob leaves built-ins on", `"*":"shadow","nodes":"on","probes/*":"on"`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := probeConfigFiles(t, `{
				"alerting":{"mode":"on","modes":{`+tc.modes+`}},
				"checks":{"nodes":{"expected":["node-1"]}},
				"probes":{"groupFiles":GROUP_FILES}
			}`, map[string]string{
				"public": `{"name":"public","items":[{"name":"tcp","kind":"tcp","address":"public.example.com:443"}]}`,
			})
			if tc.wantError == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("got %v, want %q", err, tc.wantError)
			}
		})
	}
}

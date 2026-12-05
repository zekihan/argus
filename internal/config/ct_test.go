package config

import (
	"strings"
	"testing"
)

func ctConfig(section string) []byte {
	return []byte(`{"store":{},"checks":{"certificates":{},"ct":{` + section + `}}}`)
}

func TestCTDefaults(t *testing.T) {
	cfg, err := Parse(ctConfig(`"domains":["example.com"]`))
	if err != nil {
		t.Fatal(err)
	}
	x := cfg.Checks.CT
	if x.IntervalSeconds != 900 || x.CollectionTimeoutSeconds != 180 ||
		x.MaxSampleAgeSeconds != 2700 || x.RequestTimeoutSeconds != 30 ||
		x.MaxPagesPerPoll != 5 || x.KeyGraceSeconds != 10800 || x.MaxStalenessSeconds != 14400 {
		t.Fatalf("%+v", x)
	}
}

func TestCTAlerting(t *testing.T) {
	cfg, err := Parse(ctConfig(`"domains":["example.com"]`))
	if err != nil {
		t.Fatal(err)
	}
	var check EnabledCheck
	for _, enabled := range cfg.Enabled() {
		if enabled.Name == checkCT {
			check = enabled
		}
	}
	a := check.Alerts()
	if a.Alert != policyCT || a.AlertUnit != UnitItem || len(a.DependsOn) != 0 ||
		check.UsesKubernetes() {
		t.Fatal(a, check.UsesKubernetes())
	}
	policy := (&Alerting{}).ResolvedPolicies()[policyCT]
	if f := policy.ForDimension("names"); f.After != 0 || f.MinFailures != 1 ||
		f.Notify != NotifyPage {
		t.Fatalf("%+v", f)
	}
	if f := policy.ForDimension("collection"); f.MinFailures != 2 || f.After.Hours() != 1 {
		t.Fatalf("%+v", f)
	}
}

func TestCTValidation(t *testing.T) {
	ack := strings.Repeat("a", 64)
	valid := `"domains":["example.com","example.org"],"apiTokenFile":"/etc/argus/certspotter/token",
		"cloudflareIssuers":["Let's Encrypt","SSL.com"],"cloudflareNames":["example.com","*.example.com"],
		"acknowledged":["` + ack + `"]`
	if _, err := Parse(ctConfig(valid)); err != nil {
		t.Fatal(err)
	}
	for _, invalid := range [][]byte{
		[]byte(`{"store":{},"checks":{"ct":{"domains":["example.com"]}}}`),
		[]byte(`{"checks":{"certificates":{},"ct":{"domains":["example.com"]}}}`),
		ctConfig(``),
		ctConfig(`"domains":["com"]`),
		ctConfig(`"domains":["Example.com"]`),
		ctConfig(`"domains":["*.example.com"]`),
		ctConfig(`"domains":["example.com","example.com"]`),
		ctConfig(`"domains":["example.com"],"intervalSeconds":600`),
		ctConfig(`"domains":["example.com"],"requestTimeoutSeconds":180`),
		ctConfig(`"domains":["example.com"],"maxPagesPerPoll":101`),
		ctConfig(`"domains":["example.com"],"maxStalenessSeconds":600`),
		ctConfig(`"domains":["example.com"],"keyGraceSeconds":-1`),
		ctConfig(`"domains":["example.com"],"apiTokenFile":"token"`),
		ctConfig(`"domains":["example.com"],"cloudflareNames":["*.*.example.com"]`),
		ctConfig(`"domains":["example.com"],"cloudflareNames":["foo.*.example.com"]`),
		ctConfig(`"domains":["example.com"],"cloudflareIssuers":["SSL.com","ssl.com"]`),
		ctConfig(`"domains":["example.com"],"cloudflareIssuers":[" padded"]`),
		ctConfig(`"domains":["example.com"],"acknowledged":["` + strings.ToUpper(ack) + `"]`),
		ctConfig(`"domains":["example.com"],"unknown":true`),
	} {
		if _, err := Parse(invalid); err == nil {
			t.Fatalf("accepted %s", invalid)
		}
	}
}

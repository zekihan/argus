package config

import (
	"strings"
	"testing"
)

const trueNASBase = `"url":"https://192.0.2.60","username":"argus","apiKeyFile":"/var/run/argus-truenas/api_key"`

func TestTrueNASDefaults(t *testing.T) {
	c, err := Parse(
		[]byte(
			`{"checks":{"truenas":{` + trueNASBase + `,"caFile":"/etc/argus/truenas-ca/ca.crt","serverName":"truenas.example.com",` +
				`"maxAgeOverrides":[{"target":"cloudsync/fvault/weekly","maxAgeSeconds":691200}]}}}`,
		),
	)
	if err != nil {
		t.Fatal(err)
	}
	n := c.Checks.TrueNAS
	if n.CloudSyncMaxAgeSeconds != 93600 || n.SnapshotMaxAgeSeconds != 93600 ||
		n.ReplicationMaxAgeSeconds != 93600 || n.ScrubMaxAgeSeconds != 35*86400 {
		t.Fatalf("defaults = %+v", n)
	}
	for key, want := range map[string]int{
		"cloudsync/fvault/weekly": 691200, "cloudsync/fvault/daily": 93600,
		"scrub/fvault": 35 * 86400, "snapshot/fvault/a": 93600, "replication/vault/a": 93600,
	} {
		if got := n.MaxAge(key); got != want {
			t.Errorf("MaxAge(%s) = %d, want %d", key, got, want)
		}
	}
	enabled := c.Enabled()
	if len(enabled) != 1 || enabled[0].Name != "truenas" || enabled[0].UsesKubernetes() ||
		enabled[0].Alerts().Alert != policyBackups {
		t.Fatalf("enabled = %+v", enabled)
	}
}

func TestTrueNASValidation(t *testing.T) {
	pin := `,"fingerprint":"` + strings.Repeat("a", 64) + `"`
	for name, section := range map[string]string{
		"http":              `"url":"http://192.0.2.60","username":"argus","apiKeyFile":"/k"` + pin,
		"path in url":       `"url":"https://192.0.2.60/api","username":"argus","apiKeyFile":"/k"` + pin,
		"unpinned":          trueNASBase,
		"relative key":      `"url":"https://192.0.2.60","username":"argus","apiKeyFile":"key"` + pin,
		"relative ca":       trueNASBase + `,"caFile":"ca.crt"`,
		"bad pin":           trueNASBase + `,"fingerprint":"abc"`,
		"no user":           `"url":"https://192.0.2.60","apiKeyFile":"/k"` + pin,
		"bad user":          `"url":"https://192.0.2.60","username":"a b","apiKeyFile":"/k"` + pin,
		"bad server name":   trueNASBase + pin + `,"serverName":"Bad_Name"`,
		"negative age":      trueNASBase + pin + `,"scrubMaxAgeSeconds":-1`,
		"override kind":     trueNASBase + pin + `,"maxAgeOverrides":[{"target":"vm/a","maxAgeSeconds":1}]`,
		"override age":      trueNASBase + pin + `,"maxAgeOverrides":[{"target":"scrub/a","maxAgeSeconds":0}]`,
		"override dup":      trueNASBase + pin + `,"maxAgeOverrides":[{"target":"scrub/a","maxAgeSeconds":1},{"target":"scrub/a","maxAgeSeconds":2}]`,
		"expected key":      trueNASBase + pin + `,"expected":["scrub/a b"]`,
		"expected dup":      trueNASBase + pin + `,"expected":["scrub/a","scrub/a"]`,
		"exclude traversal": trueNASBase + pin + `,"exclude":["cloudsync/../etc"]`,
		"overlap":           trueNASBase + pin + `,"expected":["scrub/a"],"exclude":["scrub/a"]`,
		"unknown field":     trueNASBase + pin + `,"password":"x"`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse([]byte(`{"checks":{"truenas":{` + section + `}}}`)); err == nil {
				t.Fatal("invalid section accepted", section)
			}
		})
	}
}

func TestTrueNASKey(t *testing.T) {
	for key, want := range map[string]bool{
		"cloudsync/fvault/syncthing":        true,
		"scrub/share-backup":                true,
		"snapshot/fvault/email_backups":     true,
		"replication/share-backup/pbs":      true,
		"replication/vault/a:b.c":           true,
		"cloudsync":                         false,
		"cloudsync/":                        false,
		"cloudsync//a":                      false,
		"pbs/a":                             false,
		"scrub/.hidden":                     false,
		"scrub/" + strings.Repeat("a", 250): false,
	} {
		if got := TrueNASKey(key); got != want {
			t.Errorf("TrueNASKey(%q) = %v, want %v", key, got, want)
		}
	}
}

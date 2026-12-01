package config

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestUpstreamsOptionalAndScheduled(t *testing.T) {
	for _, body := range []string{`{}`, `{"checks":{"upstreams":{}}}`} {
		cfg, err := Parse([]byte(body))
		if err != nil || len(cfg.Enabled()) != 0 {
			t.Fatalf("optional upstreams: enabled=%v, err=%v", cfg.Enabled(), err)
		}
	}
	cfg, err := Parse([]byte(`{"checks":{"upstreams":{"enabled":true,
		"catalog":[{"repository":"forgejo/forgejo","host":"codeberg.org"}]}}}`))
	if err != nil {
		t.Fatal(err)
	}
	enabled := cfg.Enabled()
	if len(enabled) != 1 || enabled[0].Name != "upstreams" {
		t.Fatalf("enabled=%v", enabled)
	}
	interval, timeout, maxAge := cfg.Timing(enabled[0].Schedule)
	if interval != 21600 || timeout != cfg.CollectionTimeoutSeconds || maxAge != 64800 {
		t.Fatalf("interval=%d timeout=%d maxSampleAge=%d", interval, timeout, maxAge)
	}
}

func TestUpstreamsCatalogFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "catalog.json")
	body := fmt.Appendf(nil, `{"checks":{"upstreams":{
		"enabled":true, "intervalSeconds":7200, "catalogFile":%q}}}`, path)
	for _, tc := range []struct {
		name, contents string
		rejected       bool
	}{
		{"valid", `[{"repository":"org/repo","private":true,"updateOwner":"Team","comment":"Maintained privately"}]`, false},
		{"unknown", `[{"repository":"org/repo","typo":true}]`, true},
		{"duplicate key", `[{"repository":"org/repo","Repository":"org/other"}]`, true},
		{"trailing document", `[{"repository":"org/repo"}] []`, true},
		{"null", `null`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(path, []byte(tc.contents), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := Parse(body)
			if (err != nil) != tc.rejected {
				t.Fatalf("rejected=%t err=%v", tc.rejected, err)
			}
			if !tc.rejected {
				u := cfg.Checks.Upstreams
				if entries := u.Entries(); len(entries) != 1 || !entries[0].Private ||
					u.IntervalSeconds != 7200 {
					t.Fatalf("upstreams=%+v entries=%+v", u, entries)
				}
			}
		})
	}
}

func TestUpstreamsRejectsInvalidConfig(t *testing.T) {
	for _, section := range []string{
		`{"enabled":true}`,
		`{"enabled":true,"catalog":[{"repository":"org/repo"}]}`,
		`{"enabled":true,"catalog":[{"repository":"org/repo","host":"codeberg.org"}],"intervalSeconds":-1}`,
		`{"typo":true}`,
		`{"githubTokenFile":"relative"}`,
		`{"catalogFile":"relative"}`,
		`{"catalogFile":"/config/upstreams.json","catalog":[]}`,
		`{"catalog":[{"repository":"../repo"}]}`,
		`{"catalog":[{"repository":"org/repo","host":"https://codeberg.org"}]}`,
		`{"catalog":[{"repository":"org/repo","host":"codeberg.org:443"}]}`,
		`{"catalog":[{"repository":"org/repo","host":"api.github.com"}]}`,
		`{"catalog":[{"repository":"org/repo","private":true,"comment":"independently maintained"}]}`,
		`{"catalog":[{"repository":"org/repo","staleAfterDays":1}]}`,
		`{"catalog":[{"repository":"org/repo","staleAfterDays":0,"comment":"stable"}]}`,
		`{"catalog":[{"repository":"org/repo"},{"repository":"ORG/Repo"}]}`,
		`{"catalog":[{"repository":"org/repo","typo":"ignored?"}]}`,
	} {
		t.Run(section, func(t *testing.T) {
			if _, err := Parse([]byte(`{"checks":{"upstreams":` + section + `}}`)); err == nil {
				t.Fatal("invalid upstream config accepted")
			}
		})
	}
}

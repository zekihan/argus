package config

import "testing"

func TestStoreConfigIsOptionalAndStrict(t *testing.T) {
	legacy, err := Parse([]byte(`{}`))
	if err != nil || legacy.Store != nil {
		t.Fatal(legacy.Store, err)
	}
	config, err := Parse([]byte(`{"store":{}}`))
	if err != nil || config.Store.Path != "/data/argus.db" || config.Store.RetentionDays != 7 {
		t.Fatal(config.Store, err)
	}
	cfg, err := Parse([]byte(`{"store":{"path":"/tmp/history.db","retentionDays":12,
		"importLedgerFrom":{"namespace":"argus","name":"argus-state"}}}`))
	if err != nil || cfg.Store.Path != "/tmp/history.db" || cfg.Store.RetentionDays != 12 ||
		cfg.Store.ImportLedgerFrom.Key() != "argus/argus-state" {
		t.Fatal(cfg.Store, err)
	}
	for _, invalid := range []string{
		`{"store":{"extra":true}}`, `{"store":{"path":"relative.db"}}`,
		`{"store":{"retentionDays":-1}}`, `{"store":{"importLedgerFrom":{}}}`,
		`{"store":{"importLedgerFrom":{"namespace":"argus","name":"argus-state","key":"ignored"}}}`,
	} {
		if _, err := Parse([]byte(invalid)); err == nil {
			t.Fatalf("accepted %s", invalid)
		}
	}
}

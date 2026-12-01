package config

import (
	"slices"
	"testing"
)

func TestAPIListenerAndTokenConfig(t *testing.T) {
	old, err := Parse([]byte(`{"tokenFile":"/legacy"}`))
	if err != nil || old.UIAddress != "" || old.PublicAddress != "" ||
		!slices.Equal(old.APITokens(), []AccessToken{{Name: DefaultConsumer, File: "/legacy"}}) {
		t.Fatalf("legacy configuration: %+v, %v", old.APITokens(), err)
	}
	cfg, err := Parse([]byte(`{
		"uiAddress":":8080", "publicAddress":":8081",
		"accessControl":{"tokens":[{"name":"operator","file":"/operator"},{"name":"default","file":"/replacement"}]}
	}`))
	if err != nil || cfg.UIAddress != ":8080" || cfg.PublicAddress != ":8081" ||
		!slices.Equal(
			cfg.APITokens(),
			[]AccessToken{{OperatorConsumer, "/operator"}, {DefaultConsumer, "/replacement"}},
		) {
		t.Fatalf("configured listeners and tokens: %+v, %v", cfg.APITokens(), err)
	}
	for _, bad := range []string{
		`{"uiAddress":"8080"}`,
		`{"publicAddress":"localhost:0"}`,
		`{"accessControl":{"extra":true}}`,
		`{"accessControl":{"tokens":[{"name":"invented","file":"/token"}]}}`,
		`{"accessControl":{"tokens":[{"name":"operator","file":"relative"}]}}`,
		`{"accessControl":{"tokens":[{"name":"operator","file":"/one"},{"name":"operator","file":"/two"}]}}`,
		`{"accessControl":{"tokens":[{"name":"operator","file":"/one"},{"name":"sdash","file":"/a/../one"}]}}`,
		`{"accessControl":{"tokens":[{"name":"operator","file":"/one","extra":true}]}}`,
	} {
		if _, err := Parse([]byte(bad)); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}

package config

import (
	"slices"
	"strings"
	"testing"
)

func TestAPIListenerAndTokenConfig(t *testing.T) {
	old, err := Parse([]byte(`{"tokenFile":"/legacy"}`))
	if err != nil || old.UIAddress != "" || old.PublicAddress != "" ||
		!slices.Equal(old.APITokens(), []AccessToken{{Name: DefaultConsumer, File: "/legacy"}}) {
		t.Fatalf("legacy configuration: %+v, %v", old.APITokens(), err)
	}
	cfg, err := Parse([]byte(`{
		"uiAddress":":8080", "publicAddress":":8081", "store":{},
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

func TestListenerAddressCollisions(t *testing.T) {
	for _, tt := range []struct {
		name, input, fields string
	}{
		{
			"same host and numeric port", `{"uiAddress":"127.0.0.1:08080","listenAddress":"127.0.0.1:8080"}`,
			"listenAddress and uiAddress",
		},
		{"empty wildcard", `{"uiAddress":"127.0.0.1:9090"}`, "metricsAddress and uiAddress"},
		{
			"IPv4 wildcard", `{"metricsAddress":"0.0.0.0:8081","publicAddress":"127.0.0.1:8081","store":{}}`,
			"metricsAddress and publicAddress",
		},
		{
			"IPv6 wildcard", `{"uiAddress":"[0:0:0:0:0:0:0:0]:8081","publicAddress":"[::1]:8081","store":{}}`,
			"uiAddress and publicAddress",
		},
		{
			"same IPv6 host", `{"uiAddress":"[0:0:0:0:0:0:0:1]:9090","metricsAddress":"[::1]:9090"}`,
			"metricsAddress and uiAddress",
		},
		{"distinct hosts", `{"listenAddress":"127.0.0.1:8080","uiAddress":"127.0.0.2:8080"}`, ""},
		{"disabled listeners", `{"metricsAddress":"","uiAddress":"","publicAddress":""}`, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse([]byte(tt.input))
			if tt.fields == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tt.fields) {
				t.Fatalf("expected collision for %s, got %v", tt.fields, err)
			}
		})
	}
}

func TestPublicListenerRequiresStore(t *testing.T) {
	for _, input := range []string{
		`{"publicAddress":":8081"}`,
		`{"publicAddress":":8081","store":null}`,
	} {
		if _, err := Parse(
			[]byte(input),
		); err == nil ||
			!strings.Contains(err.Error(), "publicAddress requires store") {
			t.Fatalf("expected store dependency error for %s, got %v", input, err)
		}
	}
}

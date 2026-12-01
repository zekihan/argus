package config

import (
	"errors"
	"path/filepath"
	"slices"
)

const (
	DefaultConsumer  = "default"
	OperatorConsumer = "operator"
)

type AccessControl struct {
	Tokens []AccessToken `json:"tokens,omitempty"`
}

type AccessToken struct {
	Name string `json:"name"`
	File string `json:"file"`
}

// APITokens includes the legacy credential unless an explicit default is configured.
func (c *Config) APITokens() []AccessToken {
	var tokens []AccessToken
	if c.AccessControl != nil {
		tokens = slices.Clone(c.AccessControl.Tokens)
	}
	if !slices.ContainsFunc(tokens, func(token AccessToken) bool {
		return token.Name == DefaultConsumer
	}) {
		tokens = append(tokens, AccessToken{Name: DefaultConsumer, File: c.TokenFile})
	}
	return tokens
}

func (c *Config) validateTokens() error {
	if !absFile(c.TokenFile) {
		return errors.New("tokenFile must be an absolute file path")
	}
	names, files := map[string]bool{}, map[string]bool{}
	for _, token := range c.APITokens() {
		switch token.Name {
		case DefaultConsumer, OperatorConsumer, "sdash":
		default:
			return errors.New("accessControl token name is not allowed")
		}
		if !absFile(token.File) {
			return errors.New("accessControl token file must be an absolute file path")
		}
		path := filepath.Clean(token.File)
		if names[token.Name] || files[path] {
			return errors.New("accessControl token names and files must be unique")
		}
		names[token.Name], files[path] = true, true
	}
	return nil
}

func (c *Config) validateListeners() error {
	if err := port("listenAddress", c.ListenAddress); err != nil {
		return err
	}
	if c.TLS != nil && (!absFile(c.TLS.CertFile) || !absFile(c.TLS.KeyFile)) {
		return errors.New("tls.certFile and tls.keyFile must be absolute file paths")
	}
	for _, listener := range []struct{ name, address string }{
		{"metricsAddress", c.MetricsAddress}, {"uiAddress", c.UIAddress}, {"publicAddress", c.PublicAddress},
	} {
		if listener.address != "" {
			if err := port(listener.name, listener.address); err != nil {
				return err
			}
		}
	}
	return nil
}

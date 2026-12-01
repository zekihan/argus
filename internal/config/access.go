package config

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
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
	if c.TLS != nil && (!absFile(c.TLS.CertFile) || !absFile(c.TLS.KeyFile)) {
		return errors.New("tls.certFile and tls.keyFile must be absolute file paths")
	}
	listeners := []struct{ name, address string }{
		{"listenAddress", c.ListenAddress},
		{"metricsAddress", c.MetricsAddress},
		{"uiAddress", c.UIAddress},
		{"publicAddress", c.PublicAddress},
	}
	addresses := make([]bindAddress, 0, len(listeners))
	for i, listener := range listeners {
		if i != 0 && listener.address == "" {
			continue
		}
		address, err := parseBindAddress(listener.name, listener.address)
		if err != nil {
			return err
		}
		for _, previous := range addresses {
			if address.overlaps(previous) {
				return fmt.Errorf("%s and %s bind overlapping addresses on port %d",
					previous.name, listener.name, address.port)
			}
		}
		addresses = append(addresses, address)
	}
	return nil
}

type bindAddress struct {
	name string
	host string
	port int
}

func (a bindAddress) overlaps(b bindAddress) bool {
	return a.port == b.port && (a.host == b.host || a.host == "" || b.host == "")
}

func parseBindAddress(name, address string) (bindAddress, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return bindAddress{}, fmt.Errorf("%s must be host:port with a valid port", name)
	}
	number, err := strconv.Atoi(port)
	if err != nil || strings.Trim(port, "0123456789") != "" || number < 1 || number > 65535 {
		return bindAddress{}, fmt.Errorf("%s port must be between 1 and 65535", name)
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		ip = ip.Unmap()
		if ip.WithZone("").IsUnspecified() {
			host = ""
		} else {
			host = ip.String()
		}
	} else {
		host = strings.ToLower(host)
	}
	return bindAddress{name: name, host: host, port: number}, nil
}

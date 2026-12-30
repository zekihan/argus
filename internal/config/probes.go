package config

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/zekihan/argus/internal/probe"
)

const (
	InternetGate     = "internet"
	ProbeScope       = "probes"
	ProbeKnownHosts  = "/config/known_hosts"
	accountDirectory = "/var/run/secrets/kubernetes.io/serviceaccount/"
	schemeHTTP       = "http"
	schemeHTTPS      = "https"
	probeDNS         = "dns"
	probeDomain      = "domain"
)

type Probes struct {
	UserAgent             string                         `json:"userAgent,omitempty"`
	MaxConcurrentProbes   int                            `json:"maxConcurrentProbes,omitempty"`
	Resolvers             ProbeResolvers                 `json:"resolvers,omitzero"`
	Identities            map[string]probe.IdentityFiles `json:"identities,omitempty"`
	OAuth2                map[string]probe.OAuth2Config  `json:"oauth2,omitempty"`
	ServiceAccountTargets []probe.ServiceAccountTarget   `json:"serviceAccountTargets,omitempty"`
	GroupFiles            []string                       `json:"groupFiles,omitempty"`

	groups []ProbeGroup
}

type ProbeResolvers struct {
	Public   []string `json:"public,omitempty"`
	Internet []string `json:"internet,omitempty"`
}

type ProbeGroup struct {
	Name  string
	Items []ProbeItem
}

func (p *Probes) Groups() []ProbeGroup {
	if p == nil {
		return nil
	}
	return p.groups
}

func (g ProbeGroup) Route() string { return ProbeScope + "/" + g.Name }

// ProbeItem is the validated item definition and its ready-to-schedule function.
type ProbeItem struct {
	Name            string   `json:"name"`
	Kind            string   `json:"kind"`
	IntervalSeconds int      `json:"intervalSeconds,omitempty"`
	TimeoutSeconds  int      `json:"timeoutSeconds,omitempty"`
	Resolver        string   `json:"resolver,omitempty"`
	IPFamily        string   `json:"ipFamily,omitempty"`
	ConnectTo       string   `json:"connectTo,omitempty"`
	Gate            string   `json:"gate,omitempty"`
	DependsOn       []string `json:"dependsOn,omitempty"`
	Alert           string   `json:"alert,omitempty"`
	Control         string   `json:"control,omitempty"`

	Address        string            `json:"address,omitempty"`
	URL            string            `json:"url,omitempty"`
	Method         string            `json:"method,omitempty"`
	Body           string            `json:"body,omitempty"`
	Headers        map[string]string `json:"headers,omitempty"`
	Redirects      string            `json:"redirects,omitempty"`
	Identity       string            `json:"identity,omitempty"`
	Auth           *ProbeAuth        `json:"auth,omitempty"`
	NonJSON        string            `json:"nonJSON,omitempty"`
	CAFile         string            `json:"caFile,omitempty"`
	ServerName     string            `json:"serverName,omitempty"`
	Send           string            `json:"send,omitempty"`
	Server         string            `json:"server,omitempty"`
	Protocol       string            `json:"protocol,omitempty"`
	QueryName      string            `json:"queryName,omitempty"`
	Type           string            `json:"type,omitempty"`
	KnownHostsFile string            `json:"knownHostsFile,omitempty"`
	Domain         string            `json:"domain,omitempty"`
	BaseURL        string            `json:"baseURL,omitempty"`
	Expect         ProbeExpect       `json:"expect,omitzero"`

	Run probe.Probe `json:"-"`
}

type ProbeAuth struct {
	OAuth2         string `json:"oauth2,omitempty"`
	ServiceAccount bool   `json:"serviceAccount,omitempty"`
}

type ProbeExpect struct {
	Status         []int                 `json:"status,omitempty"`
	Body           []probe.BodyAssertion `json:"body,omitempty"`
	MaxLatencyMs   int                   `json:"maxLatencyMs,omitempty"`
	CertMinDays    int                   `json:"certMinDays,omitempty"`
	TLS            string                `json:"tls,omitempty"`
	KeyExchange    string                `json:"keyExchange,omitempty"`
	CertificateKey string                `json:"certificateKey,omitempty"`
	ExpectPrefix   string                `json:"expectPrefix,omitempty"`
	ExpectContains string                `json:"expectContains,omitempty"`
	Answers        *ProbeAnswers         `json:"answers,omitempty"`
	MinDays        int                   `json:"minDays,omitempty"`
	Nameservers    []string              `json:"nameservers,omitempty"`
}

type ProbeAnswers struct {
	Exact   []string `json:"exact,omitempty"`
	Allowed []string `json:"allowed,omitempty"`
}

func (i *ProbeItem) Schedule(id string) probe.Item {
	interval := duration(i.IntervalSeconds)
	return probe.Item{
		ID: id, Interval: interval, Timeout: duration(i.TimeoutSeconds),
		MaxSampleAge: 3 * interval, Gate: i.Gate != "", Probe: i.Run,
	}
}

type probeGroupFile struct {
	Name     string            `json:"name"`
	Defaults json.RawMessage   `json:"defaults"`
	Items    []json.RawMessage `json:"items"`
}

type probeResources struct {
	config    *Probes
	resolvers map[string]probe.Resolver
	oauth     map[string]*probe.OAuth2Client
}

func (p *Probes) load() error {
	p.groups = nil
	if err := p.defaultSettings(); err != nil {
		return err
	}
	resources, err := p.resources()
	if err != nil {
		return err
	}
	if err := uniqueNames("groupFiles", p.GroupFiles, false, upstreamFile); err != nil {
		return err
	}
	seen := make(map[string]bool)
	for index, path := range p.GroupFiles {
		group, err := resources.loadGroup(path)
		if err != nil {
			return fmt.Errorf("groupFiles entry %d: %w", index+1, err)
		}
		if seen[group.Name] {
			return errors.New("duplicate probe group")
		}
		seen[group.Name] = true
		p.groups = append(p.groups, group)
	}
	return nil
}

const defaultUserAgent = "Argus"

func validUserAgent(s string) bool {
	return strings.TrimSpace(s) != "" && len(s) <= 256 &&
		!strings.ContainsFunc(s, func(r rune) bool { return r < ' ' || r > '~' })
}

func (p *Probes) defaultSettings() error {
	if p.MaxConcurrentProbes < 0 || p.MaxConcurrentProbes > 256 {
		return errors.New("maxConcurrentProbes must be between 1 and 256 when set")
	}
	p.UserAgent = orDefaultString(p.UserAgent, defaultUserAgent)
	if !validUserAgent(p.UserAgent) {
		return errors.New("invalid probe userAgent")
	}
	if p.Resolvers.Public == nil {
		p.Resolvers.Public = []string{"1.1.1.1:53", "1.0.0.1:53"}
	}
	if p.Resolvers.Internet == nil {
		p.Resolvers.Internet = []string{"1.1.1.1:53", "9.9.9.9:53"}
	}
	for _, servers := range [][]string{p.Resolvers.Public, p.Resolvers.Internet} {
		if err := uniqueNames("resolver servers", servers, true, validResolverAddress); err != nil {
			return err
		}
	}
	return nil
}

func validResolverAddress(address string) bool {
	if ip, err := netip.ParseAddr(address); err == nil {
		return ip.Zone() == ""
	}
	parsed, err := netip.ParseAddrPort(address)
	return err == nil && parsed.Port() != 0 && parsed.Addr().Zone() == ""
}

func (p *Probes) resources() (probeResources, error) {
	r := probeResources{
		config:    p,
		resolvers: make(map[string]probe.Resolver),
		oauth:     make(map[string]*probe.OAuth2Client),
	}
	for name, identity := range p.Identities {
		if !Name(name) || name == "none" || !upstreamFile(identity.CertFile) ||
			!upstreamFile(identity.KeyFile) {
			return r, errors.New("invalid probe identity or identity file paths")
		}
	}
	if err := r.prepareOAuth(); err != nil {
		return r, err
	}
	if err := validateServiceAccountTargets(p.ServiceAccountTargets); err != nil {
		return r, err
	}
	for _, mode := range []string{"public", "cluster", "system"} {
		resolver, err := probe.NewResolver(mode, p.Resolvers.Public, nil)
		if err != nil {
			return r, err
		}
		r.resolvers[mode] = resolver
	}
	return r, nil
}

func (r probeResources) prepareOAuth() error {
	p := r.config
	for name, settings := range p.OAuth2 {
		if !Name(name) || !upstreamFile(settings.ClientIDFile) ||
			!upstreamFile(settings.ClientSecretFile) || !optionalProbeFile(settings.CAFile) {
			return errors.New("invalid OAuth client name or file paths")
		}
		if err := uniqueNames("OAuth scopes", settings.Scopes, false, validOAuthScope); err != nil {
			return err
		}
		if err := uniqueNames(
			"OAuth allowedURLs",
			settings.AllowedURLs,
			true,
			func(value string) bool {
				u, err := url.Parse(value)
				return err == nil && validHostOrIP(u.Hostname())
			},
		); err != nil {
			return err
		}
		settings.UserAgent = p.UserAgent
		client, err := probe.NewOAuth2Client(settings)
		if err != nil {
			return err
		}
		r.oauth[name] = client
	}
	return nil
}

func validOAuthScope(scope string) bool {
	return scope != "" && !strings.ContainsFunc(scope, func(r rune) bool {
		return r < '!' || r > '~' || r == '"' || r == '\\'
	})
}

func validateServiceAccountTargets(targets []probe.ServiceAccountTarget) error {
	seen := make(map[string]bool)
	for _, target := range targets {
		if !validAccountOrigin(target.Origin) ||
			target.Path != "/readyz" || !validHostOrIP(target.SAN) {
			return errors.New("invalid service-account target")
		}
		dial, err := netip.ParseAddrPort(target.Dial)
		if err != nil || dial.Port() == 0 || dial.Addr().Zone() != "" || seen[target.Origin] {
			return errors.New("invalid or duplicate service-account target")
		}
		seen[target.Origin] = true
	}
	return nil
}

func validAccountOrigin(raw string) bool {
	u, err := url.Parse(raw)
	if !origin(u, err) || u.Path != "" || u.ForceQuery || !validHostOrIP(u.Hostname()) {
		return false
	}
	port, err := strconv.ParseUint(targetPort(u), 10, 16)
	return err == nil && port != 0
}

func targetPort(u *url.URL) string {
	if u == nil || u.Port() == "" {
		return "443"
	}
	return u.Port()
}

func validHostOrIP(host string) bool {
	ip, err := netip.ParseAddr(host)
	return (err == nil && ip.Zone() == "") || validHostName(host)
}

func optionalProbeFile(path string) bool { return path == "" || upstreamFile(path) }

func (r probeResources) loadGroup(path string) (ProbeGroup, error) {
	var out ProbeGroup
	info, err := os.Stat(path)
	if err != nil {
		return out, FileError("stat probe group", err)
	}
	if !info.Mode().IsRegular() {
		return out, errors.New("probe group must be a regular file")
	}
	f, err := os.Open(path)
	if err != nil {
		return out, FileError("open probe group", err)
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxCatalogBytes+1))
	if err != nil || len(data) > maxCatalogBytes {
		return out, errors.New("probe group exceeds read budget or cannot be read")
	}
	if err := UniqueJSON(data); err != nil {
		return out, fmt.Errorf("invalid probe group JSON: %s", JSONProblem(err))
	}
	var group probeGroupFile
	if err := decodeProbeObject(data, &group); err != nil {
		return out, err
	}
	if !Name(group.Name) || filepath.Base(path) != "probes-"+group.Name+".json" ||
		len(group.Items) == 0 {
		return out, errors.New("probe group must match its filename and contain items")
	}
	return r.compileGroup(group)
}

func decodeProbeObject(data []byte, target any) error {
	if !bytes.HasPrefix(bytes.TrimSpace(data), []byte("{")) {
		return errors.New("probe definition must be a JSON object")
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(target); err != nil {
		return fmt.Errorf("decode probe definition: %s", JSONProblem(err))
	}
	return nil
}

func probeFields(raw json.RawMessage) (map[string]json.RawMessage, error) {
	if err := decodeProbeObject(raw, &ProbeItem{}); err != nil {
		return nil, err
	}
	var input map[string]json.RawMessage
	if err := json.Unmarshal(raw, &input); err != nil {
		return nil, errors.New("invalid probe object")
	}
	fields := make(map[string]json.RawMessage, len(input))
	for name, value := range input {
		fields[strings.ToLower(name)] = value
	}
	return fields, nil
}

func (r probeResources) compileGroup(group probeGroupFile) (ProbeGroup, error) {
	out := ProbeGroup{Name: group.Name}
	var defaults map[string]json.RawMessage
	if group.Defaults != nil {
		var err error
		if defaults, err = probeFields(group.Defaults); err != nil {
			return out, fmt.Errorf("defaults: %w", err)
		}
		if _, exists := defaults["name"]; exists {
			return out, errors.New("defaults cannot set an item name")
		}
	}
	seen := make(map[string]bool)
	for index, raw := range group.Items {
		item, err := r.compileItem(group.Name, defaults, raw)
		if err != nil {
			return out, fmt.Errorf("item %d: %w", index+1, err)
		}
		if seen[item.Name] {
			return out, errors.New("duplicate probe item")
		}
		seen[item.Name] = true
		out.Items = append(out.Items, item)
	}
	return out, out.linkControls()
}

func (r probeResources) compileItem(
	group string,
	defaults map[string]json.RawMessage,
	raw json.RawMessage,
) (ProbeItem, error) {
	var item ProbeItem
	fields, err := probeFields(raw)
	if err != nil {
		return item, err
	}
	fields, err = applyProbeDefaults(defaults, fields)
	if err != nil {
		return item, err
	}
	data, err := json.Marshal(fields)
	if err != nil {
		return item, errors.New("cannot apply probe defaults")
	}
	if err := decodeProbeObject(data, &item); err != nil {
		return item, err
	}
	if err := item.validate(group, fields); err != nil {
		return item, err
	}
	item.Run, err = r.build(item)
	if err != nil {
		return item, err
	}
	return item, item.linkInternet(r.config.ServiceAccountTargets)
}

// An item overrides named expectations individually. Lists and alternative
// modes such as auth and answers are replaced as a whole.
func applyProbeDefaults(
	defaults, item map[string]json.RawMessage,
) (map[string]json.RawMessage, error) {
	fields := make(map[string]json.RawMessage, len(defaults)+len(item))
	maps.Copy(fields, defaults)
	maps.Copy(fields, item)
	if defaults["expect"] != nil && item["expect"] != nil {
		expected := map[string]json.RawMessage{}
		for _, data := range []json.RawMessage{defaults["expect"], item["expect"]} {
			var values map[string]json.RawMessage
			if err := decodeProbeObject(data, &values); err != nil {
				return nil, err
			}
			for key, value := range values {
				expected[strings.ToLower(key)] = value
			}
		}
		value, err := json.Marshal(expected)
		if err != nil {
			return nil, errors.New("cannot apply probe expectation defaults")
		}
		fields["expect"] = value
	}
	return fields, nil
}

func (g ProbeGroup) linkControls() error {
	items := make(map[string]*ProbeItem, len(g.Items))
	for index := range g.Items {
		item := &g.Items[index]
		items[item.Name] = item
	}
	for index := range g.Items {
		item := &g.Items[index]
		if item.Control == "" {
			continue
		}
		control := items[item.Control]
		if control == nil || control.Kind != schemeHTTP || control.Identity != "allowed" ||
			control.URL != item.URL || control.Resolver != item.Resolver || control.ConnectTo != item.ConnectTo {
			return errors.New(
				"control must use the allowed identity at the same URL, resolver and connectTo",
			)
		}
		if control.Gate == "" {
			control.Gate = g.Route() + "/" + control.Name
		}
		if !slices.Contains(item.DependsOn, control.Gate) {
			item.DependsOn = append(item.DependsOn, control.Gate)
		}
	}
	return nil
}

type kindFields struct {
	options, expect string
}

var probeKinds = map[string]kindFields{
	schemeHTTP: {
		"url method body headers redirects identity auth nonjson cafile servername control",
		"status body maxlatencyms certmindays tls keyexchange certificatekey",
	},
	"tcp": {"address send", "expectprefix expectcontains maxlatencyms"},
	"tls": {
		"address cafile servername",
		"certmindays maxlatencyms keyexchange certificatekey",
	},
	probeDNS:    {"server protocol queryname type", "answers maxlatencyms"},
	"ssh":       {"address knownhostsfile", "maxlatencyms"},
	probeDomain: {"domain baseurl cafile", "mindays nameservers"},
}

func (i *ProbeItem) validate(group string, fields map[string]json.RawMessage) error {
	kind, exists := probeKinds[i.Kind]
	if !Name(i.Name) || !exists {
		return errors.New("invalid probe name or kind")
	}
	common := "name kind intervalseconds timeoutseconds resolver ipfamily connectto gate dependson alert expect "
	if err := allowedProbeFields(fields, common+kind.options); err != nil {
		return err
	}
	if raw, present := fields["expect"]; present {
		var expected map[string]json.RawMessage
		if err := decodeProbeObject(raw, &expected); err != nil {
			return err
		}
		if err := allowedProbeFields(expected, kind.expect); err != nil {
			return err
		}
	}
	if err := i.defaultSchedule(group); err != nil {
		return err
	}
	return i.validateCommon()
}

func (i *ProbeItem) validateCommon() error {
	if i.Gate != "" && !Name(i.Gate) {
		return errors.New("invalid probe gate")
	}
	if err := uniqueNames("dependsOn", i.DependsOn, false, Name); err != nil {
		return err
	}
	i.Resolver = orDefaultString(i.Resolver, "public")
	i.IPFamily = orDefaultString(i.IPFamily, "any")
	if !slices.Contains([]string{"public", "cluster", "system"}, i.Resolver) ||
		!slices.Contains([]string{"any", "4", "6"}, i.IPFamily) {
		return errors.New("invalid probe resolver or ipFamily")
	}
	if i.ConnectTo != "" {
		ip, err := netip.ParseAddr(i.ConnectTo)
		if err != nil || ip.Zone() != "" || i.Kind == probeDNS {
			return errors.New("invalid probe connectTo")
		}
	}
	if !optionalProbeFile(i.CAFile) || !optionalProbeFile(i.KnownHostsFile) ||
		(i.ServerName != "" && !validHostOrIP(i.ServerName)) {
		return errors.New("invalid probe file path or serverName")
	}
	return cmp.Or(i.validatePostQuantum(), i.validateRefusal())
}

// validatePostQuantum checks the handshake expectations. A refusal probe
// never completes a handshake, so it cannot hold them.
func (i *ProbeItem) validatePostQuantum() error {
	if i.Expect.KeyExchange != "" && i.Expect.KeyExchange != probe.KeyExchangeHybrid ||
		i.Expect.CertificateKey != "" && i.Expect.CertificateKey != probe.CertificateKeyInterim {
		return errors.New("invalid keyExchange or certificateKey expectation")
	}
	if i.Expect.TLS != "" && (i.Expect.KeyExchange != "" || i.Expect.CertificateKey != "") {
		return errors.New(
			"a client certificate refusal cannot expect keyExchange or certificateKey",
		)
	}
	return nil
}

func allowedProbeFields(fields map[string]json.RawMessage, allowed string) error {
	keys := strings.Fields(allowed)
	for name, value := range fields {
		if bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			return errors.New("probe fields cannot be null")
		}
		if !slices.Contains(keys, strings.ToLower(name)) {
			return errors.New("field is unsupported for this probe kind")
		}
	}
	return nil
}

func (i *ProbeItem) defaultSchedule(group string) error {
	if i.Alert == "" {
		i.Alert = i.defaultPolicy(group)
	}
	if _, ok := builtinPolicies()[i.Alert]; !ok {
		return errors.New("unknown probe alert policy")
	}
	interval := int(probe.DefaultInterval / time.Second)
	switch i.Alert {
	case policyAccess, policyHosts:
		interval = 300
	case policyDomain:
		interval = 3600
	}
	i.IntervalSeconds = orDefault(i.IntervalSeconds, interval)
	i.TimeoutSeconds = orDefault(i.TimeoutSeconds, int(probe.DefaultTimeout/time.Second))
	if i.IntervalSeconds < 1 || i.IntervalSeconds > maxSeconds ||
		i.TimeoutSeconds < 1 || i.TimeoutSeconds > i.IntervalSeconds {
		return errors.New(
			"probe timeout and interval must be positive and timeout must not exceed interval",
		)
	}
	return nil
}

func (i *ProbeItem) defaultPolicy(group string) string {
	switch {
	case i.Kind == probeDomain:
		return policyDomain
	case i.Kind == probeDNS || group == "kubernetes-api" || (i.Auth != nil && i.Auth.ServiceAccount):
		return "fast"
	case group == policyAccess || i.Expect.TLS == "client_cert_required":
		return policyAccess
	case group == "ingress":
		return "ingress"
	case group == policyHosts:
		return policyHosts
	case group == "t3-mesh":
		return "quick"
	default:
		return "service"
	}
}

func (i *ProbeItem) validateRefusal() error {
	refusal := i.Expect.TLS == "client_cert_required"
	if i.Expect.TLS != "" && !refusal {
		return errors.New("invalid HTTP TLS expectation")
	}
	if refusal != (i.Control != "") || i.Control != "" && !Name(i.Control) {
		return errors.New("control is required exactly for client certificate refusal")
	}
	return nil
}

func (i *ProbeItem) linkInternet(targets []probe.ServiceAccountTarget) error {
	depends := slices.Contains(i.DependsOn, InternetGate)
	switch {
	case i.internetPath(targets):
		if !depends {
			i.DependsOn = append(i.DependsOn, InternetGate)
		}
	case depends:
		return errors.New("probe path does not use the internet gate")
	}
	return nil
}

func (i *ProbeItem) internetPath(targets []probe.ServiceAccountTarget) bool {
	target := i.dialHost(targets)
	if addr, err := netip.ParseAddr(target); err == nil {
		addr = addr.Unmap()
		return addr.IsGlobalUnicast() && !addr.IsPrivate() && !sharedAddressSpace.Contains(addr)
	}
	return i.Resolver == "public"
}

var sharedAddressSpace = netip.MustParsePrefix("100.64.0.0/10")

func (i *ProbeItem) dialHost(targets []probe.ServiceAccountTarget) string {
	if i.ConnectTo != "" {
		return i.ConnectTo
	}
	if i.Auth != nil && i.Auth.ServiceAccount {
		if u, err := url.Parse(i.URL); err == nil {
			for _, target := range targets {
				if target.Origin == u.Scheme+"://"+u.Host {
					return probeAddressHost(target.Dial)
				}
			}
		}
	}
	return i.configuredHost()
}

func (i *ProbeItem) configuredHost() string {
	switch i.Kind {
	case schemeHTTP, probeDomain:
		rawURL := i.URL
		if i.Kind == probeDomain {
			rawURL = i.BaseURL
		}
		if u, err := url.Parse(rawURL); err == nil {
			return u.Hostname()
		}
	case probeDNS:
		return probeAddressHost(i.Server)
	default:
		return probeAddressHost(i.Address)
	}
	return ""
}

func probeAddressHost(address string) string {
	if host, _, err := net.SplitHostPort(address); err == nil {
		return host
	}
	return address
}

func (r probeResources) build(i ProbeItem) (probe.Probe, error) {
	if !validHostOrIP(i.configuredHost()) {
		return nil, errors.New("invalid probe target host")
	}
	resolver := r.resolvers[i.Resolver]
	tls := probe.TLSOptions{
		CAFile:         i.CAFile,
		ServerName:     i.ServerName,
		CertMinDays:    i.Expect.CertMinDays,
		KeyExchange:    i.Expect.KeyExchange,
		CertificateKey: i.Expect.CertificateKey,
	}
	switch i.Kind {
	case schemeHTTP:
		return r.http(i, tls, resolver)
	case "tcp":
		return probe.NewTCP(probe.TCPConfig{
			Address:        i.Address,
			IPFamily:       i.IPFamily,
			ConnectTo:      i.ConnectTo,
			Send:           i.Send,
			ExpectPrefix:   i.Expect.ExpectPrefix,
			ExpectContains: i.Expect.ExpectContains,
			MaxLatencyMs:   i.Expect.MaxLatencyMs,
		}, resolver, nil)
	case "tls":
		return probe.NewTLS(probe.TLSConfig{
			TLSOptions: tls, Address: i.Address, IPFamily: i.IPFamily, ConnectTo: i.ConnectTo,
			MaxLatencyMs: i.Expect.MaxLatencyMs,
		}, resolver, nil)
	case probeDNS:
		var answers ProbeAnswers
		if i.Expect.Answers != nil {
			answers = *i.Expect.Answers
			if answers.Exact == nil && answers.Allowed == nil {
				return nil, errors.New("DNS answers requires exact or allowed")
			}
		}
		return probe.NewDNS(probe.DNSConfig{
			Server:       i.Server,
			Protocol:     i.Protocol,
			Name:         i.QueryName,
			Type:         i.Type,
			IPFamily:     i.IPFamily,
			Exact:        answers.Exact,
			Allowed:      answers.Allowed,
			MaxLatencyMs: i.Expect.MaxLatencyMs,
		}, nil)
	case "ssh":
		return probe.NewSSH(probe.SSHConfig{
			Address: i.Address, KnownHostsFile: orDefaultString(i.KnownHostsFile, ProbeKnownHosts),
			IPFamily: i.IPFamily, ConnectTo: i.ConnectTo, MaxLatencyMs: i.Expect.MaxLatencyMs,
		}, resolver, nil)
	default:
		return probe.NewDomain(probe.DomainConfig{
			Domain: i.Domain, BaseURL: i.BaseURL, CAFile: i.CAFile, IPFamily: i.IPFamily,
			ConnectTo: i.ConnectTo, MinDays: i.Expect.MinDays, Nameservers: i.Expect.Nameservers,
			UserAgent: r.config.UserAgent,
		}, resolver, nil)
	}
}

func (r probeResources) http(
	i ProbeItem,
	tls probe.TLSOptions,
	resolver probe.Resolver,
) (probe.Probe, error) {
	cfg := probe.HTTPConfig{
		TLSOptions:  tls,
		URL:         i.URL,
		Method:      i.Method,
		RequestBody: i.Body,
		Headers: make(
			http.Header,
		),
		Redirects:          i.Redirects,
		IPFamily:           i.IPFamily,
		ConnectTo:          i.ConnectTo,
		Status:             i.Expect.Status,
		Body:               i.Expect.Body,
		NonJSON:            i.NonJSON,
		MaxLatencyMs:       i.Expect.MaxLatencyMs,
		ClientCertRequired: i.Expect.TLS != "",
		Control:            i.Control,
		UserAgent:          r.config.UserAgent,
	}
	for key, value := range i.Headers {
		cfg.Headers.Set(key, value)
	}
	if i.Identity != "" && i.Identity != "none" {
		identity, ok := r.config.Identities[i.Identity]
		if !ok {
			return nil, errors.New("unknown probe identity")
		}
		cfg.Identity = &identity
	}
	if i.Auth != nil {
		if err := r.auth(i.Auth, &cfg); err != nil {
			return nil, err
		}
	}
	return probe.NewHTTP(cfg, resolver, nil)
}

func (r probeResources) auth(auth *ProbeAuth, cfg *probe.HTTPConfig) error {
	modes := 0
	if auth.OAuth2 != "" {
		modes++
		cfg.OAuth2 = r.oauth[auth.OAuth2]
		if cfg.OAuth2 == nil {
			return errors.New("unknown probe OAuth client")
		}
	}
	if auth.ServiceAccount {
		modes++
		cfg.ServiceAccount = &probe.ServiceAccountConfig{
			TokenFile: accountDirectory + "token", CAFile: accountDirectory + "ca.crt",
			Targets: r.config.ServiceAccountTargets,
		}
	}
	if modes != 1 {
		return errors.New("probe auth requires exactly one mode")
	}
	return nil
}

// Package config loads Argus's strict JSON configuration.
//
// Unknown fields are rejected. Every field added after a chart release must be
// optional with a safe default, so an edge image accepts the configuration the
// latest released chart renders.
package config

import (
	"bytes"
	"cmp"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/zekihan/argus/internal/keypolicy"
)

const maxSeconds = 366 * 24 * 3600

// Schedule overrides the global collection timing for one check.
type Schedule struct {
	IntervalSeconds          int `json:"intervalSeconds,omitempty"`
	CollectionTimeoutSeconds int `json:"collectionTimeoutSeconds,omitempty"`
	MaxSampleAgeSeconds      int `json:"maxSampleAgeSeconds,omitempty"`
}

type TLS struct {
	CertFile string `json:"certFile"`
	KeyFile  string `json:"keyFile"`
}

type State struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

type Store struct {
	Path             string          `json:"path,omitempty"`
	RetentionDays    int             `json:"retentionDays,omitempty"`
	ImportLedgerFrom *NamespacedName `json:"importLedgerFrom,omitempty"`
}

type NamespacedName struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

func (n NamespacedName) Key() string { return n.Namespace + "/" + n.Name }

type Repository struct {
	MaxAgeSeconds int `json:"maxAgeSeconds,omitempty"`
}

type Cluster struct {
	Namespace string                `json:"namespace"`
	Name      string                `json:"name"`
	Repos     map[string]Repository `json:"repos"`
}

type PGBackRest struct {
	Schedule
	AlertSettings

	MaxAgeSeconds int       `json:"maxAgeSeconds,omitempty"`
	Clusters      []Cluster `json:"clusters"`
}

type PVCs struct {
	Schedule
	AlertSettings

	StorageClasses     []string         `json:"storageClasses"`
	ExpectedNodes      []string         `json:"expectedNodes"`
	Expected           []NamespacedName `json:"expected,omitempty"`
	AllowUnmounted     []NamespacedName `json:"allowUnmounted,omitempty"`
	UsedPercent        int              `json:"usedPercent,omitempty"`
	MaxStatsAgeSeconds int              `json:"maxStatsAgeSeconds,omitempty"`
}

type Postgres struct {
	Schedule
	AlertSettings

	Clusters []NamespacedName `json:"clusters"`
}

type Longhorn struct {
	Schedule
	AlertSettings

	Namespace                 string   `json:"namespace"`
	ExpectedPVCs              []string `json:"expectedPVCs"`
	BackupGroup               string   `json:"backupGroup,omitempty"`
	MaxBackupAgeSeconds       int      `json:"maxBackupAgeSeconds"`
	SystemBackupMaxAgeSeconds int      `json:"systemBackupMaxAgeSeconds"`
	SystemBackupGraceSeconds  int      `json:"systemBackupGraceSeconds,omitempty"`
}

type CronJob struct {
	Namespace              string `json:"namespace"`
	Name                   string `json:"name"`
	MaxAgeSeconds          int    `json:"maxAgeSeconds"`
	MaxRunSeconds          int    `json:"maxRunSeconds,omitempty"`
	MaxConsecutiveFailures int    `json:"maxConsecutiveFailures,omitempty"`
}

func (c CronJob) Key() string { return c.Namespace + "/" + c.Name }

type CronJobs struct {
	Schedule
	AlertSettings

	Items []CronJob `json:"items"`
}

type Certificates struct {
	Schedule
	AlertSettings

	Expected              []NamespacedName `json:"expected,omitempty"`
	ExcludeIssuers        []string         `json:"excludeIssuers,omitempty"`
	NotReadySeconds       int              `json:"notReadySeconds,omitempty"`
	RenewalOverdueSeconds int              `json:"renewalOverdueSeconds,omitempty"`
	ExpiryDays            int              `json:"expiryDays,omitempty"`
	// IssuerExpiryDays overrides ExpiryDays for certificates of the named
	// issuer, such as short-lived certificates that never hold 14 days.
	IssuerExpiryDays map[string]int `json:"issuerExpiryDays,omitempty"`
	// KeyPolicy "interim" adds the key dimension: the latest issued leaf's
	// key must be P-384, P-521, RSA of at least 4096 bits or ML-DSA.
	KeyPolicy string `json:"keyPolicy,omitempty"`
	// KeyExceptions are certificates whose key the policy does not judge.
	KeyExceptions []NamespacedName `json:"keyExceptions,omitempty"`
}

type PKI struct {
	Schedule
	AlertSettings

	RootNamespace        string           `json:"rootNamespace,omitempty"`
	RootName             string           `json:"rootName,omitempty"`
	IssuerName           string           `json:"issuerName,omitempty"`
	RootSHA256           string           `json:"rootSHA256"`
	RootSPKI             string           `json:"rootSPKI,omitempty"`
	ExpectedCertificates []NamespacedName `json:"expectedCertificates"`
	ExpectedBundles      []string         `json:"expectedBundles,omitempty"`
	LeafDays             int              `json:"leafDays,omitempty"`
	MarginDays           int              `json:"marginDays,omitempty"`
}

type ExternalSecrets struct {
	Schedule
	AlertSettings

	ExpectedExternalSecrets        []NamespacedName `json:"expectedExternalSecrets,omitempty"`
	ExpectedClusterExternalSecrets []string         `json:"expectedClusterExternalSecrets,omitempty"`
	ExpectedSecretStores           []NamespacedName `json:"expectedSecretStores,omitempty"`
	ExpectedClusterSecretStores    []string         `json:"expectedClusterSecretStores,omitempty"`
	RefreshGraceSeconds            int              `json:"refreshGraceSeconds,omitempty"`
}

type ArgoCD struct {
	Schedule
	AlertSettings

	Namespace                 string   `json:"namespace"`
	Expected                  []string `json:"expected,omitempty"`
	AutomatedOutOfSyncSeconds int      `json:"automatedOutOfSyncSeconds,omitempty"`
	ManualOutOfSyncSeconds    int      `json:"manualOutOfSyncSeconds,omitempty"`
	ProgressingSeconds        int      `json:"progressingSeconds,omitempty"`
}

// defaultPBSMaxAgeSeconds is 26h: a nightly vzdump may finish after midnight.
const defaultPBSMaxAgeSeconds = 26 * 3600

// defaultPBSVerifyMaxAgeSeconds is 32 days: a verify job re-verifies snapshots
// after 30 days, so its oldest verification may be a day or two older, and
// every store still has an integrity check within 35 days.
const defaultPBSVerifyMaxAgeSeconds = 32 * 86400

// defaultPBSVerifyGraceSeconds is 2 days: a new snapshot waits for the next
// daily verify job before it counts as unverified.
const defaultPBSVerifyGraceSeconds = 2 * 86400

// defaultPBSVerifyJobMaxAgeSeconds is 8 days, so a weekly verify job that slips
// by a day still passes.
const defaultPBSVerifyJobMaxAgeSeconds = 8 * 86400

// PBSMaxAgeOverride replaces maxAgeSeconds for backup groups whose key matches
// Match. Match is store/type/id; * and ? Apply inside one segment and do not
// cross a slash. The first listed override is not special: overlapping matches
// are rejected.
type PBSMaxAgeOverride struct {
	Match         string `json:"match"`
	MaxAgeSeconds int    `json:"maxAgeSeconds"`
}

// PBS is the Proxmox Backup Server backup-group check.
type PBS struct {
	Schedule
	AlertSettings

	URL             string              `json:"url"`
	TokenFile       string              `json:"tokenFile"`
	CAFile          string              `json:"caFile,omitempty"`
	Fingerprint     string              `json:"fingerprint,omitempty"`
	MaxAgeSeconds   int                 `json:"maxAgeSeconds,omitempty"`
	MaxAgeOverrides []PBSMaxAgeOverride `json:"maxAgeOverrides,omitempty"`
	Expected        []string            `json:"expected,omitempty"`
	Exclude         []string            `json:"exclude,omitempty"`
	// VerifyMaxAgeSeconds bounds the age of a group's oldest snapshot verification.
	VerifyMaxAgeSeconds int `json:"verifyMaxAgeSeconds,omitempty"`
	// VerifyGraceSeconds is how long a new snapshot may stay unverified.
	VerifyGraceSeconds int `json:"verifyGraceSeconds,omitempty"`
	// VerifyJobMaxAgeSeconds bounds the age of a datastore's latest OK verify job run.
	VerifyJobMaxAgeSeconds int `json:"verifyJobMaxAgeSeconds,omitempty"`
}

type Nodes struct {
	Schedule
	AlertSettings

	Expected                    []string `json:"expected"`
	PersistSeconds              int      `json:"persistSeconds,omitempty"`
	Metrics                     *bool    `json:"metrics,omitempty"`
	CPUPercent                  int      `json:"cpuPercent,omitempty"`
	MemoryPercent               int      `json:"memoryPercent,omitempty"`
	LonghornNamespace           string   `json:"longhornNamespace,omitempty"`
	LonghornMinAvailablePercent int      `json:"longhornMinAvailablePercent,omitempty"`
}

// MetricsEnabled reports whether metrics.k8s.io usage is evaluated (default true).
func (n *Nodes) MetricsEnabled() bool { return n.Metrics == nil || *n.Metrics }

type Host struct {
	Name    string   `json:"name"`
	Address string   `json:"address"`
	Expects []string `json:"expects,omitempty"`
	// KeyExchange overrides Hosts.KeyExchange for this host; "classical"
	// turns the requirement off.
	KeyExchange string `json:"keyExchange,omitempty"`
}

// SSH key exchange requirements of the hosts check.
const (
	// KeyExchangeClassical places no requirement on the key exchange.
	KeyExchangeClassical = "classical"
	// KeyExchangeHybrid offers only the hybrid ML-KEM key exchange.
	KeyExchangeHybrid = "hybrid"
	// KeyExchangeHybridOnly also requires the host to refuse a client that
	// offers only classical key exchanges.
	KeyExchangeHybridOnly = "hybrid_only"
)

type Hosts struct {
	Schedule
	AlertSettings

	User           string `json:"user,omitempty"`
	PrivateKeyFile string `json:"privateKeyFile"`
	KnownHostsFile string `json:"knownHostsFile"`
	TimeoutSeconds int    `json:"timeoutSeconds,omitempty"`
	Concurrency    int    `json:"concurrency,omitempty"`
	// KeyExchange is every host's default: "" or "classical", "hybrid" or
	// "hybrid_only".
	KeyExchange string `json:"keyExchange,omitempty"`
	Hosts       []Host `json:"hosts"`
}

// EffectiveKeyExchange is host's requirement, or "" for none.
func (h *Hosts) EffectiveKeyExchange(host Host) string {
	mode := cmp.Or(host.KeyExchange, h.KeyExchange)
	if mode == KeyExchangeClassical {
		return ""
	}
	return mode
}

func validKeyExchange(mode string) bool {
	return slices.Contains(
		[]string{"", KeyExchangeClassical, KeyExchangeHybrid, KeyExchangeHybridOnly},
		mode,
	)
}

var hostLabel = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]*[A-Za-z0-9])?$`)

type DoH struct {
	Schedule
	AlertSettings

	URL          string `json:"url"`
	Name         string `json:"name"`
	ExpectedIPv4 string `json:"expectedIPv4"`
	DNSResolver  string `json:"dnsResolver,omitempty"`
}

// validHostName reports whether name is a valid DNS hostname.
func validHostName(name string) bool {
	name = strings.TrimSuffix(name, ".")
	if len(name) == 0 || len(name) > 253 {
		return false
	}
	for label := range strings.SplitSeq(name, ".") {
		if len(label) > 63 || !hostLabel.MatchString(label) {
			return false
		}
	}
	return true
}

func (d *DoH) validate() error {
	u, err := url.Parse(d.URL)
	if err != nil || u.Scheme != schemeHTTPS || u.Hostname() == "" || u.User != nil ||
		u.RawQuery != "" ||
		u.Fragment != "" {
		return errors.New("url must be an HTTPS URL without credentials, query or fragment")
	}
	if d.DNSResolver != "" {
		host, port, err := net.SplitHostPort(d.DNSResolver)
		if err != nil || net.ParseIP(host) == nil || port != "53" {
			return errors.New("dnsResolver must be an IP address on port 53")
		}
	}
	if !validHostName(d.Name) {
		return errors.New("name must be a DNS hostname")
	}
	if ip := net.ParseIP(d.ExpectedIPv4); ip == nil || ip.To4() == nil {
		return errors.New("expectedIPv4 must be an IPv4 address")
	}
	return nil
}

// Checks holds one optional section per check. An absent section disables it.
type Checks struct {
	DoH             *DoH             `json:"doh,omitempty"`
	PVCs            *PVCs            `json:"pvcs,omitempty"`
	Hosts           *Hosts           `json:"hosts,omitempty"`
	Nodes           *Nodes           `json:"nodes,omitempty"`
	Postgres        *Postgres        `json:"postgres,omitempty"`
	PGBackRest      *PGBackRest      `json:"pgbackrest,omitempty"`
	Longhorn        *Longhorn        `json:"longhorn,omitempty"`
	CronJobs        *CronJobs        `json:"cronjobs,omitempty"`
	Certificates    *Certificates    `json:"certificates,omitempty"`
	PKI             *PKI             `json:"pki,omitempty"`
	ExternalSecrets *ExternalSecrets `json:"externalsecrets,omitempty"`
	ArgoCD          *ArgoCD          `json:"argocd,omitempty"`
	PBS             *PBS             `json:"pbs,omitempty"`
	Upstreams       *Upstreams       `json:"upstreams,omitempty"`
	CT              *CT              `json:"ct,omitempty"`
	TrueNAS         *TrueNAS         `json:"truenas,omitempty"`
}

type Config struct {
	ListenAddress            string         `json:"listenAddress"`
	MetricsAddress           string         `json:"metricsAddress,omitempty"`
	UIAddress                string         `json:"uiAddress,omitempty"`
	PublicAddress            string         `json:"publicAddress,omitempty"`
	AccessControl            *AccessControl `json:"accessControl,omitempty"`
	TokenFile                string         `json:"tokenFile"`
	TLS                      *TLS           `json:"tls,omitempty"`
	State                    State          `json:"state"`
	Probes                   *Probes        `json:"probes,omitempty"`
	Alerting                 *Alerting      `json:"alerting,omitempty"`
	Store                    *Store         `json:"store,omitempty"`
	PollIntervalSeconds      int            `json:"pollIntervalSeconds"`
	MaxSampleAgeSeconds      int            `json:"maxSampleAgeSeconds"`
	RequestTimeoutSeconds    int            `json:"requestTimeoutSeconds"`
	CollectionTimeoutSeconds int            `json:"collectionTimeoutSeconds"`
	Checks                   Checks         `json:"checks"`
}

func Default() Config {
	return Config{ //nolint:gosec // Path name only, no credential.
		ListenAddress:            ":8443",
		MetricsAddress:           ":9090",
		TokenFile:                "/var/run/argus-auth/token",
		State:                    State{Namespace: "argus", Name: "argus-state"},
		PollIntervalSeconds:      60,
		MaxSampleAgeSeconds:      180,
		RequestTimeoutSeconds:    10,
		CollectionTimeoutSeconds: 45,
	}
}

// Load reads, strictly decodes, defaults and validates a configuration file.
func Load(path string) (Config, error) {
	c := Default()
	f, err := os.Open(path)
	if err != nil {
		return c, FileError("open configuration", err)
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, 1024*1024+1))
	if err != nil || len(data) > 1024*1024 {
		return c, errors.New("configuration exceeds read budget or cannot be read")
	}
	return Parse(data)
}

// Parse strictly decodes, defaults and validates a JSON configuration object.
func Parse(data []byte) (Config, error) {
	c := Default()
	if err := UniqueJSON(data); err != nil {
		return c, fmt.Errorf("invalid configuration JSON: %s", JSONProblem(err))
	}
	if !bytes.HasPrefix(bytes.TrimSpace(data), []byte("{")) {
		return c, errors.New("configuration must be a JSON object")
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(&c); err != nil {
		return c, fmt.Errorf("decode configuration: %s", JSONProblem(err))
	}
	c.ApplyDefaults()
	return c, c.Validate()
}

// ApplyDefaults fills optional fields with their documented defaults.
func (c *Config) ApplyDefaults() {
	if c.Alerting != nil {
		c.Alerting.applyDefaults()
	}
	if c.Store != nil {
		c.Store.Path = orDefaultString(c.Store.Path, "/data/argus.db")
		c.Store.RetentionDays = orDefault(c.Store.RetentionDays, 7)
	}
	k := &c.Checks
	if p := k.PVCs; p != nil {
		p.UsedPercent = orDefault(p.UsedPercent, 80)
		p.MaxStatsAgeSeconds = orDefault(p.MaxStatsAgeSeconds, 300)
	}
	if p := k.PGBackRest; p != nil && p.MaxAgeSeconds == 0 {
		p.MaxAgeSeconds = 28800
	}
	if l := k.Longhorn; l != nil && l.BackupGroup == "" {
		l.BackupGroup = "backup"
	}
	if j := k.CronJobs; j != nil {
		defaultCronJobItems(j)
	}
	if x := k.Certificates; x != nil {
		x.NotReadySeconds = orDefault(x.NotReadySeconds, 3600)
		x.RenewalOverdueSeconds = orDefault(x.RenewalOverdueSeconds, 86400)
		x.ExpiryDays = orDefault(x.ExpiryDays, 14)
	}
	if p := k.PKI; p != nil {
		p.RootNamespace = orDefaultString(p.RootNamespace, "cert-manager")
		p.RootName = orDefaultString(p.RootName, "selfsigned-ca")
		p.IssuerName = orDefaultString(p.IssuerName, "selfsigned-ca-issuer")
		p.LeafDays = orDefault(p.LeafDays, 90)
		p.MarginDays = orDefault(p.MarginDays, 90)
	}
	if e := k.ExternalSecrets; e != nil {
		e.RefreshGraceSeconds = orDefault(e.RefreshGraceSeconds, 600)
	}
	if a := k.ArgoCD; a != nil {
		a.AutomatedOutOfSyncSeconds = orDefault(a.AutomatedOutOfSyncSeconds, 900)
		a.ManualOutOfSyncSeconds = orDefault(a.ManualOutOfSyncSeconds, 7*24*3600)
		a.ProgressingSeconds = orDefault(a.ProgressingSeconds, 900)
	}
	if u := k.Upstreams; u != nil {
		u.applyDefaults(c)
	}
	c.applyDefaultsRest()
}

// defaultCronJobItems fills per-item CronJob defaults.
func defaultCronJobItems(j *CronJobs) {
	for i := range j.Items {
		if j.Items[i].MaxRunSeconds == 0 {
			j.Items[i].MaxRunSeconds = 3600
		}
		if j.Items[i].MaxConsecutiveFailures == 0 {
			j.Items[i].MaxConsecutiveFailures = 2
		}
	}
}

func orDefault(value, fallback int) int {
	if value == 0 {
		return fallback
	}
	return value
}

func orDefaultString(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}

var (
	dnsLabel     = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)
	dnsSubdomain = regexp.MustCompile(
		`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`,
	)
	repoName = regexp.MustCompile(`^repo[1-4]$`)
	hex64    = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// Name reports whether s is a Kubernetes DNS label (namespace and most object names).
func Name(s string) bool { return len(s) <= 63 && dnsLabel.MatchString(s) }

// Object reports whether s is a Kubernetes DNS subdomain object name.
func Object(s string) bool { return len(s) <= 253 && dnsSubdomain.MatchString(s) }

// Repo reports whether s is a pgBackRest repository name.
func Repo(s string) bool { return repoName.MatchString(s) }

// HostDimensions are the probe fields a host may declare in expects.
var HostDimensions = []string{
	"disk",
	"inodes",
	"memory",
	"swap",
	"load",
	"cpu_pressure",
	"uptime",
	"failed_units",
	"zfs",
	"time_sync",
	"ups",
}

func (c *Config) Validate() error {
	if err := c.validateListeners(); err != nil {
		return err
	}
	if err := c.validateTokens(); err != nil {
		return err
	}
	if !Name(c.State.Namespace) || !Object(c.State.Name) {
		return errors.New("state must name a ConfigMap namespace and name")
	}
	if err := timing(
		"",
		c.PollIntervalSeconds,
		c.CollectionTimeoutSeconds,
		c.MaxSampleAgeSeconds,
		c.RequestTimeoutSeconds,
	); err != nil {
		return err
	}
	if c.PublicAddress != "" && c.Store == nil {
		return errors.New("publicAddress requires store for watchdog health")
	}
	if c.Store != nil {
		if err := c.Store.validate(); err != nil {
			return err
		}
	}
	if c.Probes != nil {
		if err := c.Probes.load(); err != nil {
			return fmt.Errorf("probes: %w", err)
		}
	}
	return c.validateChecks()
}

func (s Store) validate() error {
	if !absFile(s.Path) {
		return errors.New("store.path must be an absolute file path")
	}
	if s.RetentionDays < 1 || s.RetentionDays > 366 {
		return errors.New("store.retentionDays must be between 1 and 366")
	}
	if from := s.ImportLedgerFrom; from != nil && (!Name(from.Namespace) || !Object(from.Name)) {
		return errors.New("store.importLedgerFrom must name a ConfigMap namespace and name")
	}
	return nil
}

// validateHosts checks batch timing for the hosts check.
func validateHosts(h *Hosts, timeout int) error {
	// Hosts are probed in batches of concurrency, each bounded by
	// timeoutSeconds; every batch must fit the collection timeout, or
	// healthy hosts late in the queue would report timeouts.
	batches := (len(h.Hosts) + h.Concurrency - 1) / h.Concurrency
	if batches*h.TimeoutSeconds > timeout {
		return fmt.Errorf(
			"checks.hosts: %d batches of %d hosts at timeoutSeconds %d exceed collectionTimeoutSeconds %d",
			batches,
			h.Concurrency,
			h.TimeoutSeconds,
			timeout,
		)
	}
	return nil
}

func timing(prefix string, interval, timeout, maxAge, request int) error {
	for name, value := range map[string]int{
		"pollIntervalSeconds": interval, "maxSampleAgeSeconds": maxAge,
		"requestTimeoutSeconds": request, "collectionTimeoutSeconds": timeout,
	} {
		if value < 1 || value > maxSeconds {
			return fmt.Errorf("%s%s must be between 1 and 31622400", prefix, name)
		}
	}
	if request > timeout || interval+2*timeout >= maxAge {
		return fmt.Errorf(
			"%srequest timeout must fit collection timeout; poll interval plus two collection timeouts must be shorter than sample lifetime",
			prefix,
		)
	}
	return nil
}

// Timing resolves a check's effective interval, collection timeout and maximum sample age.
func (c *Config) Timing(s Schedule) (int, int, int) {
	interval := c.PollIntervalSeconds
	timeout := c.CollectionTimeoutSeconds
	maxAge := c.MaxSampleAgeSeconds
	if s.IntervalSeconds != 0 {
		interval = s.IntervalSeconds
	}
	if s.CollectionTimeoutSeconds != 0 {
		timeout = s.CollectionTimeoutSeconds
	}
	if s.MaxSampleAgeSeconds != 0 {
		maxAge = s.MaxSampleAgeSeconds
	}
	return interval, timeout, maxAge
}

// EnabledCheck names an enabled check section and its schedule.
type EnabledCheck struct {
	AlertSettings

	Name     string
	Schedule Schedule
	validate func() error
}

// Enabled lists the configured checks in a stable order.
func (c *Config) Enabled() []EnabledCheck {
	k := c.Checks
	var out []EnabledCheck
	add := func(present bool, name string, s func() (Schedule, AlertSettings), v func() error) {
		if present {
			schedule, alert := s()
			out = append(
				out,
				EnabledCheck{Name: name, Schedule: schedule, AlertSettings: alert, validate: v},
			)
		}
	}
	add(
		k.DoH != nil,
		"doh",
		func() (Schedule, AlertSettings) { return k.DoH.Schedule, k.DoH.AlertSettings },
		func() error { return k.DoH.validate() },
	)
	add(
		k.PVCs != nil,
		"pvcs",
		func() (Schedule, AlertSettings) { return k.PVCs.Schedule, k.PVCs.AlertSettings },
		func() error { return k.PVCs.validate() },
	)
	add(
		k.Hosts != nil,
		policyHosts,
		func() (Schedule, AlertSettings) { return k.Hosts.Schedule, k.Hosts.AlertSettings },
		func() error { return k.Hosts.validate() },
	)
	add(
		k.Nodes != nil,
		"nodes",
		func() (Schedule, AlertSettings) { return k.Nodes.Schedule, k.Nodes.AlertSettings },
		func() error { return k.Nodes.validate() },
	)
	add(
		k.Postgres != nil,
		"postgres",
		func() (Schedule, AlertSettings) { return k.Postgres.Schedule, k.Postgres.AlertSettings },
		func() error { return k.Postgres.validate() },
	)
	add(
		k.PGBackRest != nil,
		"pgbackrest",
		func() (Schedule, AlertSettings) { return k.PGBackRest.Schedule, k.PGBackRest.AlertSettings },
		func() error { return k.PGBackRest.validate() },
	)
	add(
		k.Longhorn != nil,
		"longhorn",
		func() (Schedule, AlertSettings) { return k.Longhorn.Schedule, k.Longhorn.AlertSettings },
		func() error { return k.Longhorn.validate() },
	)
	add(
		k.CronJobs != nil,
		"cronjobs",
		func() (Schedule, AlertSettings) { return k.CronJobs.Schedule, k.CronJobs.AlertSettings },
		func() error { return k.CronJobs.validate() },
	)
	add(
		k.Certificates != nil,
		"certificates",
		func() (Schedule, AlertSettings) { return k.Certificates.Schedule, k.Certificates.AlertSettings },
		func() error { return k.Certificates.validate() },
	)
	add(
		k.PKI != nil,
		"pki",
		func() (Schedule, AlertSettings) { return k.PKI.Schedule, k.PKI.AlertSettings },
		func() error { return k.PKI.validate() },
	)
	add(
		k.ExternalSecrets != nil,
		"externalsecrets",
		func() (Schedule, AlertSettings) { return k.ExternalSecrets.Schedule, k.ExternalSecrets.AlertSettings },
		func() error { return k.ExternalSecrets.validate() },
	)
	add(
		k.ArgoCD != nil,
		"argocd",
		func() (Schedule, AlertSettings) { return k.ArgoCD.Schedule, k.ArgoCD.AlertSettings },
		func() error { return k.ArgoCD.validate() },
	)
	add(
		k.PBS != nil,
		"pbs",
		func() (Schedule, AlertSettings) { return k.PBS.Schedule, k.PBS.AlertSettings },
		func() error { return k.PBS.validate() },
	)
	add(
		k.Upstreams != nil && k.Upstreams.Enabled,
		checkUpstreams,
		func() (Schedule, AlertSettings) { return k.Upstreams.Schedule, k.Upstreams.AlertSettings },
		func() error { return k.Upstreams.validate() },
	)
	add(
		k.CT != nil,
		checkCT,
		func() (Schedule, AlertSettings) { return k.CT.Schedule, k.CT.AlertSettings },
		func() error { return k.CT.validate() },
	)
	add(
		k.TrueNAS != nil,
		checkTrueNAS,
		func() (Schedule, AlertSettings) { return k.TrueNAS.Schedule, k.TrueNAS.AlertSettings },
		func() error { return k.TrueNAS.validate() },
	)
	return out
}

// applyDefaultsRest fills the remaining check section defaults.
func (c *Config) applyDefaultsRest() {
	k := &c.Checks
	if n := k.Nodes; n != nil {
		n.PersistSeconds = orDefault(n.PersistSeconds, 7200)
		n.CPUPercent = orDefault(n.CPUPercent, 90)
		n.MemoryPercent = orDefault(n.MemoryPercent, 90)
		n.LonghornMinAvailablePercent = orDefault(n.LonghornMinAvailablePercent, 10)
	}
	if h := k.Hosts; h != nil {
		h.User = orDefaultString(h.User, "argus")
		h.TimeoutSeconds = orDefault(h.TimeoutSeconds, 30)
		h.Concurrency = orDefault(h.Concurrency, 8)
	}
	if p := k.PBS; p != nil {
		p.MaxAgeSeconds = orDefault(p.MaxAgeSeconds, defaultPBSMaxAgeSeconds)
		p.VerifyMaxAgeSeconds = orDefault(p.VerifyMaxAgeSeconds, defaultPBSVerifyMaxAgeSeconds)
		p.VerifyGraceSeconds = orDefault(p.VerifyGraceSeconds, defaultPBSVerifyGraceSeconds)
		p.VerifyJobMaxAgeSeconds = orDefault(
			p.VerifyJobMaxAgeSeconds,
			defaultPBSVerifyJobMaxAgeSeconds,
		)
	}
	if x := k.CT; x != nil {
		x.applyDefaults(c)
	}
	if t := k.TrueNAS; t != nil {
		t.applyDefaults()
	}
}

// validateChecks validates each enabled check's timing and configuration.
func (c *Config) validateChecks() error {
	if u := c.Checks.Upstreams; u != nil && !u.Enabled {
		if err := u.validate(); err != nil {
			return fmt.Errorf("checks.upstreams: %w", err)
		}
	}
	for _, check := range c.Enabled() {
		interval, timeout, maxAge := c.Timing(check.Schedule)
		// Upstreams and ct validate their separate HTTP request timeouts.
		if check.Name != checkUpstreams && check.Name != checkCT {
			if err := timing(
				check.Name+".",
				interval,
				timeout,
				maxAge,
				c.RequestTimeoutSeconds,
			); err != nil {
				return err
			}
		}
		if err := check.validate(); err != nil {
			return fmt.Errorf("checks.%s: %w", check.Name, err)
		}
		if check.Name == policyHosts {
			if err := validateHosts(c.Checks.Hosts, timeout); err != nil {
				return err
			}
		}
		if check.Name == checkCT {
			if err := c.Checks.CT.validateDependencies(c); err != nil {
				return err
			}
		}
	}
	return c.validateAlerting()
}

func absFile(path string) bool {
	return filepath.IsAbs(path) && filepath.Base(path) != "." && filepath.Base(path) != "/"
}

func seconds(name string, value int, required bool) error {
	if (required && value < 1) || value < 0 || value > maxSeconds {
		return fmt.Errorf("%s must be between 1 and 31622400", name)
	}
	return nil
}

func uniqueNamespaced(field string, items []NamespacedName, required bool) error {
	if required && len(items) == 0 {
		return fmt.Errorf("%s must list an explicit inventory", field)
	}
	if len(items) > 5000 {
		return fmt.Errorf("%s exceeds 5000 entries", field)
	}
	seen := map[string]bool{}
	for _, item := range items {
		if !Name(item.Namespace) || !Object(item.Name) || seen[item.Key()] {
			return fmt.Errorf("invalid or duplicate %s entry: %s", field, item.Key())
		}
		seen[item.Key()] = true
	}
	return nil
}

func uniqueNames(field string, items []string, required bool, valid func(string) bool) error {
	if required && len(items) == 0 {
		return fmt.Errorf("%s must list an explicit inventory", field)
	}
	if len(items) > 5000 {
		return fmt.Errorf("%s exceeds 5000 entries", field)
	}
	seen := map[string]bool{}
	for _, item := range items {
		if !valid(item) || seen[item] {
			return fmt.Errorf("invalid or duplicate %s entry: %s", field, item)
		}
		seen[item] = true
	}
	return nil
}

func (p *PGBackRest) validate() error {
	if err := seconds("maxAgeSeconds", p.MaxAgeSeconds, true); err != nil {
		return err
	}
	if len(p.Clusters) == 0 || len(p.Clusters) > 1000 {
		return errors.New("clusters must contain an explicit inventory of 1 to 1000 clusters")
	}
	seen := map[string]bool{}
	for _, cluster := range p.Clusters {
		key := cluster.Namespace + "/" + cluster.Name
		if !Name(cluster.Namespace) || !Name(cluster.Name) || seen[key] || len(cluster.Repos) == 0 {
			return fmt.Errorf("invalid or duplicate cluster inventory: %s", key)
		}
		seen[key] = true
		for repo, override := range cluster.Repos {
			if !Repo(repo) || override.MaxAgeSeconds < 0 || override.MaxAgeSeconds > maxSeconds {
				return fmt.Errorf("invalid repository or freshness override: %s/%s", key, repo)
			}
		}
	}
	return nil
}

func (p *Postgres) validate() error {
	if len(p.Clusters) == 0 {
		return errors.New("clusters must list an explicit inventory")
	}
	for _, cluster := range p.Clusters {
		if !Name(cluster.Name) {
			return fmt.Errorf("invalid cluster name: %s", cluster.Key())
		}
	}
	return uniqueNamespaced("clusters", p.Clusters, true)
}

func (l *Longhorn) validate() error {
	if !Name(l.Namespace) {
		return errors.New("namespace must be the Longhorn namespace")
	}
	if !Name(l.BackupGroup) {
		return errors.New("backupGroup must be a recurring job group name")
	}
	if err := uniqueNames("expectedPVCs", l.ExpectedPVCs, true, func(s string) bool {
		namespace, name, ok := strings.Cut(s, "/")
		return ok && Name(namespace) && Object(name)
	}); err != nil {
		return err
	}
	for name, value := range map[string]int{"maxBackupAgeSeconds": l.MaxBackupAgeSeconds, "systemBackupMaxAgeSeconds": l.SystemBackupMaxAgeSeconds} {
		if err := seconds(name, value, true); err != nil {
			return err
		}
	}
	return seconds("systemBackupGraceSeconds", l.SystemBackupGraceSeconds, false)
}

func (j *CronJobs) validate() error {
	if len(j.Items) == 0 || len(j.Items) > 5000 {
		return errors.New("items must list an explicit inventory of CronJobs")
	}
	seen := map[string]bool{}
	for _, item := range j.Items {
		if !Name(item.Namespace) || !Name(item.Name) || len(item.Name) > 52 || seen[item.Key()] {
			return fmt.Errorf("invalid or duplicate CronJob: %s", item.Key())
		}
		seen[item.Key()] = true
		if err := seconds(item.Key()+" maxAgeSeconds", item.MaxAgeSeconds, true); err != nil {
			return err
		}
		if err := seconds(item.Key()+" maxRunSeconds", item.MaxRunSeconds, true); err != nil {
			return err
		}
		if item.MaxConsecutiveFailures < 1 || item.MaxConsecutiveFailures > 1000 {
			return fmt.Errorf("%s maxConsecutiveFailures must be between 1 and 1000", item.Key())
		}
	}
	return nil
}

func (x *Certificates) validate() error {
	if err := uniqueNamespaced("expected", x.Expected, false); err != nil {
		return err
	}
	if err := uniqueNames("excludeIssuers", x.ExcludeIssuers, false, Object); err != nil {
		return err
	}
	for name, value := range map[string]int{"notReadySeconds": x.NotReadySeconds, "renewalOverdueSeconds": x.RenewalOverdueSeconds} {
		if err := seconds(name, value, true); err != nil {
			return err
		}
	}
	if x.ExpiryDays < 1 || x.ExpiryDays > 3650 {
		return errors.New("expiryDays must be between 1 and 3650")
	}
	for issuer, days := range x.IssuerExpiryDays {
		if !Object(issuer) || days < 1 || days > 3650 {
			return errors.New("issuerExpiryDays needs issuer names and days between 1 and 3650")
		}
	}
	return x.validateKeyPolicy()
}

func (x *Certificates) validateKeyPolicy() error {
	if x.KeyPolicy != "" && x.KeyPolicy != keypolicy.Interim {
		return errors.New("keyPolicy must be interim")
	}
	if len(x.KeyExceptions) > 0 && x.KeyPolicy == "" {
		return errors.New("keyExceptions requires keyPolicy")
	}
	return uniqueNamespaced("keyExceptions", x.KeyExceptions, false)
}

func (p *PKI) validate() error {
	if !Name(p.RootNamespace) || !Object(p.RootName) || !Object(p.IssuerName) {
		return errors.New("rootNamespace, rootName and issuerName must be Kubernetes names")
	}
	if !hex64.MatchString(p.RootSHA256) || (p.RootSPKI != "" && !hex64.MatchString(p.RootSPKI)) {
		return errors.New("rootSHA256 and rootSPKI must be lowercase hex SHA-256 digests")
	}
	if err := uniqueNamespaced("expectedCertificates", p.ExpectedCertificates, true); err != nil {
		return err
	}
	if err := uniqueNames("expectedBundles", p.ExpectedBundles, false, Object); err != nil {
		return err
	}
	if p.LeafDays < 1 || p.LeafDays > 3650 || p.MarginDays < 1 || p.MarginDays > 3650 {
		return errors.New("leafDays and marginDays must be between 1 and 3650")
	}
	return nil
}

func (e *ExternalSecrets) validate() error {
	if err := uniqueNamespaced(
		"expectedExternalSecrets",
		e.ExpectedExternalSecrets,
		false,
	); err != nil {
		return err
	}
	if err := uniqueNamespaced("expectedSecretStores", e.ExpectedSecretStores, false); err != nil {
		return err
	}
	if err := uniqueNames(
		"expectedClusterExternalSecrets",
		e.ExpectedClusterExternalSecrets,
		false,
		Object,
	); err != nil {
		return err
	}
	if err := uniqueNames(
		"expectedClusterSecretStores",
		e.ExpectedClusterSecretStores,
		false,
		Object,
	); err != nil {
		return err
	}
	return seconds("refreshGraceSeconds", e.RefreshGraceSeconds, true)
}

func (a *ArgoCD) validate() error {
	if !Name(a.Namespace) {
		return errors.New("namespace must be the Argo CD namespace")
	}
	if err := uniqueNames("expected", a.Expected, false, Object); err != nil {
		return err
	}
	for name, value := range map[string]int{
		"automatedOutOfSyncSeconds": a.AutomatedOutOfSyncSeconds,
		"manualOutOfSyncSeconds":    a.ManualOutOfSyncSeconds, "progressingSeconds": a.ProgressingSeconds,
	} {
		if err := seconds(name, value, true); err != nil {
			return err
		}
	}
	return nil
}

func (n *Nodes) validate() error {
	if err := uniqueNames("expected", n.Expected, true, Object); err != nil {
		return err
	}
	if n.LonghornNamespace != "" && !Name(n.LonghornNamespace) {
		return errors.New("longhornNamespace must be a namespace name")
	}
	for name, value := range map[string]int{"cpuPercent": n.CPUPercent, "memoryPercent": n.MemoryPercent, "longhornMinAvailablePercent": n.LonghornMinAvailablePercent} {
		if value < 1 || value > 100 {
			return fmt.Errorf("%s must be between 1 and 100", name)
		}
	}
	return seconds("persistSeconds", n.PersistSeconds, true)
}

var (
	hostName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)
	pbsName  = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9_.-]{0,63})$`)
)

// PBSName reports whether s is one PBS datastore, backup type, backup id or comment segment.
func PBSName(s string) bool { return pbsName.MatchString(s) }

func pbsGroup(s string) bool {
	parts := strings.Split(s, "/")
	if len(parts) != 3 {
		return false
	}
	for _, part := range parts {
		if !PBSName(part) {
			return false
		}
	}
	return true
}

// MaxAge returns the freshness limit for a backup group key. The second result
// is false when more than one override matches.
func (p *PBS) MaxAge(group string) (int, bool) {
	matched := 0
	seconds := p.MaxAgeSeconds
	for _, override := range p.MaxAgeOverrides {
		ok, err := filepath.Match(override.Match, group)
		if err != nil || !ok {
			continue
		}
		matched++
		seconds = override.MaxAgeSeconds
	}
	if matched > 1 {
		return 0, false
	}
	return seconds, true
}

func origin(u *url.URL, err error) bool {
	return err == nil && u.Scheme == schemeHTTPS && u.Hostname() != "" && u.User == nil &&
		u.RawQuery == "" && u.Fragment == "" && (u.Path == "" || u.Path == "/")
}

func (p *PBS) validate() error {
	if u, err := url.Parse(p.URL); !origin(u, err) {
		return errors.New("url must be an HTTPS origin without credentials, query or fragment")
	}
	if !absFile(p.TokenFile) {
		return errors.New("tokenFile must be an absolute file path")
	}
	if p.CAFile != "" && !absFile(p.CAFile) {
		return errors.New("caFile must be an absolute file path")
	}
	if p.Fingerprint != "" && !sha256Fingerprint(p.Fingerprint) {
		return errors.New("fingerprint must be a SHA-256 digest")
	}
	if p.CAFile == "" && p.Fingerprint == "" {
		return errors.New("caFile or fingerprint must pin the PBS certificate")
	}
	for _, limit := range []struct {
		name  string
		value int
	}{
		{"maxAgeSeconds", p.MaxAgeSeconds},
		{"verifyMaxAgeSeconds", p.VerifyMaxAgeSeconds},
		{"verifyGraceSeconds", p.VerifyGraceSeconds},
		{"verifyJobMaxAgeSeconds", p.VerifyJobMaxAgeSeconds},
	} {
		if err := seconds(limit.name, limit.value, true); err != nil {
			return err
		}
	}
	if err := p.validateMaxAgeOverrides(); err != nil {
		return err
	}
	if err := uniqueNames("expected", p.Expected, false, pbsGroup); err != nil {
		return err
	}
	if err := uniqueNames("exclude", p.Exclude, false, pbsGroup); err != nil {
		return err
	}
	return p.validateInventory()
}

// validateInventory rejects expected keys that are also excluded.
func (p *PBS) validateInventory() error {
	skip := map[string]bool{}
	for _, key := range p.Exclude {
		skip[key] = true
	}
	for _, key := range p.Expected {
		if skip[key] {
			return fmt.Errorf("expected and exclude both contain %s", key)
		}
	}
	return nil
}

func (p *PBS) validateMaxAgeOverrides() error {
	if len(p.MaxAgeOverrides) > 5000 {
		return errors.New("maxAgeOverrides exceeds 5000 entries")
	}
	seen := map[string]bool{}
	for i, override := range p.MaxAgeOverrides {
		if !pbsGlob(override.Match) || seen[override.Match] {
			return fmt.Errorf("invalid or duplicate maxAgeOverrides match: %s", override.Match)
		}
		seen[override.Match] = true
		if err := seconds(
			fmt.Sprintf("maxAgeOverrides[%d].maxAgeSeconds", i),
			override.MaxAgeSeconds,
			true,
		); err != nil {
			return err
		}
		for _, earlier := range p.MaxAgeOverrides[:i] {
			if pbsGlobsOverlap(earlier.Match, override.Match) {
				return fmt.Errorf(
					"maxAgeOverrides match %s overlaps %s",
					earlier.Match,
					override.Match,
				)
			}
		}
	}
	return nil
}

var pbsGlobSegment = regexp.MustCompile(`^[A-Za-z0-9_.*?-]+$`)

func pbsGlob(s string) bool {
	parts := strings.Split(s, "/")
	if len(parts) != 3 {
		return false
	}
	for _, part := range parts {
		if !pbsGlobSegment.MatchString(part) {
			return false
		}
		if _, err := filepath.Match(part, "a"); err != nil {
			return false
		}
	}
	return true
}

// pbsGlobsOverlap reports whether any store/type/id key can match both globs.
func pbsGlobsOverlap(a, b string) bool {
	left, right := strings.Split(a, "/"), strings.Split(b, "/")
	if len(left) != 3 || len(right) != 3 {
		return false
	}
	for i := range left {
		if !segmentGlobsOverlap(left[i], right[i]) {
			return false
		}
	}
	return true
}

// globNFA is the NFA for one single-segment glob (* and ? Are operators).
type globNFA struct {
	eps    [][]int
	trans  [][][]int
	accept int
}

// buildGlobNFA constructs the NFA for pattern over symbols classes.
func buildGlobNFA(pattern string, symbols int, symbol func(byte) int) globNFA {
	n := len(pattern) + 1
	m := globNFA{eps: make([][]int, n), trans: make([][][]int, n), accept: len(pattern)}
	for i := range m.trans {
		m.trans[i] = make([][]int, symbols)
	}
	for i := range len(pattern) {
		switch pattern[i] {
		case '*':
			m.eps[i] = append(m.eps[i], i+1)
			for s := range symbols {
				m.trans[i][s] = append(m.trans[i][s], i)
			}
		case '?':
			for s := range symbols {
				m.trans[i][s] = append(m.trans[i][s], i+1)
			}
		default:
			s := symbol(pattern[i])
			m.trans[i][s] = append(m.trans[i][s], i+1)
		}
	}
	return m
}

type globPair struct{ i, j int }

// epsClosure lists the states eps-reachable from start on one NFA side.
func epsClosure(m globNFA, up globPair, side int) []globPair {
	moved := func(cur globPair) ([]globPair, int) {
		var indices []int
		if side == 0 {
			indices = m.eps[cur.i]
		} else {
			indices = m.eps[cur.j]
		}
		next := make([]globPair, 0, len(indices))
		for _, j := range indices {
			if side == 0 {
				next = append(next, globPair{j, cur.j})
			} else {
				next = append(next, globPair{cur.i, j})
			}
		}
		return next, len(next)
	}
	seen := map[globPair]bool{up: true}
	queue := []globPair{up}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		next, _ := moved(cur)
		for _, item := range next {
			if !seen[item] {
				seen[item] = true
				queue = append(queue, item)
			}
		}
	}
	out := make([]globPair, 0, len(seen))
	for item := range seen {
		out = append(out, item)
	}
	return out
}

// overlaps reports whether the product of left and right accepts.
func overlaps(left, right globNFA, symbols int) bool {
	seen := map[globPair]bool{}
	var queue []globPair
	push := func(items []globPair) {
		for _, item := range items {
			if !seen[item] {
				seen[item] = true
				queue = append(queue, item)
			}
		}
	}
	closure := func(start globPair) []globPair {
		leftMoved := epsClosure(left, start, 0)
		rightMoved := epsClosure(right, start, 1)
		out := make([]globPair, 0, len(leftMoved)*len(rightMoved))
		for _, leftMoved := range leftMoved {
			for _, rightMoved := range rightMoved {
				out = append(out, globPair{leftMoved.i, rightMoved.j})
			}
		}
		return out
	}
	push(closure(globPair{}))
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if cur.i == left.accept && cur.j == right.accept {
			return true
		}
		for s := range symbols {
			var moved []globPair
			for _, i := range left.trans[cur.i][s] {
				for _, j := range right.trans[cur.j][s] {
					moved = append(moved, closure(globPair{i, j})...)
				}
			}
			push(moved)
		}
	}
	return false
}

// segmentGlobsOverlap reports whether two single-segment globs (* and ?) Match
// a common string. The product of their NFAs accepts when they do.
func segmentGlobsOverlap(a, b string) bool {
	literals := map[byte]int{}
	for _, pattern := range []string{a, b} {
		for i := range len(pattern) {
			c := pattern[i]
			if c != '*' && c != '?' {
				if _, ok := literals[c]; !ok {
					literals[c] = len(literals)
				}
			}
		}
	}
	other := len(literals)
	symbols := other + 1
	symbol := func(c byte) int {
		if id, ok := literals[c]; ok {
			return id
		}
		return other
	}
	return overlaps(buildGlobNFA(a, symbols, symbol), buildGlobNFA(b, symbols, symbol), symbols)
}

func sha256Fingerprint(s string) bool {
	s = strings.ToLower(strings.ReplaceAll(s, ":", ""))
	if len(s) != 64 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

func (h *Hosts) validate() error {
	if !Name(h.User) {
		return errors.New("user must be a simple login name")
	}
	if !absFile(h.PrivateKeyFile) || !absFile(h.KnownHostsFile) {
		return errors.New("privateKeyFile and knownHostsFile must be absolute file paths")
	}
	if h.TimeoutSeconds < 1 || h.TimeoutSeconds > 600 || h.Concurrency < 1 || h.Concurrency > 64 {
		return errors.New("timeoutSeconds must be 1-600 and concurrency 1-64")
	}
	if len(h.Hosts) == 0 || len(h.Hosts) > 500 {
		return errors.New("hosts must list an explicit inventory of 1 to 500 hosts")
	}
	if !validKeyExchange(h.KeyExchange) {
		return errors.New("keyExchange must be classical, hybrid or hybrid_only")
	}
	seen := map[string]bool{}
	for _, host := range h.Hosts {
		if err := validateHost(host, seen); err != nil {
			return err
		}
		seen[host.Name] = true
	}
	return nil
}

// validateHost checks one host's name, address and expects.
func validateHost(host Host, seen map[string]bool) error {
	if len(host.Name) > 63 || !hostName.MatchString(host.Name) || seen[host.Name] {
		return fmt.Errorf("invalid or duplicate host name: %s", host.Name)
	}
	if _, err := HostAddress(host.Address); err != nil {
		return fmt.Errorf("host %s: %w", host.Name, err)
	}
	if !validKeyExchange(host.KeyExchange) {
		return fmt.Errorf(
			"host %s: keyExchange must be classical, hybrid or hybrid_only",
			host.Name,
		)
	}
	if err := uniqueNames("expects", host.Expects, false, func(s string) bool {
		return slices.Contains(HostDimensions, s)
	}); err != nil {
		return fmt.Errorf("host %s: %w", host.Name, err)
	}
	return nil
}

// HostAddress normalises host or host:port to host:port, defaulting to port 22.
func HostAddress(address string) (string, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		host, port = address, "22"
	}
	number, err := strconv.Atoi(port)
	if err != nil || number < 1 || number > 65535 || strings.Trim(port, "0123456789") != "" {
		return "", errors.New("address port must be between 1 and 65535")
	}
	if net.ParseIP(host) == nil && (len(host) > 253 || !dnsSubdomain.MatchString(host)) {
		return "", errors.New("address must be an IP address or DNS name")
	}
	return net.JoinHostPort(host, port), nil
}

// FileError reports a file failure with a fixed description instead of the
// operating system's error text, so startup diagnostics follow the log rules.
func FileError(action string, err error) error {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("%s: file does not exist", action)
	case errors.Is(err, fs.ErrPermission):
		return fmt.Errorf("%s: permission denied", action)
	}
	return fmt.Errorf("%s: file cannot be read", action)
}

var unknownField = regexp.MustCompile(`^json: unknown field "([A-Za-z0-9_]{1,64})"$`)

// JSONProblem describes a decoding failure without echoing decoder text:
// only a field name from the operator's own configuration, or a byte offset.
func JSONProblem(err error) string {
	var typeErr *json.UnmarshalTypeError
	var syntaxErr *json.SyntaxError
	switch {
	case errors.As(err, &typeErr):
		return fmt.Sprintf(
			"field %q has the wrong type",
			strings.Trim(nameUnsafe.ReplaceAllString(typeErr.Field, "_"), "_"),
		)
	case errors.As(err, &syntaxErr):
		return fmt.Sprintf("syntax error at byte %d", syntaxErr.Offset)
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return "truncated document"
	}
	if match := unknownField.FindStringSubmatch(err.Error()); match != nil {
		return fmt.Sprintf("unknown field %q", match[1])
	}
	if strings.HasPrefix(err.Error(), "duplicate") || strings.HasPrefix(err.Error(), "trailing") ||
		strings.HasPrefix(err.Error(), "unexpected delimiter") {
		return err.Error()
	}
	return "invalid JSON"
}

var nameUnsafe = regexp.MustCompile(`[^A-Za-z0-9_.]`)

// UniqueJSON rejects case-insensitive duplicate keys and trailing JSON documents.
// Key comparison matches encoding/json's case-insensitive struct field matching.
// WalkObject consumes one JSON object, rejecting duplicate keys.
func walkObject(d *json.Decoder, walk func() error) error {
	seen := map[string]bool{}
	for d.More() {
		key, err := d.Token()
		if err != nil {
			return err
		}
		name, ok := key.(string)
		name = foldKey(name)
		if !ok || seen[name] {
			return errors.New("duplicate or invalid object key")
		}
		seen[name] = true
		if err := walk(); err != nil {
			return err
		}
	}
	_, err := d.Token()
	return err
}

// walkArray consumes one JSON array.
func walkArray(d *json.Decoder, walk func() error) error {
	for d.More() {
		if err := walk(); err != nil {
			return err
		}
	}
	_, err := d.Token()
	return err
}

func UniqueJSON(data []byte) error {
	d := json.NewDecoder(bytes.NewReader(data))
	var walk func() error
	walk = func() error {
		t, err := d.Token()
		if err != nil {
			return err
		}
		if delim, ok := t.(json.Delim); ok {
			switch delim {
			case '{':
				return walkObject(d, walk)
			case '[':
				return walkArray(d, walk)
			default:
				return errors.New("unexpected delimiter")
			}
		}
		return nil
	}
	if err := walk(); err != nil {
		return err
	}
	if _, err := d.Token(); err != io.EOF {
		return errors.New("trailing JSON content")
	}
	return nil
}

func foldKey(key string) string {
	return strings.Map(func(r rune) rune {
		// Choose one representative for the entire Unicode case-folding cycle,
		// including aliases such as the long s that simple lowercasing misses.
		folded := r
		for next := unicode.SimpleFold(r); next != r; next = unicode.SimpleFold(next) {
			if next < folded {
				folded = next
			}
		}
		return folded
	}, key)
}

func (p *PVCs) validate() error {
	if err := uniqueNames("storageClasses", p.StorageClasses, true, Object); err != nil {
		return err
	}
	if err := uniqueNames("expectedNodes", p.ExpectedNodes, true, Object); err != nil {
		return err
	}
	if err := uniqueNamespaced("expected", p.Expected, false); err != nil {
		return err
	}
	if err := uniqueNamespaced("allowUnmounted", p.AllowUnmounted, false); err != nil {
		return err
	}
	if p.UsedPercent < 1 || p.UsedPercent > 100 {
		return errors.New("usedPercent must be between 1 and 100")
	}
	return seconds("maxStatsAgeSeconds", p.MaxStatsAgeSeconds, true)
}

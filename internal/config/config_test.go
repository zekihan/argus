package config

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

const pgbackrestSection = `"pgbackrest":{"clusters":[{"namespace":"db","name":"db","repos":{"repo1":{},"repo2":{"maxAgeSeconds":36000}}}]}`

func load(t *testing.T, data string) (Config, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	return Load(path)
}

func TestStrictConfiguration(t *testing.T) {
	valid := `{"checks":{` + pgbackrestSection + `}}`
	c, err := load(t, valid)
	if err != nil || c.Checks.PGBackRest.MaxAgeSeconds != 28800 ||
		c.Checks.PGBackRest.Clusters[0].Repos["repo2"].MaxAgeSeconds != 36000 {
		t.Fatal(c, err)
	}
	for _, data := range []string{
		`{"checks":{"pgbackrest":{}}}`, `{"checks":{"pgbackrest":{"clusters":[]}}}`, `{"checks":{"pgbackrest":{"clusters":null}}}`,
		`{"unknown":true}`, `{"checks":{"unknown":{}}}`, `{"checks":{},"checks":{}}`, valid + valid,
		`{"checks":{"pgbackrest":{"clusters":[{"namespace":"db","name":"db","repos":{"repo1":{"maxAgeSeconds":-1}}}]}}}`,
		`{"checks":{"pgbackrest":{"clusters":[{"namespace":"db/other","name":"db","repos":{"repo1":{}}}]}}}`,
		`{"checks":{"pgbackrest":{"clusters":[{"namespace":"db","name":"db","repos":{"repo5":{}}}]}}}`,
		`{"checks":{"pgbackrest":{"clusters":[{"namespace":"db","name":"db","repos":{}}]}}}`,
		`{"checks":{"pgbackrest":{"unknown":1,"clusters":[{"namespace":"db","name":"db","repos":{"repo1":{}}}]}}}`,
	} {
		if _, err := load(t, data); err == nil {
			t.Fatal("invalid config accepted", data)
		}
	}
	for _, mutate := range []func(*Config){
		func(c *Config) {
			c.Checks.PGBackRest.Clusters = append(c.Checks.PGBackRest.Clusters, c.Checks.PGBackRest.Clusters[0])
		},
		func(c *Config) { c.RequestTimeoutSeconds = 0 },
		func(c *Config) { c.PollIntervalSeconds = c.MaxSampleAgeSeconds },
		func(c *Config) { c.PollIntervalSeconds = 90; c.CollectionTimeoutSeconds = 45 },
		func(c *Config) { c.RequestTimeoutSeconds = c.CollectionTimeoutSeconds + 1 },
		func(c *Config) { c.ListenAddress = "invalid" },
		func(c *Config) { c.ListenAddress = ":99999" },
		func(c *Config) { c.ListenAddress = ":0" },
		func(c *Config) { c.ListenAddress = ":abc" },
		func(c *Config) { c.ListenAddress = ":" },
		func(c *Config) { c.ListenAddress = ":+8080" },
		func(c *Config) { c.TokenFile = "" },
		func(c *Config) { c.TokenFile = "relative" },
		func(c *Config) { c.TLS = &TLS{CertFile: "tls.crt", KeyFile: "/tls/tls.key"} },
		func(c *Config) { c.State.Name = "" },
		func(c *Config) { c.Checks.PGBackRest.IntervalSeconds = 170 },
	} {
		candidate, err := Parse([]byte(valid))
		if err != nil {
			t.Fatal(err)
		}
		mutate(&candidate)
		if candidate.Validate() == nil {
			t.Fatal(candidate)
		}
	}
}

func TestConfigurationAllowsTimingBudgetBelowSampleAge(t *testing.T) {
	c, err := Parse(
		[]byte(
			`{"pollIntervalSeconds":89,"collectionTimeoutSeconds":45,"requestTimeoutSeconds":10,"maxSampleAgeSeconds":180,"checks":{` + pgbackrestSection + `}}`,
		),
	)
	if err != nil {
		t.Fatal(err)
	}
	if interval, timeout, maxAge := c.Timing(
		c.Checks.PGBackRest.Schedule,
	); interval != 89 || timeout != 45 ||
		maxAge != 180 {
		t.Fatal(interval, timeout, maxAge)
	}
	c, err = Parse(
		[]byte(
			`{"checks":{"pgbackrest":{"intervalSeconds":600,"maxSampleAgeSeconds":900,"clusters":[{"namespace":"db","name":"db","repos":{"repo1":{}}}]}}}`,
		),
	)
	if err != nil {
		t.Fatal(err)
	}
	if interval, _, maxAge := c.Timing(
		c.Checks.PGBackRest.Schedule,
	); interval != 600 ||
		maxAge != 900 {
		t.Fatal(interval, maxAge)
	}
}

func TestConfigurationRejectsCaseInsensitiveDuplicates(t *testing.T) {
	const inventory = `"clusters":[{"namespace":"db","name":"db","repos":{"repo1":{}}}]`
	for name, data := range map[string]string{
		"top-level override":   `{"maxSampleAgeSeconds":3600,"MaxSampleAgeSeconds":7200}`,
		"check override":       `{"checks":{"pgbackrest":{"maxAgeSeconds":3600,"MaxAgeSeconds":7200,` + inventory + `}}}`,
		"two aliases":          `{"checks":{"pgbackrest":{"MAXAGESECONDS":3600,"MaxAgeSeconds":7200,` + inventory + `}}}`,
		"escaped alias":        `{"checks":{"pgbackrest":{"maxAgeSeconds":3600,"MaxAgeSeconds":7200,` + inventory + `}}}`,
		"Unicode alias":        `{"checks":{"pgbackrest":{"maxAgeSeconds":3600,"maxAgeſeconds":7200,` + inventory + `}}}`,
		"check section":        `{"checks":{"pgbackrest":{` + inventory + `},"PGBackRest":{` + inventory + `}}}`,
		"cluster namespace":    `{"checks":{"pgbackrest":{"clusters":[{"namespace":"db","Namespace":"other","name":"db","repos":{"repo1":{}}}]}}}`,
		"repository inventory": `{"checks":{"pgbackrest":{"clusters":[{"namespace":"db","name":"db","repos":{"repo1":{}},"Repos":{"repo2":{}}}]}}}`,
		"repository override":  `{"checks":{"pgbackrest":{"clusters":[{"namespace":"db","name":"db","repos":{"repo1":{"maxAgeSeconds":3600,"MaxAgeSeconds":7200}}}]}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := load(t, data); err == nil {
				t.Fatal("case-insensitive duplicate accepted", data)
			}
		})
	}
}

// Every field added after a chart release must be optional: the minimal
// sections below are what an early chart renders and must keep loading.
// assertMinimalDefaults verifies the default values of a full config.
func assertMinimalDefaults(t *testing.T, c Config) {
	t.Helper()
	k := c.Checks
	if len(c.Enabled()) != 10 || k.Hosts.User != "argus" || k.Hosts.Concurrency != 8 ||
		k.Nodes.PersistSeconds != 7200 ||
		!k.Nodes.MetricsEnabled() ||
		k.Longhorn.BackupGroup != "backup" ||
		k.CronJobs.Items[0].MaxRunSeconds != 3600 ||
		k.Certificates.ExpiryDays != 14 ||
		k.PKI.MarginDays != 90 ||
		k.PKI.RootName != "selfsigned-ca" ||
		k.ExternalSecrets.RefreshGraceSeconds != 600 ||
		k.ArgoCD.ManualOutOfSyncSeconds != 604800 {
		t.Fatalf("%+v", k)
	}
}

func TestMinimalSectionsLoadWithDefaults(t *testing.T) {
	c, err := Parse([]byte(`{"checks":{
	"hosts":{"privateKeyFile":"/ssh/key","knownHostsFile":"/config/known_hosts","hosts":[{"name":"bastion","address":"192.0.2.1"},{"name":"nut","address":"nut.example.internal:2222","expects":["ups"]}]},
	"nodes":{"expected":["node-a"]},
	"postgres":{"clusters":[{"namespace":"db","name":"db"}]},
	` + pgbackrestSection + `,
	"longhorn":{"namespace":"longhorn","expectedPVCs":["app/data"],"maxBackupAgeSeconds":108000,"systemBackupMaxAgeSeconds":691200},
	"cronjobs":{"items":[{"namespace":"dmarc","name":"dmarc-converter","maxAgeSeconds":10800}]},
	"certificates":{},
	"pki":{"rootSHA256":"` + strings.Repeat("a", 64) + `","expectedCertificates":[{"namespace":"cert-manager","name":"selfsigned-ca"}]},
	"externalsecrets":{},
	"argocd":{"namespace":"argocd"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	assertMinimalDefaults(t, c)
	if address, err := HostAddress("192.0.2.1"); err != nil || address != "192.0.2.1:22" {
		t.Fatal(address, err)
	}
	empty, err := Parse([]byte(`{}`))
	if err != nil || len(empty.Enabled()) != 0 {
		t.Fatal("a configuration with every check disabled must load", err)
	}
}

func TestSectionValidation(t *testing.T) {
	for name, section := range map[string]string{ //nolint:gosec // Test fixture JSON, no real credentials.
		"host name":           `"hosts":{"privateKeyFile":"/k","knownHostsFile":"/h","hosts":[{"name":"Bad Name","address":"192.0.2.1"}]}`,
		"host duplicate":      `"hosts":{"privateKeyFile":"/k","knownHostsFile":"/h","hosts":[{"name":"a","address":"192.0.2.1"},{"name":"a","address":"192.0.2.2"}]}`,
		"host expects":        `"hosts":{"privateKeyFile":"/k","knownHostsFile":"/h","hosts":[{"name":"a","address":"192.0.2.1","expects":["ssh"]}]}`,
		"host port":           `"hosts":{"privateKeyFile":"/k","knownHostsFile":"/h","hosts":[{"name":"a","address":"192.0.2.1:0"}]}`,
		"host key path":       `"hosts":{"privateKeyFile":"k","knownHostsFile":"/h","hosts":[{"name":"a","address":"192.0.2.1"}]}`,
		"cert key policy":     `"certificates":{"keyPolicy":"strict"}`,
		"cert key exceptions": `"certificates":{"keyExceptions":[{"namespace":"a","name":"b"}]}`,
		"hosts key exchange":  `"hosts":{"privateKeyFile":"/k","knownHostsFile":"/h","keyExchange":"pq","hosts":[{"name":"a","address":"192.0.2.1"}]}`,
		"host key exchange":   `"hosts":{"privateKeyFile":"/k","knownHostsFile":"/h","hosts":[{"name":"a","address":"192.0.2.1","keyExchange":"pq"}]}`,
		"nodes inventory":     `"nodes":{"expected":[]}`,
		"nodes percent":       `"nodes":{"expected":["a"],"cpuPercent":101}`,
		"postgres inventory":  `"postgres":{"clusters":[]}`,
		"longhorn pvc":        `"longhorn":{"namespace":"longhorn","expectedPVCs":["data"],"maxBackupAgeSeconds":1,"systemBackupMaxAgeSeconds":1}`,
		"longhorn age":        `"longhorn":{"namespace":"longhorn","expectedPVCs":["a/b"],"maxBackupAgeSeconds":0,"systemBackupMaxAgeSeconds":1}`,
		"cronjob age":         `"cronjobs":{"items":[{"namespace":"a","name":"b","maxAgeSeconds":0}]}`,
		"cronjob duplicate":   `"cronjobs":{"items":[{"namespace":"a","name":"b","maxAgeSeconds":1},{"namespace":"a","name":"b","maxAgeSeconds":1}]}`,
		"pki digest":          `"pki":{"rootSHA256":"abc","expectedCertificates":[{"namespace":"a","name":"b"}]}`,
		"pki inventory":       `"pki":{"rootSHA256":"` + strings.Repeat("a", 64) + `","expectedCertificates":[]}`,
		"eso expected":        `"externalsecrets":{"expectedExternalSecrets":[{"namespace":"a"}]}`,
		"argocd namespace":    `"argocd":{"namespace":""}`,
		"pbs http":            `"pbs":{"url":"http://192.0.2.63:8007","tokenFile":"/token","fingerprint":"` + strings.Repeat("a", 64) + `"}`,
		"pbs unpinned":        `"pbs":{"url":"https://192.0.2.63:8007","tokenFile":"/token"}`,
		"pbs relative token":  `"pbs":{"url":"https://192.0.2.63:8007","tokenFile":"token","fingerprint":"` + strings.Repeat("a", 64) + `"}`,
		"pbs overlap":         `"pbs":{"url":"https://192.0.2.63:8007","tokenFile":"/token","fingerprint":"` + strings.Repeat("a", 64) + `","expected":["truenas/vm/1"],"exclude":["truenas/vm/1"]}`,
		"pbs glob":            `"pbs":{"url":"https://192.0.2.63:8007","tokenFile":"/token","fingerprint":"` + strings.Repeat("a", 64) + `","maxAgeOverrides":[{"match":"truenas/vm/*","maxAgeSeconds":1},{"match":"truenas/vm/401*","maxAgeSeconds":2}]}`,
		"pbs glob age":        `"pbs":{"url":"https://192.0.2.63:8007","tokenFile":"/token","fingerprint":"` + strings.Repeat("a", 64) + `","maxAgeOverrides":[{"match":"truenas/vm/401*","maxAgeSeconds":0}]}`,
		"pbs glob duplicate":  `"pbs":{"url":"https://192.0.2.63:8007","tokenFile":"/token","fingerprint":"` + strings.Repeat("a", 64) + `","maxAgeOverrides":[{"match":"*/*/*","maxAgeSeconds":1},{"match":"*/*/*","maxAgeSeconds":2}]}`,
		"pbs bad glob":        `"pbs":{"url":"https://192.0.2.63:8007","tokenFile":"/token","fingerprint":"` + strings.Repeat("a", 64) + `","maxAgeOverrides":[{"match":"truenas/vm","maxAgeSeconds":1}]}`,
		"pbs verify age":      `"pbs":{"url":"https://192.0.2.63:8007","tokenFile":"/token","fingerprint":"` + strings.Repeat("a", 64) + `","verifyMaxAgeSeconds":-1}`,
		"pbs verify grace":    `"pbs":{"url":"https://192.0.2.63:8007","tokenFile":"/token","fingerprint":"` + strings.Repeat("a", 64) + `","verifyGraceSeconds":31622401}`,
		"pbs verify job age":  `"pbs":{"url":"https://192.0.2.63:8007","tokenFile":"/token","fingerprint":"` + strings.Repeat("a", 64) + `","verifyJobMaxAgeSeconds":-5}`,
		"doh http url":        `"doh":{"url":"http://dns.example.com/dns-query","name":"a.example","expectedIPv4":"1.1.1.1"}`,
		"doh url query":       `"doh":{"url":"https://dns.example.com/dns-query?dns=x","name":"a.example","expectedIPv4":"1.1.1.1"}`,
		"doh url credentials": `"doh":{"url":"https://u:p@dns.example.com/dns-query","name":"a.example","expectedIPv4":"1.1.1.1"}`,
		"doh resolver port":   `"doh":{"url":"https://dns.example.com/dns-query","name":"one.one.one.one","expectedIPv4":"1.1.1.1","dnsResolver":"1.1.1.1:5353"}`,
		"doh resolver name":   `"doh":{"url":"https://dns.example.com/dns-query","name":"one.one.one.one","expectedIPv4":"1.1.1.1","dnsResolver":"one.one.one.one:53"}`,
		"doh name":            `"doh":{"url":"https://dns.example.com/dns-query","name":"bad_name.example","expectedIPv4":"1.1.1.1"}`,
		"doh empty name":      `"doh":{"url":"https://dns.example.com/dns-query","name":"","expectedIPv4":"1.1.1.1"}`,
		"doh ipv6 expected":   `"doh":{"url":"https://dns.example.com/dns-query","name":"a.example","expectedIPv4":"2606:4700::1111"}`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse([]byte(`{"checks":{` + section + `}}`)); err == nil {
				t.Fatal("invalid section accepted", section)
			}
		})
	}
}

func TestPBSDefaultsAndColonFingerprint(t *testing.T) {
	c, err := Parse(
		[]byte(
			`{"checks":{"pbs":{"url":"https://192.0.2.63:8007","tokenFile":"/var/run/argus-pbs/token","fingerprint":"AA:BB:CC:DD:EE:FF:00:11:22:33:44:55:66:77:88:99:AA:BB:CC:DD:EE:FF:00:11:22:33:44:55:66:77:88:99"}}}`,
		),
	)
	if err != nil || c.Checks.PBS.MaxAgeSeconds != 26*3600 ||
		c.Checks.PBS.VerifyMaxAgeSeconds != 2764800 ||
		c.Checks.PBS.VerifyGraceSeconds != 172800 ||
		c.Checks.PBS.VerifyJobMaxAgeSeconds != 691200 {
		t.Fatal(err, c.Checks.PBS)
	}
	c, err = Parse(
		[]byte(
			`{"checks":{"pbs":{"url":"https://192.0.2.63:8007","tokenFile":"/token","fingerprint":"` + strings.Repeat(
				"ab",
				32,
			) + `","maxAgeOverrides":[{"match":"truenas/vm/401*","maxAgeSeconds":698400},{"match":"truenas/vm/402*","maxAgeSeconds":698400}]}}}`,
		),
	)
	if err != nil {
		t.Fatal(err)
	}
	if age, ok := c.Checks.PBS.MaxAge("truenas/vm/40101"); !ok || age != 698400 {
		t.Fatalf("weekly override = %d %v", age, ok)
	}
	if age, ok := c.Checks.PBS.MaxAge("truenas/vm/104"); !ok || age != 26*3600 {
		t.Fatalf("default max age = %d %v", age, ok)
	}
}

func TestPBSVerifyLimits(t *testing.T) {
	c, err := Parse(
		[]byte(
			`{"checks":{"pbs":{"url":"https://192.0.2.63:8007","tokenFile":"/token","fingerprint":"` + strings.Repeat(
				"ab",
				32,
			) + `","verifyMaxAgeSeconds":86400,"verifyGraceSeconds":3600,"verifyJobMaxAgeSeconds":7200}}}`,
		),
	)
	if err != nil || c.Checks.PBS.VerifyMaxAgeSeconds != 86400 ||
		c.Checks.PBS.VerifyGraceSeconds != 3600 ||
		c.Checks.PBS.VerifyJobMaxAgeSeconds != 7200 {
		t.Fatal(err, c.Checks.PBS)
	}
}

func TestPBSGlobOverlapAgreesWithMatch(t *testing.T) {
	patterns := []string{
		"a",
		"b",
		"*",
		"?",
		"a*",
		"*b",
		"a?",
		"?b",
		"ab",
		"401*",
		"402*",
		"40*",
		"??",
	}
	strings := []string{""}
	cur := []string{""}
	for len(cur[0]) < 4 {
		next := make([]string, 0, 6*len(cur))
		for _, s := range cur {
			for _, c := range []string{"a", "b", "0", "1", "2", "4"} {
				next = append(next, s+c)
			}
		}
		strings = append(strings, next...)
		cur = next
	}
	overlaps := func(left, right string) bool {
		for _, sample := range strings {
			lok, lerr := filepath.Match(left, sample)
			rok, rerr := filepath.Match(right, sample)
			if lerr == nil && rerr == nil && lok && rok {
				return true
			}
		}
		return false
	}
	for _, left := range patterns {
		for _, right := range patterns {
			if segmentGlobsOverlap(left, right) != overlaps(left, right) {
				t.Fatalf(
					"%s vs %s: detector %v, samples %v",
					left,
					right,
					segmentGlobsOverlap(left, right),
					overlaps(left, right),
				)
			}
		}
	}
}

func TestDoHValidConfigLoads(t *testing.T) {
	c, err := Parse(
		[]byte(
			`{"checks":{"doh":{"url":"https://dns.example.com/dns-query","name":"one.one.one.one.","expectedIPv4":"1.1.1.1","dnsResolver":"[2606:4700:4700::1111]:53"}}}`,
		),
	)
	if err != nil || c.Checks.DoH == nil || len(c.Enabled()) != 1 {
		t.Fatal("valid doh section rejected", err)
	}
}

func TestHostProbesMustFitTheCollectionTimeout(t *testing.T) {
	hosts := `[{"name":"a","address":"192.0.2.1"},{"name":"b","address":"192.0.2.2"},{"name":"c","address":"192.0.2.3"}]`
	base := `{"checks":{"hosts":{"privateKeyFile":"/k","knownHostsFile":"/h","hosts":` + hosts
	if _, err := Parse(
		[]byte(
			base + `,"concurrency":2,"timeoutSeconds":20,"collectionTimeoutSeconds":40,"maxSampleAgeSeconds":300}}}`,
		),
	); err != nil {
		t.Fatal("two batches of 20s fit 40s", err)
	}
	if _, err := Parse(
		[]byte(
			base + `,"concurrency":2,"timeoutSeconds":21,"collectionTimeoutSeconds":40,"maxSampleAgeSeconds":300}}}`,
		),
	); err == nil {
		t.Fatal("two batches of 21s accepted within 40s")
	}
}

// Startup errors are logged, so they carry fixed descriptions rather than
// operating-system or decoder text.
func TestStartupErrorsUseFixedDescriptions(t *testing.T) {
	if _, err := Load(
		filepath.Join(t.TempDir(), "missing.json"),
	); err == nil ||
		err.Error() != "open configuration: file does not exist" {
		t.Fatal(err)
	}
	for data, want := range map[string]string{ //nolint:gosec // Test fixture JSON, no real credentials.
		`{"unknown":1}`:                     `decode configuration: unknown field "unknown"`,
		`{"pollIntervalSeconds":"60"}`:      `decode configuration: field "pollIntervalSeconds" has the wrong type`,
		`{"pollIntervalSeconds":60`:         "invalid configuration JSON: syntax error at byte 25",
		`{"a":1,"A":2}`:                     "invalid configuration JSON: duplicate or invalid object key",
		`{"checks":{"hosts":{"user":[1]}}}`: `decode configuration: field "checks.hosts.user" has the wrong type`,
		"{\"x\":\"\x00secret\"}":            "invalid configuration JSON: syntax error at byte 7",
	} {
		_, err := Parse([]byte(data))
		if err == nil || err.Error() != want {
			t.Fatalf("%s: got %v, want %s", data, err, want)
		}
	}
}

func TestPVCConfigDefaultsAndValidation(t *testing.T) {
	valid := `{"checks":{"pvcs":{"storageClasses":["longhorn"],"expectedNodes":["worker"]}}}`
	c, err := Parse([]byte(valid))
	if err != nil || c.Checks.PVCs.UsedPercent != 80 || c.Checks.PVCs.MaxStatsAgeSeconds != 300 {
		t.Fatal(c, err)
	}
	for _, mutate := range []func(*PVCs){
		func(p *PVCs) { p.StorageClasses = nil },
		func(p *PVCs) { p.ExpectedNodes = nil },
		func(p *PVCs) { p.ExpectedNodes = []string{"worker", "worker"} },
		func(p *PVCs) { p.UsedPercent = 101 },
		func(p *PVCs) { p.UsedPercent = -1 },
		func(p *PVCs) { p.MaxStatsAgeSeconds = -1 },
		func(p *PVCs) { p.Expected = []NamespacedName{{Namespace: "db", Name: "../../secret"}} },
	} {
		c, _ := Parse([]byte(valid))
		mutate(c.Checks.PVCs)
		if c.Validate() == nil {
			t.Fatal(c.Checks.PVCs)
		}
	}
}

func TestMetricsAddressDefaultsDisablesAndValidates(t *testing.T) {
	empty, err := Parse([]byte(`{}`))
	if err != nil || empty.MetricsAddress != ":9090" {
		t.Fatal("metricsAddress must default to :9090", empty.MetricsAddress, err)
	}
	disabled, err := Parse([]byte(`{"metricsAddress":""}`))
	if err != nil || disabled.MetricsAddress != "" {
		t.Fatal("an empty metricsAddress must disable metrics", err)
	}
	custom, err := Parse([]byte(`{"metricsAddress":"127.0.0.1:9091"}`))
	if err != nil || custom.MetricsAddress != "127.0.0.1:9091" {
		t.Fatal("a custom metricsAddress must load", err)
	}
	for name, address := range map[string]string{
		"no port":    "9090",
		"bad port":   ":phonetic",
		"port zero":  ":0",
		"port range": ":99999",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse(
				[]byte(`{"metricsAddress":` + strconv.Quote(address) + `}`),
			); err == nil {
				t.Fatal("invalid metricsAddress accepted", address)
			}
		})
	}
}

func TestEffectiveKeyExchange(t *testing.T) {
	hosts := Hosts{KeyExchange: KeyExchangeHybridOnly}
	for _, tc := range []struct {
		host Host
		want string
	}{
		{Host{Name: "default"}, KeyExchangeHybridOnly},
		{Host{Name: "hybrid", KeyExchange: KeyExchangeHybrid}, KeyExchangeHybrid},
		{Host{Name: "classical", KeyExchange: KeyExchangeClassical}, ""},
	} {
		if got := hosts.EffectiveKeyExchange(tc.host); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.host.Name, got, tc.want)
		}
	}
	if got := (&Hosts{}).EffectiveKeyExchange(Host{}); got != "" {
		t.Errorf("no requirement: got %q", got)
	}
}

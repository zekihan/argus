package config

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

const checkTrueNAS = "truenas"

// TrueNAS task kinds, the first segment of every item key.
const (
	TrueNASCloudSync   = "cloudsync"
	TrueNASScrub       = "scrub"
	TrueNASSnapshot    = "snapshot"
	TrueNASReplication = "replication"
)

const (
	// A daily task may run late, so its default limit is 26h.
	defaultTrueNASDailyMaxAgeSeconds = 26 * 3600
	// A monthly scrub of a large pool can take more than a day to finish, so
	// its default limit is 35 days.
	defaultTrueNASScrubMaxAgeSeconds = 35 * 24 * 3600
)

// TrueNASMaxAgeOverride replaces the kind's freshness limit for one item key.
type TrueNASMaxAgeOverride struct {
	Target        string `json:"target"`
	MaxAgeSeconds int    `json:"maxAgeSeconds"`
}

// TrueNAS is the TrueNAS cloud sync, scrub, snapshot and replication task check.
type TrueNAS struct {
	Schedule
	AlertSettings

	URL         string `json:"url"`
	ServerName  string `json:"serverName,omitempty"`
	Username    string `json:"username"`
	APIKeyFile  string `json:"apiKeyFile"`
	CAFile      string `json:"caFile,omitempty"`
	Fingerprint string `json:"fingerprint,omitempty"`

	CloudSyncMaxAgeSeconds   int `json:"cloudSyncMaxAgeSeconds,omitempty"`
	SnapshotMaxAgeSeconds    int `json:"snapshotMaxAgeSeconds,omitempty"`
	ReplicationMaxAgeSeconds int `json:"replicationMaxAgeSeconds,omitempty"`
	ScrubMaxAgeSeconds       int `json:"scrubMaxAgeSeconds,omitempty"`

	MaxAgeOverrides []TrueNASMaxAgeOverride `json:"maxAgeOverrides,omitempty"`
	Expected        []string                `json:"expected,omitempty"`
	Exclude         []string                `json:"exclude,omitempty"`
}

var (
	trueNASUser    = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,31}$`)
	trueNASSegment = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$`)
)

// maxTrueNASKey keeps every key inside the result name limit.
const maxTrueNASKey = 253

// TrueNASName reports whether s is a pool, dataset or mount path below /mnt:
// one to sixteen slash-separated segments of conservative characters.
func TrueNASName(s string) bool {
	if s == "" || len(s) > maxTrueNASKey {
		return false
	}
	parts := strings.Split(s, "/")
	if len(parts) > 16 {
		return false
	}
	for _, part := range parts {
		if !trueNASSegment.MatchString(part) {
			return false
		}
	}
	return true
}

// TrueNASKey reports whether s is an item key: a task kind, a slash and a name.
func TrueNASKey(s string) bool {
	kind, name, ok := strings.Cut(s, "/")
	if !ok || len(s) > maxTrueNASKey {
		return false
	}
	switch kind {
	case TrueNASCloudSync, TrueNASScrub, TrueNASSnapshot, TrueNASReplication:
		return TrueNASName(name)
	default:
		return false
	}
}

// MaxAge returns the freshness limit in seconds for an item key: its exact
// override, or the limit of its kind.
func (t *TrueNAS) MaxAge(key string) int {
	for _, override := range t.MaxAgeOverrides {
		if override.Target == key {
			return override.MaxAgeSeconds
		}
	}
	kind, _, _ := strings.Cut(key, "/")
	switch kind {
	case TrueNASCloudSync:
		return t.CloudSyncMaxAgeSeconds
	case TrueNASScrub:
		return t.ScrubMaxAgeSeconds
	case TrueNASSnapshot:
		return t.SnapshotMaxAgeSeconds
	default:
		return t.ReplicationMaxAgeSeconds
	}
}

func (t *TrueNAS) applyDefaults() {
	t.CloudSyncMaxAgeSeconds = orDefault(t.CloudSyncMaxAgeSeconds, defaultTrueNASDailyMaxAgeSeconds)
	t.SnapshotMaxAgeSeconds = orDefault(t.SnapshotMaxAgeSeconds, defaultTrueNASDailyMaxAgeSeconds)
	t.ReplicationMaxAgeSeconds = orDefault(
		t.ReplicationMaxAgeSeconds,
		defaultTrueNASDailyMaxAgeSeconds,
	)
	t.ScrubMaxAgeSeconds = orDefault(t.ScrubMaxAgeSeconds, defaultTrueNASScrubMaxAgeSeconds)
}

func (t *TrueNAS) validate() error {
	if err := t.validateConnection(); err != nil {
		return err
	}
	for name, value := range map[string]int{
		"cloudSyncMaxAgeSeconds":   t.CloudSyncMaxAgeSeconds,
		"snapshotMaxAgeSeconds":    t.SnapshotMaxAgeSeconds,
		"replicationMaxAgeSeconds": t.ReplicationMaxAgeSeconds,
		"scrubMaxAgeSeconds":       t.ScrubMaxAgeSeconds,
	} {
		if err := seconds(name, value, true); err != nil {
			return err
		}
	}
	if err := t.validateOverrides(); err != nil {
		return err
	}
	return t.validateInventory()
}

func (t *TrueNAS) validateConnection() error {
	if u, err := url.Parse(t.URL); !origin(u, err) {
		return errors.New("url must be an HTTPS origin without credentials, query or fragment")
	}
	if t.ServerName != "" && !Object(t.ServerName) {
		return errors.New("serverName must be a lowercase DNS name")
	}
	if !trueNASUser.MatchString(t.Username) {
		return errors.New("username must be a TrueNAS user name")
	}
	if !absFile(t.APIKeyFile) {
		return errors.New("apiKeyFile must be an absolute file path")
	}
	if t.CAFile != "" && !absFile(t.CAFile) {
		return errors.New("caFile must be an absolute file path")
	}
	if t.Fingerprint != "" && !sha256Fingerprint(t.Fingerprint) {
		return errors.New("fingerprint must be a SHA-256 digest")
	}
	if t.CAFile == "" && t.Fingerprint == "" {
		return errors.New("caFile or fingerprint must pin the TrueNAS certificate")
	}
	return nil
}

// validateInventory rejects invalid keys and keys both expected and excluded.
func (t *TrueNAS) validateInventory() error {
	if err := uniqueNames("expected", t.Expected, false, TrueNASKey); err != nil {
		return err
	}
	if err := uniqueNames("exclude", t.Exclude, false, TrueNASKey); err != nil {
		return err
	}
	skip := map[string]bool{}
	for _, key := range t.Exclude {
		skip[key] = true
	}
	for _, key := range t.Expected {
		if skip[key] {
			return fmt.Errorf("expected and exclude both contain %s", key)
		}
	}
	return nil
}

func (t *TrueNAS) validateOverrides() error {
	if len(t.MaxAgeOverrides) > 5000 {
		return errors.New("maxAgeOverrides exceeds 5000 entries")
	}
	seen := map[string]bool{}
	for i, override := range t.MaxAgeOverrides {
		if !TrueNASKey(override.Target) || seen[override.Target] {
			return fmt.Errorf("invalid or duplicate maxAgeOverrides target: %s", override.Target)
		}
		seen[override.Target] = true
		if err := seconds(
			fmt.Sprintf("maxAgeOverrides[%d].maxAgeSeconds", i),
			override.MaxAgeSeconds,
			true,
		); err != nil {
			return err
		}
	}
	return nil
}

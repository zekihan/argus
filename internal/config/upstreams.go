package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
)

const (
	UpstreamsDefaultStaleAfterDays = 365
	maxCatalogBytes                = 1024 * 1024
	maxUpstreamEntries             = 5000
)

type Upstreams struct {
	Schedule
	AlertSettings

	Enabled               bool            `json:"enabled,omitempty"`
	RequestTimeoutSeconds int             `json:"requestTimeoutSeconds,omitempty"`
	GitHubTokenFile       string          `json:"githubTokenFile,omitempty"`
	UserAgent             string          `json:"userAgent,omitempty"`
	Catalog               []UpstreamEntry `json:"catalog,omitempty"`
	CatalogFile           string          `json:"catalogFile,omitempty"`

	fileCatalog []UpstreamEntry
}

type UpstreamEntry struct {
	Repository     string `json:"repository"`
	Host           string `json:"host,omitempty"`
	StaleAfterDays *int   `json:"staleAfterDays,omitempty"`
	Private        bool   `json:"private,omitempty"`
	UpdateOwner    string `json:"updateOwner,omitempty"`
	Comment        string `json:"comment,omitempty"`
}

func (e UpstreamEntry) GitHub() bool {
	return e.Host == "" || strings.EqualFold(e.Host, "github.com")
}

var upstreamName = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

// UpstreamRepository reports whether name is a usable owner/repository identity.
func UpstreamRepository(name string) bool {
	owner, repo, ok := strings.Cut(name, "/")
	return ok && len(name) <= 253 && upstreamPart(owner) && upstreamPart(repo)
}

func upstreamPart(s string) bool {
	return s != "." && s != ".." && upstreamName.MatchString(s)
}

// Entries returns the inline catalog or the file catalog loaded during validation.
func (u *Upstreams) Entries() []UpstreamEntry {
	if u.CatalogFile != "" {
		return u.fileCatalog
	}
	return u.Catalog
}

func (u *Upstreams) applyDefaults(c *Config) {
	u.IntervalSeconds = orDefault(u.IntervalSeconds, 6*60*60)
	u.CollectionTimeoutSeconds = orDefault(u.CollectionTimeoutSeconds, 180)
	u.RequestTimeoutSeconds = orDefault(u.RequestTimeoutSeconds, 30)
	u.UserAgent = orDefaultString(u.UserAgent, defaultUserAgent)
	interval, timeout, _ := c.Timing(u.Schedule)
	if u.MaxSampleAgeSeconds == 0 && interval > 0 && interval <= maxSeconds &&
		timeout > 0 && timeout <= maxSeconds {
		u.MaxSampleAgeSeconds = min(maxSeconds, max(3*interval, interval+2*timeout+1))
	}
}

func (u *Upstreams) validate() error {
	if err := timing("", u.IntervalSeconds, u.CollectionTimeoutSeconds,
		u.MaxSampleAgeSeconds, u.RequestTimeoutSeconds); err != nil {
		return err
	}
	if u.RequestTimeoutSeconds >= u.CollectionTimeoutSeconds ||
		u.CollectionTimeoutSeconds >= u.IntervalSeconds {
		return errors.New(
			"requestTimeoutSeconds must be less than collectionTimeoutSeconds, which must be less than intervalSeconds",
		)
	}
	if !validUserAgent(u.UserAgent) {
		return errors.New("invalid userAgent")
	}
	if u.GitHubTokenFile != "" && !upstreamFile(u.GitHubTokenFile) {
		return errors.New("githubTokenFile must be an absolute file path")
	}
	if err := u.loadCatalog(); err != nil {
		return err
	}
	return u.validateCatalog()
}

func (u *Upstreams) validateCatalog() error {
	entries := u.Entries()
	if len(entries) == 0 && (u.Enabled || u.Catalog != nil || u.CatalogFile != "") {
		return errors.New("catalog must list at least one repository")
	}
	if len(entries) > maxUpstreamEntries {
		return errors.New("catalog exceeds 5000 entries")
	}
	seen := make(map[string]bool, len(entries))
	for i, entry := range entries {
		if err := entry.validate(); err != nil {
			return fmt.Errorf("catalog entry %d: %w", i+1, err)
		}
		name := strings.ToLower(entry.Repository)
		if seen[name] {
			return fmt.Errorf("catalog entry %d duplicates a repository identity", i+1)
		}
		seen[name] = true
		if u.Enabled && !entry.Private && entry.GitHub() && u.GitHubTokenFile == "" {
			return errors.New("githubTokenFile is required for public GitHub repositories")
		}
	}
	return nil
}

func (e UpstreamEntry) validate() error {
	if !UpstreamRepository(e.Repository) {
		return errors.New("repository must be an owner/repository identity")
	}
	if !e.GitHub() && (!validHostName(e.Host) || strings.HasSuffix(e.Host, ".") ||
		strings.EqualFold(e.Host, "api.github.com")) {
		return errors.New("host must be a forge hostname")
	}
	if e.StaleAfterDays != nil && (*e.StaleAfterDays < 1 || strings.TrimSpace(e.Comment) == "") {
		return errors.New("staleAfterDays must be positive and requires a comment")
	}
	if e.Private && (strings.TrimSpace(e.Comment) == "" || strings.TrimSpace(e.UpdateOwner) == "") {
		return errors.New("private repositories require a comment and an updateOwner")
	}
	return nil
}

func upstreamFile(path string) bool {
	return absFile(path) && !strings.ContainsRune(path, 0)
}

func (u *Upstreams) loadCatalog() error {
	if u.CatalogFile == "" {
		return nil
	}
	if u.Catalog != nil {
		return errors.New("catalog and catalogFile are mutually exclusive")
	}
	if !upstreamFile(u.CatalogFile) {
		return errors.New("catalogFile must be an absolute file path")
	}
	info, err := os.Stat(u.CatalogFile)
	if err != nil {
		return FileError("stat catalogFile", err)
	}
	if !info.Mode().IsRegular() {
		return errors.New("catalogFile must be a regular file")
	}
	f, err := os.Open(u.CatalogFile)
	if err != nil {
		return FileError("open catalogFile", err)
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxCatalogBytes+1))
	if err != nil || len(data) > maxCatalogBytes {
		return errors.New("catalogFile exceeds read budget or cannot be read")
	}
	if err := UniqueJSON(data); err != nil {
		return fmt.Errorf("invalid catalogFile JSON: %s", JSONProblem(err))
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(&u.fileCatalog); err != nil {
		return fmt.Errorf("decode catalogFile: %s", JSONProblem(err))
	}
	return nil
}

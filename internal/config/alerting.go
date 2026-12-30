package config

import (
	"errors"
	"fmt"
	"maps"
	"net/url"
	"path"
	"slices"
	"strings"
	"time"
)

const (
	ModeOff    = "off"
	ModeShadow = "shadow"
	ModeOn     = "on"

	NotifyNone  = "none"
	NotifyQuiet = "quiet"
	NotifyPage  = "page"

	UnitCollection = "collection"
	UnitItem       = "item"
	APIServerGate  = "apiserver"

	policyAccess       = "access"
	policyHosts        = "hosts"
	policyCluster      = "cluster"
	policyCertificates = "certificates"
	policyBackups      = "backups"
	policyUpstream     = "upstream"
	policyDomain       = "domain"
	policyCT           = "ct"
	checkUpstreams     = "upstreams"
)

type AlertSettings struct {
	Alert     string   `json:"alert,omitempty"`
	AlertUnit string   `json:"alertUnit,omitempty"`
	DependsOn []string `json:"dependsOn,omitempty"`
	Gate      string   `json:"gate,omitempty"`
}

type Alerting struct {
	Mode             string                    `json:"mode,omitempty"`
	Modes            map[string]string         `json:"modes,omitempty"`
	Source           string                    `json:"source,omitempty"`
	StatusURL        string                    `json:"statusURL,omitempty"`
	RunbookURL       string                    `json:"runbookURL,omitempty"`
	Telegram         *Telegram                 `json:"telegram,omitempty"`
	WeeklyTest       WeeklyTest                `json:"weeklyTest,omitzero"`
	GroupWaitSeconds *int                      `json:"groupWaitSeconds,omitempty"`
	Policies         map[string]PolicyOverride `json:"policies,omitempty"`
	Maintenance      []Maintenance             `json:"maintenance,omitempty"`
	Mute             []Mute                    `json:"mute,omitempty"`
}

type Telegram struct {
	BotTokenFile string `json:"botTokenFile,omitempty"`
	ChatIDFile   string `json:"chatIDFile,omitempty"`
}

type WeeklyTest struct {
	Weekday string `json:"weekday,omitempty"`
	Time    string `json:"time,omitempty"`
}

type Maintenance struct {
	Name     string   `json:"name"`
	Weekdays []string `json:"weekdays"`
	Start    string   `json:"start"`
	Minutes  int      `json:"minutes"`
	Scope    []string `json:"scope,omitempty"`
}

type Mute struct {
	Item   string    `json:"item"`
	Until  time.Time `json:"until"`
	Reason string    `json:"reason"`
}

type DimensionOverride struct {
	AfterSeconds    *int   `json:"afterSeconds,omitempty"`
	MinFailures     *int   `json:"minFailures,omitempty"`
	Notify          string `json:"notify,omitempty"`
	ReminderSeconds *int   `json:"reminderSeconds,omitempty"`
}

type PolicyOverride struct {
	DimensionOverride

	ResolveAfterSeconds *int                         `json:"resolveAfterSeconds,omitempty"`
	Dimensions          map[string]DimensionOverride `json:"dimensions,omitempty"`
}

// Policy contains resolved defaults and sparse per-dimension overrides.
type Policy struct {
	Failure      FailurePolicy
	ResolveAfter time.Duration
	Dimensions   map[string]DimensionOverride
}

type FailurePolicy struct {
	After, Reminder time.Duration
	MinFailures     int
	Notify          string
}

func (p Policy) ForDimension(name string) FailurePolicy {
	return p.Dimensions[name].apply(p.Failure)
}

func (o DimensionOverride) apply(p FailurePolicy) FailurePolicy {
	if o.AfterSeconds != nil {
		p.After = duration(*o.AfterSeconds)
	}
	if o.ReminderSeconds != nil {
		p.Reminder = duration(*o.ReminderSeconds)
	}
	if o.MinFailures != nil {
		p.MinFailures = *o.MinFailures
	}
	if o.Notify != "" {
		p.Notify = o.Notify
	}
	return p
}

func (o DimensionOverride) merge(add DimensionOverride) DimensionOverride {
	if add.AfterSeconds != nil {
		o.AfterSeconds = add.AfterSeconds
	}
	if add.ReminderSeconds != nil {
		o.ReminderSeconds = add.ReminderSeconds
	}
	if add.MinFailures != nil {
		o.MinFailures = add.MinFailures
	}
	if add.Notify != "" {
		o.Notify = add.Notify
	}
	return o
}

func duration(seconds int) time.Duration { return time.Duration(seconds) * time.Second }

func policy(after, resolve time.Duration) Policy {
	return Policy{
		Failure: FailurePolicy{
			After:       after,
			MinFailures: 2,
			Notify:      NotifyPage,
			Reminder:    24 * time.Hour,
		},
		ResolveAfter: resolve,
	}
}

func builtinPolicies() map[string]Policy {
	backups := policy(30*time.Minute, 0)
	backups.Dimensions = map[string]DimensionOverride{"robustness": {Notify: NotifyNone}}
	// Losing one replica waits for the usual reschedule; a database nobody can
	// reach pages as fast as a failed ingress gate.
	cluster := policy(10*time.Minute, 5*time.Minute)
	cluster.Dimensions = map[string]DimensionOverride{"available": {AfterSeconds: new(3 * 60)}}
	upstream := policy(0, 0)
	upstream.Failure.MinFailures = 1
	upstream.Dimensions = map[string]DimensionOverride{
		"stale":      {Notify: NotifyQuiet, ReminderSeconds: new(7 * 24 * 60 * 60)},
		"collection": {MinFailures: new(2), AfterSeconds: new(6 * 60 * 60)},
		"source":     {MinFailures: new(2), AfterSeconds: new(6 * 60 * 60)},
	}
	// A finding has already waited out the key grace period, so it pages on
	// its first sample. One failed Cert Spotter request does not page; the
	// feed dimension bounds how long polls may fail before coverage is lost.
	ct := policy(0, 0)
	ct.Failure.MinFailures = 1
	ct.Dimensions = map[string]DimensionOverride{
		"collection": {MinFailures: new(2), AfterSeconds: new(60 * 60)},
	}
	return map[string]Policy{
		"ingress":          policy(3*time.Minute, 2*time.Minute),
		"fast":             policy(3*time.Minute, 2*time.Minute),
		"service":          policy(5*time.Minute, 3*time.Minute),
		policyAccess:       policy(10*time.Minute, 5*time.Minute),
		policyHosts:        policy(15*time.Minute, 10*time.Minute),
		policyCluster:      cluster,
		policyCertificates: policy(time.Hour, 10*time.Minute),
		policyBackups:      backups,
		"cronjobs":         policy(5*time.Minute, 0),
		"quick":            policy(time.Minute, 0),
		policyDomain:       policy(time.Hour, 0),
		"upstream":         upstream,
		policyCT:           ct,
	}
}

func (a *Alerting) ResolvedPolicies() map[string]Policy {
	policies := builtinPolicies()
	for name, override := range a.Policies {
		p := policies[name]
		p.Failure = override.apply(p.Failure)
		if override.ResolveAfterSeconds != nil {
			p.ResolveAfter = duration(*override.ResolveAfterSeconds)
		}
		if p.Dimensions == nil && len(override.Dimensions) != 0 {
			p.Dimensions = make(map[string]DimensionOverride)
		}
		for dimension, setting := range override.Dimensions {
			p.Dimensions[dimension] = p.Dimensions[dimension].merge(setting)
		}
		policies[name] = p
	}
	return policies
}

func (a *Alerting) GroupWait() time.Duration {
	if a.GroupWaitSeconds == nil {
		return 30 * time.Second
	}
	return duration(*a.GroupWaitSeconds)
}

// EffectiveMode prefers an exact route or check, followed by the glob with
// the most literal characters. Lexical order breaks ties. Built-in gates
// accept only exact route overrides.
func (a *Alerting) EffectiveMode(scope, check string) string {
	defaultMode := orDefaultString(a.Mode, ModeOff)
	switch scope {
	case APIServerGate, InternetGate:
		return orDefaultString(a.Modes[scope], defaultMode)
	}
	for _, name := range []string{scope, check} {
		if mode := a.Modes[name]; name != "" && mode != "" {
			return mode
		}
	}
	var pattern string
	best := -1
	for candidate := range a.Modes {
		if (scope == "" || !Match(candidate, scope)) && (check == "" || !Match(candidate, check)) {
			continue
		}
		score := globSpecificity(candidate)
		if score > best || score == best && candidate < pattern {
			pattern, best = candidate, score
		}
	}
	if best >= 0 {
		return a.Modes[pattern]
	}
	return defaultMode
}

func globSpecificity(pattern string) int {
	score := 0
	var class, escaped bool
	for _, char := range pattern {
		switch {
		case escaped:
			if !class {
				score++
			}
			escaped = false
		case char == '\\':
			escaped = true
		case class:
			class = char != ']'
		case char == '[':
			class = true
		case char != '*' && char != '?':
			score++
		}
	}
	return score
}

func (a *Alerting) applyDefaults() {
	a.Mode = orDefaultString(a.Mode, ModeOff)
	a.WeeklyTest.Weekday = orDefaultString(a.WeeklyTest.Weekday, "mon")
	a.WeeklyTest.Time = orDefaultString(a.WeeklyTest.Time, "06:00")
	if a.Maintenance == nil {
		a.Maintenance = []Maintenance{{
			Name: "sunday-outage", Weekdays: []string{"sun"}, Start: "03:25", Minutes: 25,
		}}
	}
}

func Match(pattern, name string) bool {
	if strings.ContainsAny(pattern, "*?") && strings.Contains(name, "/") {
		pattern = strings.ReplaceAll(pattern, "/", "\x00")
		name = strings.ReplaceAll(name, "/", "\x00")
	}
	matched, err := path.Match(pattern, name)
	return err == nil && matched
}

func validGlob(pattern string) bool {
	_, err := path.Match(pattern, "")
	return err == nil && pattern != "" && len(pattern) <= 512 &&
		!strings.ContainsAny(pattern, "\x00\r\n\t")
}

func validMode(mode string) bool { return mode == ModeOff || mode == ModeShadow || mode == ModeOn }

func Weekday(day string) (time.Weekday, bool) {
	days := [...]string{"sun", "mon", "tue", "wed", "thu", "fri", "sat"}
	index := slices.Index(days[:], day)
	return time.Weekday(index), index >= 0
}

func MinuteOfDay(value string) (int, bool) {
	at, err := time.Parse("15:04", value)
	return at.Hour()*60 + at.Minute(), err == nil && len(value) == len("15:04")
}

func (a *Alerting) validate() error {
	if a.Mode != "" && !validMode(a.Mode) {
		return errors.New("alerting.mode must be off, shadow or on")
	}
	for pattern, mode := range a.Modes {
		if !validGlob(pattern) || !validMode(mode) {
			return errors.New("alerting.modes must map scope globs to off, shadow or on")
		}
	}
	if err := a.validateMessages(); err != nil {
		return err
	}
	if err := a.validateWindows(); err != nil {
		return err
	}
	return a.validatePolicies()
}

func (a *Alerting) validateMessages() error {
	if a.Telegram != nil && (a.Telegram.BotTokenFile != "" || a.Telegram.ChatIDFile != "") &&
		(!absFile(a.Telegram.BotTokenFile) || !absFile(a.Telegram.ChatIDFile)) {
		return errors.New("alerting.telegram must provide both absolute credential paths")
	}
	if a.StatusURL != "" && !validStatusURL(a.StatusURL) {
		return errors.New("alerting.statusURL must be an HTTP or HTTPS URL without credentials")
	}
	if a.RunbookURL != "" &&
		(!validStatusURL(a.RunbookURL) || strings.Contains(a.RunbookURL, "#")) {
		return errors.New(
			"alerting.runbookURL must be an HTTP or HTTPS URL without credentials or a fragment",
		)
	}
	if _, ok := Weekday(orDefaultString(a.WeeklyTest.Weekday, "mon")); !ok {
		return errors.New("alerting.weeklyTest.weekday must be a three-letter weekday")
	}
	if _, ok := MinuteOfDay(orDefaultString(a.WeeklyTest.Time, "06:00")); !ok {
		return errors.New("alerting.weeklyTest.time must be HH:MM")
	}
	if a.GroupWaitSeconds != nil {
		return seconds("alerting.groupWaitSeconds", *a.GroupWaitSeconds, false)
	}
	return nil
}

func validStatusURL(value string) bool {
	u, err := url.Parse(value)
	return err == nil && len(value) <= 1024 && u.User == nil && u.Hostname() != "" &&
		(u.Scheme == schemeHTTPS || u.Scheme == schemeHTTP)
}

func (a *Alerting) validateWindows() error {
	names := make(map[string]bool)
	for _, window := range a.Maintenance {
		if !Name(window.Name) || names[window.Name] || window.Minutes < 1 || window.Minutes > 1440 {
			return errors.New("invalid maintenance window")
		}
		names[window.Name] = true
		if _, ok := MinuteOfDay(window.Start); !ok {
			return errors.New("maintenance start must be HH:MM")
		}
		if err := uniqueNames("maintenance weekdays", window.Weekdays, true, func(day string) bool {
			_, ok := Weekday(day)
			return ok
		}); err != nil {
			return err
		}
		if err := uniqueNames("maintenance scope", window.Scope, false, validGlob); err != nil {
			return err
		}
	}
	for _, mute := range a.Mute {
		if !validGlob(mute.Item) || mute.Until.IsZero() || strings.TrimSpace(mute.Reason) == "" {
			return errors.New("alerting.mute requires an item glob, until timestamp and reason")
		}
	}
	return nil
}

func (a *Alerting) validatePolicies() error {
	builtins := builtinPolicies()
	for _, name := range slices.Sorted(maps.Keys(a.Policies)) {
		override := a.Policies[name]
		if _, ok := builtins[name]; !ok {
			return errors.New("alerting.policies names an unknown policy")
		}
		if err := override.validate(); err != nil {
			return err
		}
		if override.ResolveAfterSeconds != nil {
			if err := seconds(
				"resolveAfterSeconds",
				*override.ResolveAfterSeconds,
				false,
			); err != nil {
				return err
			}
		}
		for dimension, setting := range override.Dimensions {
			if !Name(strings.ReplaceAll(dimension, "_", "-")) {
				return errors.New("invalid alert policy dimension")
			}
			if err := setting.validate(); err != nil {
				return err
			}
		}
	}
	return nil
}

func (o DimensionOverride) validate() error {
	switch {
	case o.Notify != "" && o.Notify != NotifyNone && o.Notify != NotifyQuiet && o.Notify != NotifyPage:
		return errors.New("alert notify must be none, quiet or page")
	case o.MinFailures != nil && *o.MinFailures < 1:
		return errors.New("alert minFailures must be at least one")
	case o.AfterSeconds != nil && (*o.AfterSeconds < 0 || *o.AfterSeconds > maxSeconds):
		return errors.New("alert afterSeconds is out of range")
	case o.ReminderSeconds != nil && (*o.ReminderSeconds < 1 || *o.ReminderSeconds > maxSeconds):
		return errors.New("alert reminderSeconds is out of range")
	default:
		return nil
	}
}

var defaultCheckPolicies = map[string]string{
	"doh":              "fast",
	"pvcs":             "quick",
	policyHosts:        policyHosts,
	"nodes":            policyCluster,
	"postgres":         policyCluster,
	"pgbackrest":       policyBackups,
	"longhorn":         policyBackups,
	"cronjobs":         "cronjobs",
	policyCertificates: policyCertificates,
	"pki":              policyCertificates,
	"externalsecrets":  policyCluster,
	"argocd":           policyCluster,
	"pbs":              policyBackups,
	checkUpstreams:     policyUpstream,
	checkCT:            policyCT,
	checkTrueNAS:       policyBackups,
}

func (c EnabledCheck) Alerts() AlertSettings {
	a := c.AlertSettings
	a.Alert = orDefaultString(a.Alert, defaultCheckPolicies[c.Name])
	defaultUnit := UnitCollection
	if c.Name == checkUpstreams || c.Name == checkCT {
		defaultUnit = UnitItem
	}
	a.AlertUnit = orDefaultString(a.AlertUnit, defaultUnit)
	a.DependsOn = slices.Clone(a.DependsOn)
	if c.UsesKubernetes() && !slices.Contains(a.DependsOn, APIServerGate) {
		a.DependsOn = append(a.DependsOn, APIServerGate)
	}
	return a
}

func (c EnabledCheck) UsesKubernetes() bool {
	return c.Name != policyHosts && c.Name != "doh" && c.Name != "pbs" &&
		c.Name != checkUpstreams && c.Name != checkCT && c.Name != checkTrueNAS
}

const (
	LonghornVolumesRoute        = "longhorn/volumes"
	LonghornSystemRoute         = "longhorn/system"
	ExternalSecretsRoute        = "externalsecrets"
	ClusterExternalSecretsRoute = "clusterexternalsecrets"
	SecretStoresRoute           = "secretstores"
	ClusterSecretStoresRoute    = "clustersecretstores"
)

func (c EnabledCheck) AlertRoutes() []string {
	switch c.Name {
	case "longhorn":
		return []string{LonghornVolumesRoute, LonghornSystemRoute}
	case ExternalSecretsRoute:
		return []string{
			ExternalSecretsRoute, ClusterExternalSecretsRoute,
			SecretStoresRoute, ClusterSecretStoresRoute,
		}
	default:
		return []string{c.Name}
	}
}

func (c *Config) validateAlerting() error {
	var alerts Alerting
	if c.Alerting != nil {
		alerts = *c.Alerting
		if err := alerts.validate(); err != nil {
			return err
		}
	}
	subjects, err := c.alertGraphSubjects(alerts)
	if err != nil {
		return err
	}
	graph := map[string][]string{APIServerGate: nil}
	gateModes := map[string]int{APIServerGate: modeRank(alerts.EffectiveMode(APIServerGate, ""))}
	if len(c.Probes.Groups()) != 0 {
		graph[InternetGate] = nil
		gateModes[InternetGate] = modeRank(alerts.EffectiveMode(InternetGate, ""))
	}
	for _, subject := range subjects {
		if subject.gate == "" {
			continue
		}
		if _, present := graph[subject.gate]; present {
			return errors.New("duplicate alert gate")
		}
		graph[subject.gate] = subject.deps
		gateModes[subject.gate] = subject.mode
	}
	for _, subject := range subjects {
		if err := subject.validateDependencies(gateModes); err != nil {
			return err
		}
	}
	return validateGateGraph(graph)
}

func (c *Config) alertGraphSubjects(alerts Alerting) ([]alertGraphSubject, error) {
	var subjects []alertGraphSubject
	policies := builtinPolicies()
	for _, check := range c.Enabled() {
		a := check.Alerts()
		if err := a.validate(policies); err != nil {
			return nil, fmt.Errorf("checks.%s: %w", check.Name, err)
		}
		minimum := modeRank(ModeOn)
		for _, route := range check.AlertRoutes() {
			mode := modeRank(alerts.EffectiveMode(route, check.Name))
			minimum = min(minimum, mode)
			subjects = append(subjects, alertGraphSubject{route, "", a.DependsOn, mode})
		}
		if a.Gate != "" {
			subjects = append(subjects, alertGraphSubject{check.Name, a.Gate, a.DependsOn, minimum})
		}
	}
	for _, group := range c.Probes.Groups() {
		mode := modeRank(alerts.EffectiveMode(group.Route(), ProbeScope))
		for _, item := range group.Items {
			subjects = append(subjects, alertGraphSubject{
				group.Route() + "/" + item.Name, item.Gate, item.DependsOn, mode,
			})
		}
	}
	return subjects, nil
}

type alertGraphSubject struct {
	name, gate string
	deps       []string
	mode       int
}

func (s alertGraphSubject) validateDependencies(gates map[string]int) error {
	for _, dep := range s.deps {
		rank, present := gates[dep]
		if !present {
			return fmt.Errorf("%s: unknown alert gate", s.name)
		}
		if s.mode > rank {
			return fmt.Errorf("%s: alert mode exceeds gate %s", s.name, dep)
		}
	}
	return nil
}

func modeRank(mode string) int {
	switch mode {
	case ModeOn:
		return 2
	case ModeShadow:
		return 1
	default:
		return 0
	}
}

func (a AlertSettings) validate(policies map[string]Policy) error {
	if _, present := policies[a.Alert]; !present {
		return errors.New("unknown alert policy")
	}
	if a.AlertUnit != UnitCollection && a.AlertUnit != UnitItem {
		return errors.New("alertUnit must be collection or item")
	}
	if a.Gate != "" && !Name(a.Gate) {
		return errors.New("invalid alert gate")
	}
	return uniqueNames("dependsOn", a.DependsOn, false, Name)
}

func validateGateGraph(graph map[string][]string) error {
	visiting, visited := map[string]bool{}, map[string]bool{}
	var cycle func(string) bool
	cycle = func(gate string) bool {
		if visiting[gate] {
			return true
		}
		if visited[gate] {
			return false
		}
		visiting[gate] = true
		if slices.ContainsFunc(graph[gate], cycle) {
			return true
		}
		delete(visiting, gate)
		visited[gate] = true
		return false
	}
	for gate := range graph {
		if cycle(gate) {
			return errors.New("alert gate dependency cycle")
		}
	}
	return nil
}

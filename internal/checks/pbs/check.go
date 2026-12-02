package pbs

import (
	"context"
	"io"
	"sort"
	"sync/atomic"
	"time"

	"github.com/zekihan/go-commons/metrics"

	"github.com/zekihan/argus/internal/config"
	"github.com/zekihan/argus/internal/result"
)

const (
	Route      = "pbs/backups"
	lastBackup = "argus_pbs_last_backup_timestamp_seconds"
)

const dimensionFreshness = "freshness"

var dimensions = []string{dimensionFreshness}

// Reader lists backup groups.
type Reader interface {
	Groups(ctx context.Context) ([]Group, error)
}

// Check evaluates PBS backup freshness.
type Check struct {
	config         config.PBS
	api            Reader
	metricsEnabled bool
	timestamps     atomic.Pointer[metrics.Registry]
}

// New returns a PBS backup check.
func New(c config.PBS, api Reader, metricsEnabled bool) *Check {
	return &Check{config: c, api: api, metricsEnabled: metricsEnabled}
}

func (c *Check) Name() string { return "pbs" }

func (c *Check) Describe() []result.Collection {
	collection := result.Collection{Route: Route, Check: Route, Dimensions: dimensions}
	for _, key := range sorted(c.config.Expected) {
		collection.Items = append(collection.Items, result.Item{Target: key})
	}
	return []result.Collection{collection}
}

func (c *Check) Collect(ctx context.Context, clock func() time.Time) ([]result.Collection, error) {
	groups, err := c.api.Groups(ctx)
	if err != nil {
		return nil, err
	}
	return c.Evaluate(groups, clock()), nil
}

// Evaluate applies freshness, the expected inventory and the exclusion list.
func (c *Check) Evaluate(groups []Group, now time.Time) []result.Collection {
	excluded := map[string]bool{}
	for _, key := range c.config.Exclude {
		excluded[key] = true
	}
	expected := map[string]bool{}
	for _, key := range c.config.Expected {
		expected[key] = true
	}
	seen := map[string]Group{}
	var unexpected []string
	for _, group := range groups {
		key := group.Key()
		if excluded[key] {
			continue
		}
		if _, ok := seen[key]; ok {
			seen[key] = Group{}
			continue
		}
		seen[key] = group
		if len(expected) > 0 && !expected[key] {
			unexpected = append(unexpected, key)
		}
	}
	var missing []string
	keys := map[string]bool{}
	for key := range seen {
		keys[key] = true
	}
	for _, key := range c.config.Expected {
		if !keys[key] {
			missing = append(missing, key)
		}
		keys[key] = true
	}
	ordered := make([]string, 0, len(keys))
	for key := range keys {
		ordered = append(ordered, key)
	}
	sort.Strings(ordered)
	collection := result.Collection{
		Route: Route, Check: Route, Dimensions: dimensions,
		Results: map[string]string{"inventory": result.Inventory(missing, unexpected)},
		Items:   c.evaluateItems(ordered, seen, now),
	}
	return []result.Collection{collection}
}

// WritePrometheus exports timestamps from the last successful inventory.
func (c *Check) WritePrometheus(w io.Writer) {
	if timestamps := c.timestamps.Load(); timestamps != nil {
		timestamps.WritePrometheus(w)
	}
}

func (c *Check) evaluateItems(keys []string, seen map[string]Group, now time.Time) []result.Item {
	// The registry has no deletion API. Swap a complete snapshot so concurrent
	// scrapes see one inventory and departed series are dropped.
	var timestamps *metrics.Registry
	if c.metricsEnabled {
		timestamps = metrics.New()
	}
	items := make([]result.Item, 0, len(keys))
	for _, key := range keys {
		group, ok := seen[key]
		items = append(items, c.itemFreshness(key, group, ok, now, timestamps))
	}
	if timestamps != nil {
		c.timestamps.Store(timestamps)
	}
	return items
}

// itemFreshness evaluates one ordered key's freshness dimension.
func (c *Check) itemFreshness(
	key string, group Group, ok bool, now time.Time, timestamps *metrics.Registry,
) result.Item {
	item := result.Item{Target: key, Values: map[string]any{}}
	switch {
	case !ok:
		item.Results = map[string]string{dimensionFreshness: result.Reason("missing")}
	case group.Store == "" && group.Type == "" && group.ID == "":
		item.Results = map[string]string{dimensionFreshness: result.Reason("ambiguous")}
	default:
		maximum, single := c.config.MaxAge(key)
		if !single {
			item.Results = map[string]string{dimensionFreshness: result.Reason("ambiguous")}
		} else {
			item.Results, item.Values = freshness(group, now, time.Duration(maximum)*time.Second)
			observeTimestamp(timestamps, group)
		}
	}
	return item
}

func freshness(
	group Group,
	now time.Time,
	maximum time.Duration,
) (map[string]string, map[string]any) {
	values := map[string]any{}
	if config.PBSName(group.Guest) {
		values["guest"] = group.Guest
	}
	if !group.HasLast {
		return map[string]string{dimensionFreshness: result.Reason("no_backup")}, values
	}
	age := now.Sub(group.Last)
	values["lastBackupAt"] = group.Last.UTC().Format(time.RFC3339)
	values["lastBackupAgeSeconds"] = age.Seconds()
	switch {
	case age < 0:
		return map[string]string{
			dimensionFreshness: result.Reason("backup_in_future", result.Dur(age.Seconds())),
		}, values
	case age > maximum:
		return map[string]string{
			dimensionFreshness: result.Reason(
				"backup_stale",
				result.Labeled("last", result.Dur(age.Seconds())),
				result.Labeled("max", result.Dur(maximum.Seconds())),
			),
		}, values
	default:
		return map[string]string{dimensionFreshness: result.OK}, values
	}
}

func observeTimestamp(reg *metrics.Registry, group Group) {
	if reg == nil || !group.HasLast {
		return
	}
	reg.Gauge(lastBackup, metrics.Labels{
		"datastore":   group.Store,
		"backup_type": group.Type,
		"backup_id":   group.ID,
	}).Set(float64(group.Last.Unix()))
}

func sorted(keys []string) []string {
	out := append([]string(nil), keys...)
	sort.Strings(out)
	return out
}

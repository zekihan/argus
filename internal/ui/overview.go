package ui

import (
	"cmp"
	"maps"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/zekihan/argus/internal/alert"
	"github.com/zekihan/argus/internal/status"
	"github.com/zekihan/argus/internal/store"
)

type verdict int

const (
	unhealthy verdict = iota
	pending
	healthy
)

const (
	unhealthyState = "unhealthy"
	pendingState   = "pending"
	healthyState   = "healthy"
)

func (v verdict) Label() string {
	return [...]string{"Unhealthy", "Pending", "Healthy"}[v]
}

func (v verdict) Class() string {
	return [...]string{unhealthyState, pendingState, healthyState}[v]
}

func itemVerdict(item alert.ItemStatus) verdict {
	switch {
	case item.Healthy:
		return healthy
	case item.ObservedAt.IsZero():
		return pending
	default:
		return unhealthy
	}
}

type tally struct {
	Unhealthy int
	Pending   int
	Healthy   int
}

func (t *tally) Total() int { return t.Unhealthy + t.Pending + t.Healthy }

func (t *tally) add(v verdict) {
	switch v {
	case unhealthy:
		t.Unhealthy++
	case pending:
		t.Pending++
	case healthy:
		t.Healthy++
	default:
		return
	}
}

type overviewItem struct {
	status.Row

	Verdict verdict
}

type group struct {
	Name  string
	Items []overviewItem
	Count tally
}

type band struct {
	Start, End time.Time
}

type healthSummary struct {
	AsOf          time.Time
	Count         tally
	OpenCount     int
	OpenTruncated bool
	Truncated     bool
	UnhealthyURL  string
}

func newHealthSummary(asOf time.Time, truncated bool, incidents alert.IncidentList) healthSummary {
	return healthSummary{
		AsOf:          asOf,
		Truncated:     truncated,
		OpenCount:     len(incidents.Open),
		OpenTruncated: incidents.Truncated,
	}
}

type detailSnapshot struct {
	AsOf       time.Time
	RefreshURL string
	Name       string
}

type overview struct {
	healthSummary

	Header              pageHeader
	Open                []alert.IncidentView
	Maintenance         []alert.ActiveMaintenance
	Notifications       status.Notifications
	HistoryAvailable    bool
	Groups              []group
	Suppressed          []status.Row
	Bands               [7]band
	Search, Filter      string
	Focus               string
	LiveSummary         bool
	View                url.Values
	ViewURL             string
	Shown               int
	RefreshToggle       string
	RefreshNow          string
	reloadURL           string
	ClearFilters        string
	LatestNotifications string
	OlderNotifications  string
}

func overviewPage(
	snapshot status.Snapshot,
	incidents alert.IncidentList,
	notifications status.Notifications,
	query url.Values,
) *overview {
	view := overviewQuery(query)
	p := &overview{
		healthSummary:    newHealthSummary(snapshot.AsOf, snapshot.Truncated, incidents),
		Header:           pageHeader{Title: "Argus status"},
		Open:             incidents.Open,
		Maintenance:      snapshot.Maintenance,
		Notifications:    notifications,
		HistoryAvailable: snapshot.HistoryAvailable,
		Search:           view.Get(searchParam),
		Filter:           view.Get(verdictParam),
		View:             view,
	}
	if focus := query.Get(focusParam); sectionForFocus(focus) != "" {
		p.Focus = focus
	}
	p.LiveSummary = view.Get(refreshParam) == refreshOn
	p.setLinks(query.Get(reloadParam))

	start := store.ItemDaysStart(p.AsOf)
	for i := range p.Bands {
		end := start.Add(24 * time.Hour)
		p.Bands[i] = band{Start: start, End: end}
		if end.After(p.AsOf) {
			p.Bands[i].End = p.AsOf
		}
		start = end
	}
	p.addItems(snapshot.Items)
	return p
}

func (p *overview) Filtered() bool { return p.Search != "" || p.Filter != "" }

func (p *overview) LiveHealth() *healthSummary {
	summary := p.healthSummary
	summary.UnhealthyURL = ""
	return &summary
}

func (p *overview) SnapshotAt(anchor, name string) detailSnapshot {
	link := p.reloadURL + "#" + anchor
	if sectionForRow(anchor) != "" {
		link = focusedURL(p.reloadURL, anchor)
	}
	return detailSnapshot{AsOf: p.AsOf, RefreshURL: link, Name: name}
}

func (p *overview) OpenSuppressions() bool { return sectionForFocus(p.Focus) == suppressions }

func (p *overview) FallbackURL() string {
	section := sectionForRow(p.Focus)
	switch section {
	case monitored:
		for _, group := range p.Groups {
			for _, item := range group.Items {
				if rowID(item.ItemKey, "check") == p.Focus {
					return ""
				}
			}
		}
	case suppressions:
		for _, row := range p.Suppressed {
			if rowID(row.ItemKey, "suppressed") == p.Focus {
				return ""
			}
		}
	default:
		return ""
	}
	return overviewLocation{Base: p.ViewURL, Focus: section}.URL()
}

func (p *healthSummary) Headline() string {
	switch {
	case p.Count.Unhealthy > 0:
		return "Some items are unhealthy"
	case p.Count.Pending > 0:
		return "Waiting for check results"
	case p.Truncated:
		return "Monitoring overview is incomplete"
	case p.Count.Healthy > 0:
		return "All monitored items healthy"
	default:
		return "No monitored items"
	}
}

func (p *healthSummary) Tone() string {
	switch {
	case p.Count.Unhealthy > 0:
		return unhealthyState
	case p.Count.Pending > 0:
		return pendingState
	case p.Count.Healthy > 0 && !p.Truncated:
		return healthyState
	default:
		return "unknown"
	}
}

func (p *overview) addItems(items []status.Row) {
	groupIndexes := make(map[string]int)
	search := strings.ToLower(p.Search)
	for _, row := range items {
		v := itemVerdict(row.ItemStatus)
		p.Count.add(v)
		if row.BlockedBy != "" || row.Muted {
			p.Suppressed = append(p.Suppressed, row)
		}
		if p.Filter != "" && v.Class() != p.Filter {
			continue
		}
		if search != "" && !strings.Contains(strings.ToLower(row.Group), search) &&
			!strings.Contains(strings.ToLower(itemName(row.ItemKey)), search) {
			continue
		}
		i, found := groupIndexes[row.Group]
		if !found {
			i = len(p.Groups)
			groupIndexes[row.Group] = i
			p.Groups = append(p.Groups, group{Name: row.Group})
		}
		p.Groups[i].Items = append(p.Groups[i].Items, overviewItem{row, v})
		p.Groups[i].Count.add(v)
		p.Shown++
	}
	for _, group := range p.Groups {
		slices.SortStableFunc(group.Items, func(a, b overviewItem) int {
			return cmp.Compare(a.Verdict, b.Verdict)
		})
	}
	slices.SortFunc(p.Groups, func(a, b group) int { return strings.Compare(a.Name, b.Name) })
}

func (p *overview) setLinks(reload string) {
	query := p.View
	p.ViewURL = pageURL("/", query)
	// A distinct query forces a new request even when the destination has a fragment.
	p.reloadURL = pageURL("/", refreshQuery(query, reload))
	p.RefreshNow = p.refreshLocation(p.reloadURL)
	if p.LiveSummary {
		p.Header.BrandURL = "/?refresh=on"
	}
	toggle := maps.Clone(query)
	if p.LiveSummary {
		toggle.Del(refreshParam)
	} else {
		toggle.Set(refreshParam, refreshOn)
	}
	p.RefreshToggle = p.refreshLocation(pageURL("/", toggle))
	p.LatestNotifications, p.OlderNotifications = pageLinks(
		"/", query, p.Notifications.NextBefore, "#notifications",
	)
	filters := maps.Clone(query)
	filters.Del(searchParam)
	filters.Del(verdictParam)
	p.ClearFilters = pageURL("/", filters) + "#monitored"
	filters.Set(verdictParam, unhealthyState)
	p.UnhealthyURL = pageURL("/", refreshQuery(filters, reload)) + "#monitored"
}

func refreshQuery(query url.Values, previous string) url.Values {
	next := maps.Clone(query)
	if previous == "1" {
		next.Set(reloadParam, "0")
	} else {
		next.Set(reloadParam, "1")
	}
	return next
}

func (p *overview) refreshLocation(base string) string {
	switch {
	case p.Focus != "":
		return focusedURL(base, p.Focus)
	case p.Filtered():
		return base + "#monitored"
	default:
		return base
	}
}

func currentOverviewItem(snapshot status.Snapshot, key store.ItemKey) *overviewItem {
	for _, row := range snapshot.Items {
		if row.ItemKey == key {
			return &overviewItem{Row: row, Verdict: itemVerdict(row.ItemStatus)}
		}
	}
	return nil
}

package status

import (
	"context"
	"errors"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/zekihan/argus/internal/result"
	"github.com/zekihan/argus/internal/store"
)

const (
	defaultPageSize = 50
	maxPageSize     = 100
	singleton       = "-"
)

var errPage = errors.New("invalid_pagination")

type Page struct {
	limit  int
	before *store.SampleCursor
}

func ParsePage(query url.Values) (Page, error) {
	page := Page{limit: defaultPageSize}
	if limits, ok := query["limit"]; ok {
		if len(limits) != 1 {
			return Page{}, errPage
		}
		limit, err := strconv.Atoi(limits[0])
		if err != nil || limit < 1 {
			return Page{}, errPage
		}
		page.limit = min(limit, maxPageSize)
	}
	if before, ok := query["before"]; ok {
		if len(before) != 1 {
			return Page{}, errPage
		}
		cursor, err := parseCursor(before[0])
		if err != nil {
			return Page{}, err
		}
		page.before = &cursor
	}
	return page, nil
}

func parseCursor(value string) (store.SampleCursor, error) {
	nanos, id, found := strings.Cut(value, ".")
	at, atErr := strconv.ParseInt(nanos, 10, 64)
	row, idErr := strconv.ParseInt(id, 10, 64)
	if !found || atErr != nil || at <= 0 || idErr != nil || row <= 0 {
		return store.SampleCursor{}, errPage
	}
	return store.SampleCursor{EndedAt: time.Unix(0, at).UTC(), ID: row}, nil
}

func cursor(at time.Time, id int64) string {
	return strconv.FormatInt(at.UnixNano(), 10) + "." + strconv.FormatInt(id, 10)
}

func (p Page) NextQuery(next string) string {
	return url.Values{"before": {next}, "limit": {strconv.Itoa(p.limit)}}.Encode()
}

// ItemPath escapes the collection and item independently because either can
// contain slashes. Singleton collections have an empty item key in the store.
func ItemPath(key store.ItemKey) string {
	item := key.Item
	switch item {
	case "":
		item = singleton
	case singleton:
		return url.PathEscape(key.Collection) + "/%2D"
	}
	return url.PathEscape(key.Collection) + "/" + url.PathEscape(item)
}

func ParseItemPath(path string) (store.ItemKey, bool) {
	collection, item, found := strings.Cut(path, "/")
	if !found || collection == "" || item == "" || strings.HasSuffix(item, "/") {
		return store.ItemKey{}, false
	}
	if item == singleton {
		item = ""
	}
	route, routeErr := url.PathUnescape(collection)
	target, targetErr := url.PathUnescape(item)
	return store.ItemKey{Collection: route, Item: target}, routeErr == nil && targetErr == nil
}

type History struct {
	store.ItemKey

	Available  bool     `json:"available"`
	Samples    []Sample `json:"samples"`
	NextBefore string   `json:"nextBefore,omitempty"`
}

type Sample struct {
	StartedAt time.Time         `json:"startedAt"`
	EndedAt   time.Time         `json:"endedAt"`
	Healthy   bool              `json:"healthy"`
	Failures  map[string]string `json:"failures,omitempty"`
	LatencyMS *float64          `json:"latencyMs"`
}

func (s *Source) History(
	ctx context.Context, key store.ItemKey, now time.Time, page Page,
) (History, bool, error) {
	out := History{ItemKey: key, Samples: []Sample{}, Available: s.store != nil}
	found := s.engine.HasItem(key)
	if s.store == nil {
		return out, found, nil
	}
	readCtx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	rows, err := s.store.HistorySince(readCtx, key, now.Add(-window), page.before, page.limit+1)
	if err != nil {
		return out, found, err
	}
	if len(rows) == 0 && !found && page.before != nil {
		// A retired item can still have a valid final page.
		first, err := s.store.HistorySince(readCtx, key, now.Add(-window), nil, 1)
		return out, len(first) != 0, err
	}
	if len(rows) > page.limit {
		rows = rows[:page.limit]
		last := rows[len(rows)-1]
		out.NextBefore = cursor(last.EndedAt, last.ID)
	}
	for _, row := range rows {
		for name, reason := range row.Failures {
			row.Failures[name] = result.ReasonCode(reason)
		}
		out.Samples = append(out.Samples, Sample{
			row.StartedAt, row.EndedAt, row.Healthy, row.Failures, milliseconds(row.Latency),
		})
	}
	return out, found || len(rows) > 0, nil
}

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

func (p Page) Limit() int { return p.limit }

// ItemPath escapes each segment and preserves the separators. A singleton uses
// just the collection path. An empty return means Gatehouse cannot forward the path as-is.
func ItemPath(key store.ItemKey) string {
	path := key.Collection
	if key.Item != "" {
		path += "/" + key.Item
	}
	if key.Collection == "" || !validItemPath(path) {
		return ""
	}
	segments := strings.Split(path, "/")
	for i, segment := range segments {
		segments[i] = url.PathEscape(segment)
	}
	return strings.Join(segments, "/")
}

func (s *Source) ParseItemPath(escaped string) (store.ItemKey, bool) {
	path, err := url.PathUnescape(escaped)
	if err != nil || strings.Count(path, "/") != strings.Count(escaped, "/") ||
		!validItemPath(path) {
		return store.ItemKey{}, false
	}
	return s.engine.ResolveItemPath(path)
}

func validItemPath(path string) bool {
	if strings.ContainsAny(path, "\\%;?#") ||
		strings.ContainsFunc(path, func(r rune) bool { return r < ' ' || r == 0x7f }) {
		return false
	}
	for segment := range strings.SplitSeq(path, "/") {
		switch segment {
		case "", ".", "..":
			return false
		}
	}
	return true
}

type History struct {
	store.ItemKey

	Available  bool     `json:"available"`
	Samples    []Sample `json:"samples"`
	NextBefore string   `json:"nextBefore,omitempty"`
}

func (s *Source) HasItem(key store.ItemKey) bool {
	return s.engine.HasItem(key)
}

type Sample struct {
	StartedAt time.Time           `json:"startedAt"`
	EndedAt   time.Time           `json:"endedAt"`
	Healthy   bool                `json:"healthy"`
	Failures  map[string]string   `json:"failures,omitempty"`
	LatencyMS *float64            `json:"latencyMs"`
	Timings   result.PhaseTimings `json:"timings,omitzero"`
}

func (s *Source) History(
	ctx context.Context, key store.ItemKey, now time.Time, page Page,
) (History, bool, error) {
	out := History{ItemKey: key, Samples: []Sample{}, Available: s.store != nil}
	found := s.HasItem(key)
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
			StartedAt: row.StartedAt, EndedAt: row.EndedAt, Healthy: row.Healthy,
			Failures: row.Failures, LatencyMS: milliseconds(row.Latency), Timings: row.Timings,
		})
	}
	return out, found || len(rows) > 0, nil
}

package status

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"time"

	"github.com/zekihan/argus/internal/alert"
	"github.com/zekihan/argus/internal/result"
	"github.com/zekihan/argus/internal/store"
)

const maxOpenIncidents = maxItems

type Incidents struct {
	Open             []alert.IncidentView `json:"open"`
	Closing          []alert.IncidentView `json:"closing"`
	Recent           []alert.IncidentView `json:"recent"`
	NextBefore       string               `json:"nextBefore,omitempty"`
	HistoryAvailable bool                 `json:"historyAvailable"`
	OpenTruncated    bool                 `json:"openTruncated,omitempty"`
}

func (s *Source) OpenIncidents(now time.Time) alert.IncidentList {
	return s.engine.IncidentViews(now, maxOpenIncidents)
}

func (s *Source) Incidents(ctx context.Context, now time.Time, page Page) (Incidents, error) {
	current := s.OpenIncidents(now)
	out := Incidents{
		Open: current.Open, Closing: current.Closing, Recent: []alert.IncidentView{},
		OpenTruncated: current.Truncated, HistoryAvailable: s.store != nil,
	}
	if s.store == nil {
		return out, nil
	}
	readCtx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	rows, err := s.store.RecentIncidents(readCtx, now.Add(-window), page.before, page.limit+1)
	if err != nil {
		return out, err
	}
	if len(rows) > page.limit {
		rows = rows[:page.limit]
		last := rows[len(rows)-1]
		out.NextBefore = cursor(last.ClosedAt, last.ID)
	}
	for _, row := range rows {
		view, err := decodeIncident(row)
		if err != nil {
			return out, err
		}
		out.Recent = append(out.Recent, view)
	}
	return out, nil
}

func (s *Source) Incident(
	ctx context.Context, id int64, now time.Time,
) (alert.IncidentView, bool, error) {
	if view, ok := s.engine.IncidentView(id); ok {
		return view, true, nil
	}
	if s.store == nil {
		return alert.IncidentView{}, false, nil
	}
	readCtx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	rows, err := s.store.Incident(readCtx, id)
	if err != nil || len(rows) == 0 ||
		(!rows[0].ClosedAt.IsZero() && rows[0].ClosedAt.Before(now.Add(-window))) {
		return alert.IncidentView{}, false, err
	}
	view, err := decodeIncident(rows[0])
	return view, err == nil, err
}

func decodeIncident(row store.Incident) (alert.IncidentView, error) {
	var incident alert.Incident
	err := json.Unmarshal(row.Document, &incident)
	return incident.View(), err
}

type Notification struct {
	At          time.Time
	Kind        string
	Outcome     string
	IncidentIDs []int64
}

type Notifications struct {
	Entries    []Notification
	Subjects   map[int64]store.ItemKey
	NextBefore string
	Available  bool
}

func (s *Source) Notifications(
	ctx context.Context,
	now time.Time,
	page Page,
) (Notifications, error) {
	out := Notifications{Available: s.store != nil}
	if s.store == nil {
		return out, nil
	}
	readCtx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	rows, err := s.store.RecentNotifications(readCtx, now.Add(-window), page.before, page.limit+1)
	if err != nil {
		return out, err
	}
	if len(rows) > page.limit {
		rows = rows[:page.limit]
		last := rows[len(rows)-1]
		out.NextBefore = cursor(last.At, last.ID)
	}
	ids := make(map[int64]struct{})
	for _, row := range rows {
		out.Entries = append(out.Entries, Notification{
			At: row.At, Kind: result.ReasonCode(row.Kind),
			Outcome: result.ReasonCode(row.Outcome), IncidentIDs: row.IncidentIDs,
		})
		for _, id := range row.IncidentIDs {
			ids[id] = struct{}{}
		}
	}
	if subjects, err := s.store.IncidentKeys(readCtx, slices.Collect(maps.Keys(ids))); err == nil {
		out.Subjects = subjects
	}
	return out, nil
}

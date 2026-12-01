// Package ui serves Argus's private status page and public watchdog.
package ui

import (
	"bytes"
	"fmt"
	"html/template"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	_ "embed"

	"github.com/zekihan/argus/internal/alert"
	"github.com/zekihan/argus/internal/status"
	"github.com/zekihan/argus/internal/store"
)

//go:embed status.html
var pageHTML string

var page = template.Must(template.New("status").Funcs(template.FuncMap{
	"utc":      func(t time.Time) string { return t.UTC().Format("2006-01-02 15:04:05Z") },
	"itemPath": status.ItemPath,
	"percent":  func(f float64) float64 { return f * 100 },
	"ms":       func(f float64) string { return fmt.Sprintf("%.2f ms", f) },
	"dayState": dayState,
}).Parse(pageHTML))

type Handler struct {
	Source *status.Source
}

type group struct {
	Name  string
	Items []status.Row
}

type home struct {
	Groups           []group
	Open             []alert.IncidentView
	OpenTruncated    bool
	Maintenance      []alert.ActiveMaintenance
	Notifications    status.Notifications
	HistoryAvailable bool
	Truncated        bool
	Next             string
}

type itemPage struct {
	status.History

	Next string
}

func (h Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	commonHeaders(w)
	path, itemRoute := strings.CutPrefix(r.URL.EscapedPath(), "/items/")
	var key store.ItemKey
	var validItem bool
	if itemRoute && h.Source != nil {
		key, validItem = h.Source.ParseItemPath(path)
	}
	switch {
	case r.URL.Path == "/", r.URL.Path == "/healthz", r.URL.Path == "/health", validItem:
	default:
		http.NotFound(w, r)
		return
	}
	if !readMethod(w, r) {
		return
	}
	now := time.Now()
	switch r.URL.Path {
	case "/healthz", "/health":
		replyJSON(w, r, http.StatusOK, "{\"healthy\":true}\n")
	case "/":
		h.home(w, r, now)
	default:
		h.item(w, r, key, now)
	}
}

func (h Handler) home(w http.ResponseWriter, r *http.Request, now time.Time) {
	if selection := r.URL.Query().Get("incident"); selection != "" {
		h.incident(w, r, now, selection)
		return
	}
	pagination, err := status.ParsePage(r.URL.Query())
	if err != nil {
		http.Error(w, "invalid_pagination", http.StatusBadRequest)
		return
	}
	snapshot := h.Source.Snapshot(r.Context(), now)
	incidents := h.Source.OpenIncidents(now)
	notifications, err := h.Source.Notifications(r.Context(), now, pagination)
	if err != nil {
		notifications.Available = false
	}
	data := home{
		Groups: groupItems(
			snapshot.Items,
		),
		Open:             incidents.Open,
		OpenTruncated:    incidents.Truncated,
		Maintenance:      snapshot.Maintenance,
		Notifications:    notifications,
		HistoryAvailable: snapshot.HistoryAvailable,
		Truncated:        snapshot.Truncated,
	}
	if notifications.NextBefore != "" {
		data.Next = pagination.NextQuery(notifications.NextBefore)
	}
	render(w, r, "home", data)
}

func groupItems(items []status.Row) []group {
	var groups []group
	index := make(map[string]int)
	for _, item := range items {
		i, found := index[item.Group]
		if !found {
			i = len(groups)
			index[item.Group] = i
			groups = append(groups, group{Name: item.Group})
		}
		groups[i].Items = append(groups[i].Items, item)
	}
	slices.SortFunc(groups, func(a, b group) int { return strings.Compare(a.Name, b.Name) })
	return groups
}

func (h Handler) item(w http.ResponseWriter, r *http.Request, key store.ItemKey, now time.Time) {
	pagination, err := status.ParsePage(r.URL.Query())
	if err != nil {
		http.Error(w, "invalid_pagination", http.StatusBadRequest)
		return
	}
	history, found, err := h.Source.History(r.Context(), key, now, pagination)
	switch {
	case err != nil:
		http.Error(w, "history_unavailable", http.StatusServiceUnavailable)
	case !found:
		http.NotFound(w, r)
	default:
		data := itemPage{History: history}
		if history.NextBefore != "" {
			data.Next = pagination.NextQuery(history.NextBefore)
		}
		render(w, r, "item", data)
	}
}

func (h Handler) incident(w http.ResponseWriter, r *http.Request, now time.Time, selection string) {
	id, err := strconv.ParseInt(selection, 10, 64)
	if err != nil || id < 1 {
		http.NotFound(w, r)
		return
	}
	incident, found, err := h.Source.Incident(r.Context(), id, now)
	switch {
	case err != nil:
		http.Error(w, "history_unavailable", http.StatusServiceUnavailable)
	case !found:
		http.NotFound(w, r)
	default:
		render(w, r, "incident", incident)
	}
}

func dayState(day status.Day) string {
	switch {
	case day.ObservedSeconds == 0:
		return "unknown"
	case day.HealthySeconds < day.ObservedSeconds:
		return "failed"
	default:
		return "healthy"
	}
}

func render(w http.ResponseWriter, r *http.Request, name string, data any) {
	var body bytes.Buffer
	if err := page.ExecuteTemplate(&body, name, data); err != nil {
		http.Error(w, "response_encoding_error", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().
		Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; base-uri 'none'; frame-ancestors 'none'")
	if r.Method != http.MethodHead {
		if _, err := body.WriteTo(w); err != nil {
			return
		}
	}
}

func commonHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
}

func readMethod(w http.ResponseWriter, r *http.Request) bool {
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		return true
	}
	w.Header().Set("Allow", "GET, HEAD")
	http.Error(w, "method_not_allowed", http.StatusMethodNotAllowed)
	return false
}

func replyJSON(w http.ResponseWriter, r *http.Request, code int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	if r.Method != http.MethodHead {
		if _, err := w.Write([]byte(body)); err != nil {
			return
		}
	}
}

// Watchdog serves only the public watchdog endpoint.
func Watchdog(up func(time.Time) bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		commonHeaders(w)
		if r.URL.Path != "/watchdog" {
			http.NotFound(w, r)
			return
		}
		if !readMethod(w, r) {
			return
		}
		if up(time.Now()) {
			replyJSON(w, r, http.StatusOK, "{\"status\":\"up\"}\n")
		} else {
			replyJSON(w, r, http.StatusServiceUnavailable, "{\"status\":\"down\"}\n")
		}
	})
}

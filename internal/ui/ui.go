// Package ui serves Argus's private status page and public watchdog.
package ui

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html/template"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/zekihan/argus/internal/alert"
	"github.com/zekihan/argus/internal/result"
	"github.com/zekihan/argus/internal/status"
	"github.com/zekihan/argus/internal/store"
)

//go:embed status.html styles.html live-summary.js
var assets embed.FS

const utcLayout = "02 Jan 2006, 15:04:05 UTC"

var page = template.Must(template.New("status").Funcs(template.FuncMap{
	"utc":         func(t time.Time) string { return t.UTC().Format(utcLayout) },
	"iso":         func(t time.Time) string { return t.UTC().Format(time.RFC3339) },
	"bandTime":    func(t time.Time) string { return t.UTC().Format("02 Jan 15:04") },
	"itemName":    itemName,
	"itemURL":     itemURL,
	"incidentURL": incidentURL,
	"rowID":       rowID,
	"focusedURL":  focusedURL,
	"percent":     func(f float64) string { return fmt.Sprintf("%.2f%%", f*100) },
	"ms":          func(f float64) string { return fmt.Sprintf("%.2f ms", f) },
	"dayState":    dayState,
	"dayLabel":    dayLabel,
	"observed":    observed,
	"label":       label,
	"outcome":     outcome,
	"mode":        mode,
}).ParseFS(assets, "status.html", "styles.html", liveScriptTemplate))

var liveScriptHash = scriptHash()

type Handler struct {
	Source *status.Source
}

type pageHeader struct {
	Title    string
	LinkBase string
	BrandURL string
}

func (h pageHeader) SectionURL(section string) string {
	return overviewLocation{Base: h.LinkBase, Section: section}.URL()
}

const liveScriptTemplate = "live-summary.js"

func scriptHash() string {
	script, err := assets.ReadFile(liveScriptTemplate)
	if err != nil {
		panic("live summary script is missing")
	}
	sum := sha256.Sum256(script)
	return base64.StdEncoding.EncodeToString(sum[:])
}

type itemPage struct {
	status.History

	Header            pageHeader
	Return            overviewLocation
	Current           *overviewItem
	CoverageAvailable bool
	Latest, Older     string
}

type incidentPage struct {
	alert.IncidentView

	Header     pageHeader
	Return     overviewLocation
	SubjectURL string
}

type errorPage struct {
	Header pageHeader
	Title  string
	Detail string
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
		showError(w, r, http.StatusNotFound, "Page not found",
			"Check the address or return to the status overview.")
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
	query := r.URL.Query()
	if selection := query.Get("incident"); selection != "" {
		h.incident(w, r, now, selection)
		return
	}
	if query.Get("panel") == "live-health" {
		h.liveHealth(w, r, now)
		return
	}
	pagination, err := status.ParsePage(query)
	if err != nil {
		badPagination(w, r)
		return
	}
	var snapshot status.Snapshot
	switch query.Get(reloadParam) {
	case "0", "1":
		snapshot = h.Source.Refresh(r.Context(), now)
	default:
		snapshot = h.Source.Snapshot(r.Context(), now)
	}
	incidents := h.Source.OpenIncidents(now)
	notifications, err := h.Source.Notifications(r.Context(), now, pagination)
	if err != nil {
		notifications.Available = false
	}
	data := overviewPage(snapshot, incidents, notifications, query)
	if fallback := data.FallbackURL(); fallback != "" {
		w.Header().Set("Location", fallback)
		w.WriteHeader(http.StatusSeeOther)
		return
	}
	render(w, r, http.StatusOK, "home", data)
}

type liveHealthData struct {
	AsOf          time.Time `json:"asOf"`
	Revision      string    `json:"revision"`
	Updated       string    `json:"updated"`
	Headline      string    `json:"headline"`
	Tone          string    `json:"tone"`
	Healthy       int       `json:"healthy"`
	Unhealthy     int       `json:"unhealthy"`
	Pending       int       `json:"pending"`
	Open          int       `json:"open"`
	OpenTruncated bool      `json:"openTruncated"`
}

func (h Handler) liveHealth(w http.ResponseWriter, r *http.Request, now time.Time) {
	current := h.Source.Current(now)
	incidents := h.Source.OpenIncidents(now)
	summary := newHealthSummary(now.UTC(), current.Truncated, incidents, true)
	for _, item := range current.Items {
		summary.addItem(item)
	}
	body, err := json.Marshal(liveHealthData{
		AsOf:          summary.AsOf,
		Revision:      summary.Revision(),
		Updated:       summary.AsOf.Format(utcLayout),
		Headline:      summary.Headline(),
		Tone:          summary.Tone(),
		Healthy:       summary.Count.Healthy,
		Unhealthy:     summary.Count.Unhealthy,
		Pending:       summary.Count.Pending,
		Open:          summary.OpenCount,
		OpenTruncated: summary.OpenTruncated,
	})
	if err != nil {
		http.Error(w, "response_encoding_error", http.StatusServiceUnavailable)
		return
	}
	replyJSON(w, r, http.StatusOK, string(body))
}

func (h Handler) item(w http.ResponseWriter, r *http.Request, key store.ItemKey, now time.Time) {
	query := r.URL.Query()
	pagination, err := status.ParsePage(query)
	if err != nil {
		badPagination(w, r)
		return
	}
	history, found, err := h.Source.History(r.Context(), key, now, pagination)
	switch {
	case err != nil:
		showError(w, r, http.StatusServiceUnavailable, "Sample history unavailable",
			"Try refreshing this page in a moment.")
	case !found:
		showError(w, r, http.StatusNotFound, "Item not found",
			"The item may have been removed and its sample history may have expired.")
	default:
		latest, older := pageLinks(r.URL.EscapedPath(), query, history.NextBefore, "#samples")
		back := returnLocation(query, monitored)
		current, coverageAvailable := h.Source.ItemSnapshot(r.Context(), key, now)
		data := itemPage{
			History: history,
			Header: pageHeader{
				Title:    itemName(key) + " · Argus",
				LinkBase: back.Base,
				BrandURL: back.Base,
			},
			Return:            back,
			CoverageAvailable: coverageAvailable,
			Latest:            latest,
			Older:             older,
		}
		if current != nil {
			data.Current = &overviewItem{Row: *current, Verdict: itemVerdict(current.ItemStatus)}
		}
		render(w, r, http.StatusOK, "item", data)
	}
}

func (h Handler) incident(w http.ResponseWriter, r *http.Request, now time.Time, selection string) {
	id, err := strconv.ParseInt(selection, 10, 64)
	if err != nil || id < 1 {
		showError(w, r, http.StatusNotFound, "Incident not found", "Check the incident link.")
		return
	}
	incident, found, err := h.Source.Incident(r.Context(), id, now)
	switch {
	case err != nil:
		showError(w, r, http.StatusServiceUnavailable, "Incident history unavailable",
			"Try refreshing this page in a moment.")
	case !found:
		showError(w, r, http.StatusNotFound, "Incident not found",
			"The incident may be older than the seven-day history.")
	default:
		section := openAlerts
		if !incident.Closed.IsZero() {
			section = noticeLog
		}
		back := returnLocation(r.URL.Query(), section)
		data := incidentPage{
			IncidentView: incident,
			Header: pageHeader{
				Title:    "Incident #" + strconv.FormatInt(id, 10) + " · Argus",
				LinkBase: back.Base,
				BrandURL: back.Base,
			},
			Return: back,
		}
		key := store.ItemKey{Collection: incident.Collection, Item: incident.Item}
		if key.Item != "" || h.Source.HasItem(key) {
			data.SubjectURL = itemURL(key, back.Base, back.Section, back.Focus)
		}
		render(w, r, http.StatusOK, "incident", data)
	}
}

func dayState(day status.Day) string {
	switch {
	case day.ObservedSeconds == 0:
		return "unknown"
	case day.HealthySeconds < day.ObservedSeconds:
		return "failed"
	default:
		return healthyState
	}
}

func dayLabel(day status.Day) string {
	switch dayState(day) {
	case healthyState:
		return "100% availability"
	case "failed":
		return fmt.Sprintf("%.2f%% availability", day.HealthySeconds/day.ObservedSeconds*100)
	default:
		return "No data"
	}
}

func observed(seconds float64) string {
	if seconds < 1 {
		return "Under 1s observed"
	}
	return result.Duration(seconds) + " observed"
}

func label(value string) string {
	value = strings.ReplaceAll(value, "_", " ")
	runes := []rune(value)
	if len(runes) > 0 {
		runes[0] = unicode.ToUpper(runes[0])
	}
	return string(runes)
}

func outcome(value string) string {
	switch value {
	case "ok":
		return "Delivered"
	case "shadow":
		return "Shadow (test only)"
	default:
		return label(value)
	}
}

func mode(value string) string {
	switch value {
	case "on":
		return "Live"
	case "off":
		return "Off"
	case "shadow":
		return "Shadow (test only)"
	default:
		return "Unknown"
	}
}

func badPagination(w http.ResponseWriter, r *http.Request) {
	showError(w, r, http.StatusBadRequest, "History link is invalid",
		"Return to the status overview to find the latest records.")
}

func showError(w http.ResponseWriter, r *http.Request, code int, title, detail string) {
	data := errorPage{
		Header: pageHeader{Title: title + " · Argus", LinkBase: "/"},
		Title:  title,
		Detail: detail,
	}
	render(w, r, code, "error", data)
}

func render(w http.ResponseWriter, r *http.Request, code int, name string, data any) {
	var body bytes.Buffer
	if err := page.ExecuteTemplate(&body, name, data); err != nil {
		http.Error(w, "response_encoding_error", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	policy := "default-src 'none'; style-src 'unsafe-inline'; base-uri 'none'; frame-ancestors 'none'"
	if view, isOverview := data.(*overview); isOverview && view.LiveSummary {
		policy += "; script-src 'sha256-" + liveScriptHash + "'; connect-src 'self'"
	}
	w.Header().Set("Content-Security-Policy", policy)
	w.WriteHeader(code)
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

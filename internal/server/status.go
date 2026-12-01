package server

import (
	"net/http"
	"strings"
	"time"

	"github.com/zekihan/argus/internal/status"
)

func history(r *http.Request, source *status.Source, now time.Time) (int, any) {
	path, _ := strings.CutPrefix(r.URL.EscapedPath(), "/v1/history/")
	key, ok := status.ParseItemPath(path)
	if !ok {
		return http.StatusNotFound, map[string]string{reasonKey: "unknown item"}
	}
	page, err := status.ParsePage(r.URL.Query())
	if err != nil {
		return http.StatusBadRequest, map[string]string{reasonKey: "invalid_pagination"}
	}
	payload, found, err := source.History(r.Context(), key, now, page)
	if err != nil {
		return http.StatusServiceUnavailable, map[string]string{reasonKey: "history_unavailable"}
	}
	if !found {
		return http.StatusNotFound, map[string]string{reasonKey: "unknown item"}
	}
	return http.StatusOK, payload
}

func incidents(r *http.Request, source *status.Source, now time.Time) (int, any) {
	page, err := status.ParsePage(r.URL.Query())
	if err != nil {
		return http.StatusBadRequest, map[string]string{reasonKey: "invalid_pagination"}
	}
	payload, err := source.Incidents(r.Context(), now, page)
	if err != nil {
		payload.HistoryAvailable = false
		payload.Recent = payload.Recent[:0]
		payload.NextBefore = ""
	}
	return http.StatusOK, payload
}

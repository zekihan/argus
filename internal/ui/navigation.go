package ui

import (
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"net/url"
	"strconv"
	"strings"

	"github.com/zekihan/argus/internal/status"
	"github.com/zekihan/argus/internal/store"
)

const (
	searchParam  = "q"
	verdictParam = "verdict"
	refreshParam = "refresh"
	refreshOn    = "on"
	reloadParam  = "reload"
	focusParam   = "focus"
	limitParam   = "limit"
	beforeParam  = "before"
	fromParam    = "from"
	monitored    = "monitored"
	openAlerts   = "incidents"
	noticeLog    = "notifications"
	suppressions = "suppressions"
)

type overviewLocation struct {
	Base, Section, Focus string
}

func (loc overviewLocation) URL() string {
	if loc.Focus != "" {
		separator := "?"
		if strings.Contains(loc.Base, "?") {
			separator = "&"
		}
		return loc.Base + separator + focusParam + "=" + loc.Focus + "#" + loc.Focus
	}
	return loc.Base + "#" + loc.Section
}

func (loc overviewLocation) Label() string {
	switch loc.Section {
	case noticeLog:
		return "Back to notifications"
	case openAlerts:
		return "Back to open incidents"
	case suppressions:
		return "Back to suppressions"
	default:
		return "Back to monitored items"
	}
}

func overviewQuery(query url.Values) url.Values {
	view := make(url.Values)
	if search := strings.TrimSpace(query.Get(searchParam)); search != "" {
		view.Set(searchParam, search)
	}
	switch filter := query.Get(verdictParam); filter {
	case healthyState, pendingState, unhealthyState:
		view.Set(verdictParam, filter)
	}
	if query.Get(refreshParam) == refreshOn {
		view.Set(refreshParam, refreshOn)
	}
	if pagination, err := status.ParsePage(query); err == nil {
		if query.Has(limitParam) {
			view.Set(limitParam, strconv.Itoa(pagination.Limit()))
		}
		if before := query.Get(beforeParam); before != "" {
			view.Set(beforeParam, before)
		}
	}
	return view
}

func returnLocation(query url.Values, section string) overviewLocation {
	local := overviewLocation{Base: "/", Section: section}
	u, err := url.Parse(query.Get(fromParam))
	if err != nil || u.Path != "/" || u.Host != "" || u.Scheme != "" {
		return local
	}
	if selected := sectionForFocus(u.Fragment); selected != "" {
		view := overviewQuery(u.Query())
		local = overviewLocation{
			Base:    pageURL("/", view),
			Section: selected,
		}
		if selected != u.Fragment {
			local.Focus = u.Fragment
		}
	}
	return local
}

func sectionForFocus(id string) string {
	switch id {
	case monitored, openAlerts, noticeLog, suppressions:
		return id
	default:
		return sectionForRow(id)
	}
}

func focusedURL(base, focus string) string {
	return overviewLocation{Base: base, Focus: focus}.URL()
}

func rowID(key store.ItemKey, kind string) string {
	digest := sha256.Sum256([]byte(key.Collection + "\x00" + key.Item))
	return kind + "-" + hex.EncodeToString(digest[:8])
}

func sectionForRow(id string) string {
	kind, digest, _ := strings.Cut(id, "-")
	if len(digest) != 16 {
		return ""
	}
	if _, err := hex.DecodeString(digest); err != nil {
		return ""
	}
	switch kind {
	case "check":
		return monitored
	case "suppressed":
		return suppressions
	default:
		return ""
	}
}

func pageURL(path string, query url.Values) string {
	if len(query) == 0 {
		return path
	}
	return path + "?" + query.Encode()
}

func pageLinks(path string, query url.Values, before, anchor string) (string, string) {
	var latest, older string
	paging := maps.Clone(query)
	if paging.Get(beforeParam) != "" {
		paging.Del(beforeParam)
		latest = pageURL(path, paging) + anchor
	}
	if before != "" {
		paging.Set(beforeParam, before)
		older = pageURL(path, paging) + anchor
	}
	return latest, older
}

func itemName(key store.ItemKey) string {
	if key.Item == "" {
		return key.Collection
	}
	return key.Collection + "/" + key.Item
}

func itemURL(key store.ItemKey, base, section, focus string) string {
	path := status.ItemPath(key)
	if path == "" {
		return ""
	}
	query := make(url.Values)
	if base != "/" || section != monitored || focus != "" {
		query.Set(fromParam, overviewLocation{Base: base, Section: section, Focus: focus}.URL())
	}
	return pageURL("/items/"+path, query)
}

func incidentURL(id int64, base, section, focus string) string {
	query := url.Values{"incident": {strconv.FormatInt(id, 10)}}
	if base != "/" || section != openAlerts || focus != "" {
		query.Set(fromParam, overviewLocation{Base: base, Section: section, Focus: focus}.URL())
	}
	return pageURL("/", query)
}

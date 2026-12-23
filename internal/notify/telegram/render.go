package telegram

import (
	"fmt"
	"html"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const MaxPartCharacters = 4096

// Line contains plain text and the incidents represented by the entire line.
type Line struct {
	Text        string
	IncidentIDs []int64
}

// Part is ready to persist in the outbox. Text is HTML-escaped literal text.
type Part struct {
	Text        string
	IncidentIDs []int64
}

// Split escapes plain-text lines and packs them in order. Each part lists its
// incident IDs in first-occurrence order.
func Split(lines []Line) []Part {
	var parts []Part
	var text strings.Builder
	var ids []int64
	seen := make(map[int64]struct{})
	size, lineCount := 0, 0
	for _, line := range lines {
		encoded, width := encodeLine(line.Text)
		if lineCount > 0 && size+1+width > MaxPartCharacters {
			parts = append(parts, Part{Text: text.String(), IncidentIDs: ids})
			text.Reset()
			ids = nil
			clear(seen)
			size, lineCount = 0, 0
		}
		if lineCount > 0 {
			text.WriteByte('\n')
			size++
		}
		text.WriteString(encoded)
		size += width
		lineCount++
		for _, id := range line.IncidentIDs {
			if _, exists := seen[id]; !exists {
				seen[id] = struct{}{}
				ids = append(ids, id)
			}
		}
	}
	if lineCount > 0 {
		parts = append(parts, Part{Text: text.String(), IncidentIDs: ids})
	}
	return parts
}

var lineBreaks = strings.NewReplacer("\r\n", " ", "\r", " ", "\n", " ")

func encodeLine(line string) (string, int) {
	line = lineBreaks.Replace(strings.ToValidUTF8(line, "\uFFFD"))
	encoded := html.EscapeString(line)
	if width := utf8.RuneCountInString(encoded); width <= MaxPartCharacters {
		return encoded, width
	}

	width := 0
	for index, character := range line {
		nextWidth := 1
		switch character {
		case '&', '<', '>', '\'', '"':
			nextWidth = len(html.EscapeString(string(character)))
		}
		if width+nextWidth+1 > MaxPartCharacters {
			return html.EscapeString(line[:index]) + "…", width + 1
		}
		width += nextWidth
	}
	return encoded, width
}

// Batch contains the ordered incidents and the time at which they are rendered.
type Batch struct {
	Cluster   string
	StatusURL string
	At        time.Time
	Firing    []FiringIncident
	Resolved  []ResolvedIncident
	Collapsed []CollapsedIncident
	// Runbooks holds the next-step link of each firing collection.
	Runbooks []string
}

type FiringIncident struct {
	ID                   int64
	Subject              string
	Since                time.Time
	Failures             []Failure
	DependentsSuppressed int
}

// Failure uses the check's dimension and reason code, with optional failing item names.
type Failure struct {
	Dimension string
	Reason    string
	Items     []string
}

type ResolvedIncident struct {
	ID      int64
	Subject string
	Elapsed time.Duration
	Since   time.Time
}

type CollapsedIncident struct {
	ID      int64
	Subject string
	From    time.Time
	To      time.Time
}

// Render formats a batch as Telegram outbox parts.
func Render(batch Batch) []Part { return Split(batch.Lines()) }

// Lines returns the unescaped lines and the incident ids they represent.
func (batch Batch) Lines() []Line {
	var header []string
	if count := len(batch.Firing); count > 0 {
		header = append(header, "FIRING "+strconv.Itoa(count))
	}
	if count := len(batch.Resolved) + len(batch.Collapsed); count > 0 {
		header = append(header, "RESOLVED "+strconv.Itoa(count))
	}
	if batch.Cluster != "" {
		header = append(header, batch.Cluster)
	}

	var lines []Line
	if len(header) > 0 {
		lines = append(lines, Line{Text: strings.Join(header, " · ")})
	}
	for index, incident := range batch.Firing {
		lines = append(lines, Line{
			Text:        renderFiring(incident, batch.At, index == 0),
			IncidentIDs: []int64{incident.ID},
		})
	}
	for _, incident := range batch.Resolved {
		text := "resolved: " + incident.Subject + " after " + compact(incident.Elapsed)
		if !incident.Since.IsZero() {
			text += ", since " + clock(incident.Since) + " UTC"
		}
		lines = append(lines, Line{Text: text, IncidentIDs: []int64{incident.ID}})
	}
	for _, incident := range batch.Collapsed {
		lines = append(lines, Line{
			Text: fmt.Sprintf("%s: down %s–%s (%s)", incident.Subject,
				clock(incident.From), clock(incident.To), compact(incident.To.Sub(incident.From))),
			IncidentIDs: []int64{incident.ID},
		})
	}
	for _, url := range batch.Runbooks {
		lines = append(lines, Line{Text: "Next step: " + url})
	}
	if batch.StatusURL != "" {
		lines = append(lines, Line{Text: batch.StatusURL})
	}
	return lines
}

func renderFiring(incident FiringIncident, now time.Time, showUTC bool) string {
	text := incident.Subject
	if details := formatFailures(incident.Failures); details != "" {
		text += ": " + details
	}
	text += ", since " + clock(incident.Since)
	if showUTC {
		text += " UTC"
	}
	text += " (" + compact(now.Sub(incident.Since)) + ")"
	if incident.DependentsSuppressed > 0 {
		text += fmt.Sprintf(", %d dependents suppressed", incident.DependentsSuppressed)
	}
	return text
}

// formatFailures limits each collection to the first ten distinct item names
// across its failure dimensions.
func formatFailures(failures []Failure) string {
	const maxItems = 10
	itemsSeen := make(map[string]bool)
	var details []string
	for _, failure := range failures {
		fields := []string{failure.Dimension}
		if failure.Reason != "" {
			fields = append(fields, failure.Reason)
		}
		var items []string
		for _, name := range failure.Items {
			visible, seen := itemsSeen[name]
			if !seen {
				visible = len(itemsSeen) < maxItems
				itemsSeen[name] = visible
			}
			if visible {
				items = append(items, name)
			}
		}
		if len(items) > 0 {
			fields = append(fields, strings.Join(items, ", "))
		}
		details = append(details, strings.Join(fields, ": "))
	}
	if excess := len(itemsSeen) - maxItems; excess > 0 {
		details = append(details, fmt.Sprintf("+%d more", excess))
	}
	return strings.Join(details, " · ")
}

func clock(at time.Time) string {
	return at.UTC().Format("15:04")
}

func compact(elapsed time.Duration) string {
	if elapsed < time.Minute {
		return strconv.FormatInt(int64(max(elapsed, 0)/time.Second), 10) + "s"
	}
	var parts []string
	for _, unit := range []struct {
		duration time.Duration
		suffix   string
	}{
		{24 * time.Hour, "d"},
		{time.Hour, "h"},
		{time.Minute, "m"},
	} {
		if count := elapsed / unit.duration; count > 0 {
			parts = append(parts, strconv.FormatInt(int64(count), 10)+unit.suffix)
			elapsed %= unit.duration
		}
	}
	return strings.Join(parts, "")
}

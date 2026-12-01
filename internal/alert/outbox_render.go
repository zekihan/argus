package alert

import (
	"fmt"
	"html"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/zekihan/argus/internal/notify/telegram"
)

func (p *queuedPart) rebuildLines(effects map[int64]effect) []telegram.Line {
	if p.Kind == kindOverflow {
		if len(effects) == 0 {
			return nil
		}
		return []telegram.Line{
			{
				Text: fmt.Sprintf(
					"Argus: undelivered notifications covering %d incidents",
					len(effects),
				),
				IncidentIDs: slices.Sorted(maps.Keys(effects)),
			},
		}
	}

	// Match the escaped line the sender actually stored, including truncation.
	byText := make(map[string][]int64, len(p.Effects))
	for _, f := range p.Effects {
		encoded := telegram.Split([]telegram.Line{{Text: f.Line}})[0].Text
		byText[encoded] = append(byText[encoded], f.ID)
	}

	original := strings.Split(p.Text, "\n")
	lines := make([]telegram.Line, 0, len(original))
	var unknown int
	for _, text := range original {
		ids := byText[text]
		if len(ids) != 0 {
			id := ids[0]
			byText[text] = ids[1:]
			if f, keep := effects[id]; keep {
				lines = append(lines, telegram.Line{Text: f.Line, IncidentIDs: []int64{id}})
			}
			continue
		}
		plain := html.UnescapeString(text)
		if p.Kind == kindPromotion && strings.HasSuffix(plain, ": unknown") {
			unknown++
		}
		lines = append(lines, telegram.Line{Text: plain})
	}
	if len(effects)+unknown == 0 || len(lines) == 0 {
		return nil
	}
	if len(lines[0].IncidentIDs) == 0 {
		lines[0].Text = rebuildHeader(lines[0].Text, effects, unknown)
	}
	return lines
}

func rebuildHeader(header string, effects map[int64]effect, unknown int) string {
	const separator = " · "
	failed, recovered := countEffects(effects)
	if strings.HasPrefix(header, promotionPrefix) {
		_, source, _ := strings.Cut(header, separator)
		return promotionTitle(failed, unknown, source)
	}
	if !strings.HasPrefix(header, "FIRING ") && !strings.HasPrefix(header, "RESOLVED ") {
		return header
	}
	fields := strings.SplitN(header, separator, 3)
	for len(fields) > 0 && isCount(fields[0]) {
		fields = fields[1:]
	}
	var counts []string
	if failed > 0 {
		counts = append(counts, "FIRING "+strconv.Itoa(failed))
	}
	if recovered > 0 {
		counts = append(counts, "RESOLVED "+strconv.Itoa(recovered))
	}
	return strings.Join(append(counts, fields...), separator)
}

func isCount(field string) bool {
	kind, value, _ := strings.Cut(field, " ")
	if kind != "FIRING" && kind != "RESOLVED" {
		return false
	}
	_, err := strconv.Atoi(value)
	return err == nil
}

func countEffects(effects map[int64]effect) (int, int) {
	var failed, recovered int
	for _, f := range effects {
		if f.Next.Done || f.Kind == kindDeescalation {
			recovered++
		} else {
			failed++
		}
	}
	return failed, recovered
}

package telegram

import (
	"html"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestSplitExactBoundary(t *testing.T) {
	t.Parallel()
	prefix := strings.Repeat("\u754c", MaxPartCharacters-7)
	lines := []Line{
		{Text: prefix, IncidentIDs: []int64{7, 3, 7}},
		{Text: "&x", IncidentIDs: []int64{8, 3}},
		{Text: "<tag>", IncidentIDs: []int64{3, 9}},
		{Text: `"quote" '`, IncidentIDs: []int64{9, 5}},
	}
	want := []Part{
		{Text: prefix + "\n&amp;x", IncidentIDs: []int64{7, 3, 8}},
		{Text: "&lt;tag&gt;\n&#34;quote&#34; &#39;", IncidentIDs: []int64{3, 9, 5}},
	}
	parts := Split(lines)
	assertParts(t, parts, want)
	if len(parts) != 2 || utf8.RuneCountInString(parts[0].Text) != MaxPartCharacters {
		t.Fatal("exact-size escaped part did not fit")
	}
}

func TestSplitTruncatesLongLines(t *testing.T) {
	t.Parallel()
	prefix := strings.Repeat("🚀", MaxPartCharacters-3)
	lines := []Line{
		{Text: prefix + "&more", IncidentIDs: []int64{1, 2}},
		{Text: "next\r\nline\n  ok\xff", IncidentIDs: []int64{3}},
	}
	parts := Split(lines)
	assertParts(t, parts, []Part{
		{Text: prefix + "…", IncidentIDs: []int64{1, 2}},
		{Text: "next line   ok\uFFFD", IncidentIDs: []int64{3}},
	})
	for _, part := range parts {
		if !utf8.ValidString(part.Text) || utf8.RuneCountInString(part.Text) > MaxPartCharacters {
			t.Errorf("invalid escaped part with %d characters", utf8.RuneCountInString(part.Text))
		}
	}

	full := strings.Repeat("é", MaxPartCharacters-5) + "&"
	exact := Split([]Line{{Text: full}})
	if len(exact) != 1 || html.UnescapeString(exact[0].Text) != full {
		t.Error("exact-size escaped line was truncated")
	}
	if got := Split(nil); got != nil {
		t.Error("an empty line list should produce no parts")
	}
}

func assertParts(t *testing.T, got, want []Part) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("rendered parts did not match expected text and incident ids")
	}
}

func TestRenderBatch(t *testing.T) {
	t.Parallel()
	zone := time.FixedZone("test", 3*60*60)
	at := time.Date(2026, time.December, 1, 15, 9, 0, 0, zone)
	batch := Batch{
		Cluster: "cluster-1", StatusURL: "https://status.noqer.com/",
		At: at,
		Firing: []FiringIncident{
			{
				ID:      5,
				Subject: "ingress/cloudflare",
				Since:   at.Add(-6 * time.Minute),
				Failures: []Failure{
					{Dimension: "status", Reason: "unexpected_status(502)"},
				},
				DependentsSuppressed: 14,
			},
			{
				ID:      6,
				Subject: "pgbackrest",
				Since:   at.Add(-17 * time.Minute),
				Failures: []Failure{
					{
						Dimension: "freshness",
						Items:     []string{"immich/repo2", "paperless-ngx/repo2"},
					},
				},
			},
		},
		Resolved: []ResolvedIncident{{ID: 7, Subject: "hosts", Elapsed: 41 * time.Minute}},
		Runbooks: []string{"https://docs.example/runbook#ingress"},
	}
	want := `FIRING 2 · RESOLVED 1 · cluster-1
ingress/cloudflare: status: unexpected_status(502), since 12:03 UTC (6m), 14 dependents suppressed
pgbackrest: freshness: immich/repo2, paperless-ngx/repo2, since 11:52 (17m)
resolved: hosts after 41m
Next step: https://docs.example/runbook#ingress
https://status.noqer.com/`
	assertParts(t, Render(batch), []Part{{Text: want, IncidentIDs: []int64{5, 6, 7}}})

	batch.Firing = nil
	batch.Resolved = nil
	batch.Runbooks = nil
	batch.StatusURL = ""
	batch.Collapsed = []CollapsedIncident{
		{ID: 8, Subject: "internet", From: at.Add(-6 * time.Minute), To: at.Add(32 * time.Minute)},
	}
	assertParts(t, Render(batch), []Part{{
		Text:        "RESOLVED 1 · cluster-1\ninternet: down 12:03–12:41 (38m)",
		IncidentIDs: []int64{8},
	}})
}

func TestRenderEscapesAllFieldsAndLimitsCollectionItems(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, time.December, 1, 12, 0, 0, 0, time.UTC)
	batch := Batch{
		Cluster: "<cluster>", StatusURL: "https://status.invalid/?a=1&b=2",
		At: at,
		Firing: []FiringIncident{
			{
				ID: 1, Subject: "collection & check", Since: at.Add(-25*time.Hour - 3*time.Minute),
				Failures: []Failure{
					{
						Dimension: "first<check>",
						Reason:    "failed(<arg>)",
						Items: []string{
							"<one>",
							"two",
							"three",
							"four",
							"five",
							"six",
							"seven",
							"eight",
							"nine",
						},
					},
					{
						Dimension: "second & check",
						Items:     []string{"<one>", "ten", "eleven", "twelve"},
					},
				},
			},
		},
		Resolved: []ResolvedIncident{{ID: 2, Subject: "resolved<check>", Elapsed: 5 * time.Second}},
	}
	want := `FIRING 1 · RESOLVED 1 · &lt;cluster&gt;
collection &amp; check: first&lt;check&gt;: failed(&lt;arg&gt;): &lt;one&gt;, two, three, four, five, six, seven, eight, nine · second &amp; check: &lt;one&gt;, ten · +2 more, since 10:57 UTC (1d1h3m)
resolved: resolved&lt;check&gt; after 5s
https://status.invalid/?a=1&amp;b=2`
	assertParts(t, Render(batch), []Part{{Text: want, IncidentIDs: []int64{1, 2}}})
}

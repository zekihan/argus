package store

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRecentIncidentsQueryUsesRetentionIndexWithoutSorting(t *testing.T) {
	db := openTestStore(t, filepath.Join(t.TempDir(), "status.db"), false)
	defer closeTestStore(t, db)

	now := time.Now()
	for _, before := range []*SampleCursor{nil, {EndedAt: now, ID: 1}} {
		query, args := recentIncidentsQuery(now.Add(-time.Hour), before, 50)
		scanDetail := func(rows *sql.Rows) (string, error) {
			var id, parent, unused int
			var detail string
			err := rows.Scan(&id, &parent, &unused, &detail)
			return detail, err
		}
		details, err := readRows(
			t.Context(),
			db.reader,
			scanDetail,
			"EXPLAIN QUERY PLAN "+query,
			args...)
		if err != nil {
			t.Fatal(err)
		}
		plan := strings.Join(details, "\n")
		if strings.Contains(plan, "USE TEMP B-TREE") ||
			!strings.Contains(plan, "SEARCH incidents USING INDEX incidents_retention") {
			t.Errorf("unexpected plan with cursor %v:\n%s", before, plan)
		}
	}
}

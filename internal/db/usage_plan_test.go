package db

import (
	"path/filepath"
	"strings"
	"testing"
)

// TestUsageStatusFilterUsesIndex guards the usage page's status-code filter:
// without idx_usage_status_created the newest-first scan for a rare status
// visits the whole table.
func TestUsageStatusFilterUsesIndex(t *testing.T) {
	if _, err := Open(filepath.Join(t.TempDir(), "usage-plan.db")); err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = Close() })
	if err := Migrate(Get()); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	rows, err := Read().Query(
		`EXPLAIN QUERY PLAN SELECT id FROM usage_logs WHERE status = ? ORDER BY created_at DESC, id DESC LIMIT 50`,
		500,
	)
	if err != nil {
		t.Fatalf("explain: %v", err)
	}
	defer rows.Close()

	var plan []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatalf("scan plan: %v", err)
		}
		plan = append(plan, detail)
	}
	joined := strings.Join(plan, " | ")
	if !strings.Contains(joined, "idx_usage_status_created") {
		t.Fatalf("status filter does not use idx_usage_status_created: %s", joined)
	}
}

package db

import (
	"path/filepath"
	"strings"
	"testing"
)

// TestRedundantUsageIndexDropped checks that the migration removes
// idx_usage_config, that a second Migrate run is harmless, and that the
// per-config aggregate still resolves through the cover index.
func TestRedundantUsageIndexDropped(t *testing.T) {
	if _, err := Open(filepath.Join(t.TempDir(), "usage-idx.db")); err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = Close() })
	if err := Migrate(Get()); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if _, err := Get().Exec(`CREATE INDEX idx_usage_config ON usage_logs(api_config_id)`); err != nil {
		t.Fatalf("recreate legacy index: %v", err)
	}
	if err := Migrate(Get()); err != nil {
		t.Fatalf("migrate over legacy index: %v", err)
	}
	if err := Migrate(Get()); err != nil {
		t.Fatalf("second migrate: %v", err)
	}

	var n int
	if err := Read().QueryRow(
		`SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name='idx_usage_config'`,
	).Scan(&n); err != nil {
		t.Fatalf("inspect indexes: %v", err)
	}
	if n != 0 {
		t.Fatal("idx_usage_config still exists after migration")
	}

	rows, err := Read().Query(
		`EXPLAIN QUERY PLAN SELECT api_config_id, COUNT(*) FROM usage_logs WHERE kind = 'api' AND api_config_id IS NOT NULL GROUP BY api_config_id`,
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
	if !strings.Contains(strings.Join(plan, " | "), "idx_usage_config_cover") {
		t.Fatalf("per-config aggregate no longer uses the cover index: %v", plan)
	}
}

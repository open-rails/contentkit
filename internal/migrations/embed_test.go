package migrations

import (
	"strings"
	"testing"
)

func TestPostgresLineageLoadsCleanly(t *testing.T) {
	steps, err := lineage(Postgres, "contentkit")
	if err != nil {
		t.Fatalf("lineage(Postgres): %v", err)
	}
	if len(steps) < 13 {
		t.Fatalf("got %d migrations, want at least 13", len(steps))
	}
	last := steps[len(steps)-1]
	if last.Name != "0013_comment_delete_audit.up.sql" {
		t.Fatalf("last migration = %q, want 0013_comment_delete_audit.up.sql", last.Name)
	}
	for _, col := range []string{"deleted_by", "deleted_by_author", "restored_by", "restored_at"} {
		if !strings.Contains(last.Content, col) {
			t.Errorf("0013 migration missing column %q", col)
		}
	}
}

package entitlement

import (
	"context"
	"strings"
	"testing"
	"time"

	access "github.com/open-rails/contentkit/access"
	"github.com/open-rails/contentkit/kinds"
)

func TestFilterSQLUsesGateClock(t *testing.T) {
	fixed := time.Date(2026, 12, 8, 15, 30, 0, 0, time.FixedZone("UTC+2", 2*3600))
	g, err := NewGate(GateConfig{
		Tenant: "app_1",
		Kinds:  kinds.Config{Tiers: []string{"supporter"}},
		Now:    func() time.Time { return fixed },
	})
	if err != nil {
		t.Fatal(err)
	}
	f, err := g.Filter(context.Background(), access.Actor{Anonymous: true})
	if err != nil {
		t.Fatal(err)
	}
	sql, args, err := f.SQL("f", access.Hide)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(sql, "now()") {
		t.Fatalf("Filter.SQL must not use SQL now(): %s", sql)
	}
	if count := strings.Count(sql, "@access_now::timestamptz"); count != 2 {
		t.Fatalf("expected 2 @access_now::timestamptz bindings, got %d in %s", count, sql)
	}
	got, ok := args["access_now"].(time.Time)
	if !ok {
		t.Fatalf("access_now arg missing or wrong type: %T", args["access_now"])
	}
	if !got.Equal(fixed) || got.Location() != time.UTC {
		t.Fatalf("access_now = %v (%v), want %v UTC", got, got.Location(), fixed.UTC())
	}
}

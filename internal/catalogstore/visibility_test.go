package catalogstore

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/open-rails/contentkit/access"
	"github.com/open-rails/contentkit/internal/domainpolicy"
	"github.com/open-rails/contentkit/internal/entitlement"
	"github.com/open-rails/contentkit/internal/locationpolicy"
	"github.com/open-rails/contentkit/kinds"
)

func testViewer(actor access.Actor, editors []string, own ownAccess, lang string) *Viewer {
	gate, err := entitlement.NewGate(entitlement.GateConfig{
		Tenant: "00000000-0000-0000-0000-000000000001",
		Kinds: kinds.Config{
			Languages: []string{"en"},
			Kinds:     map[string]kinds.Kind{"gallery": {}},
		},
	})
	if err != nil {
		panic(err)
	}
	f, err := gate.Filter(context.Background(), actor)
	if err != nil {
		panic(err)
	}
	return &Viewer{
		s:              &Store{t: catalogTables("contentkit")},
		actor:          actor,
		language:       lang,
		mode:           access.Lock,
		now:            time.Unix(1700000000, 0).UTC(),
		ownRead:        own,
		filter:         f,
		policies:       domainpolicy.Policies{"gallery": {}},
		locations:      locationpolicy.Block{},
		editorEntities: editors,
	}
}

func TestViewerListedOmitsPrivilegedAndDuplicatesForPublicViewer(t *testing.T) {
	v := testViewer(access.Actor{Anonymous: true}, nil, ownAccess{}, "")
	sql, args := v.Listed("f")
	if strings.Contains(sql, "authored") || strings.Contains(sql, "@cv_editors") {
		t.Fatalf("public viewer Listed must omit privileged branch for partial index matching; got %q", sql)
	}
	if strings.Count(sql, "NOT f.deleted") != 1 {
		t.Fatalf("expected single NOT f.deleted in %q", sql)
	}
	if strings.Contains(sql, "@cv_language = ''") {
		t.Fatalf("expected empty language check to be omitted when language is empty; got %q", sql)
	}
	if !strings.Contains(sql, "f.released") {
		t.Fatalf("expected top-level f.released in %q", sql)
	}
	if _, ok := args["cv_now"]; !ok {
		t.Fatalf("expected cv_now arg to remain populated")
	}
	if _, ok := args["cv_language"]; !ok {
		t.Fatalf("expected cv_language arg to remain populated")
	}
}

func TestViewerListedKeepsPrivilegedForEditorsAndOwnRead(t *testing.T) {
	v := testViewer(access.Actor{ID: "u-1", AccountID: "u-1"}, []string{"ch-1"}, ownAccess{}, "en")
	sql, _ := v.Listed("f")
	if !strings.Contains(sql, "@cv_editors") {
		t.Fatalf("expected editor viewer Listed to retain privileged branch; got %q", sql)
	}
	if strings.Count(sql, "NOT f.deleted") != 1 {
		t.Fatalf("expected deduplicated NOT f.deleted in %q", sql)
	}
	if !strings.Contains(sql, "@cv_language = ANY(f.languages)") || strings.Contains(sql, "@cv_language = ''") {
		t.Fatalf("expected direct language predicate in %q", sql)
	}

	vOwn := testViewer(access.Actor{ID: "u-2", AccountID: "u-2"}, nil, ownAccess{app: true}, "")
	sqlOwn, _ := vOwn.Listed("f")
	if !strings.Contains(sqlOwn, "authored") {
		t.Fatalf("expected own-read viewer Listed to retain privileged branch; got %q", sqlOwn)
	}
}

func TestViewerStaffSkipsFilterAndSettlesWithoutGate(t *testing.T) {
	v := testViewer(access.Actor{ID: "staff-1", AccountID: "staff-1"}, nil, ownAccess{}, "")
	v.staff = true
	v.filter = nil // staff viewers do not call accessG.Filter
	sql, _ := v.Listed("f")
	if strings.Contains(sql, "access_level") {
		t.Fatalf("staff Listed should not apply entitlement filter; got %q", sql)
	}
	v.s.accessG = nil // Settle must short-circuit before touching accessG for staff
	settled, err := v.Settle(context.Background(), []SettledItem{
		{VersionID: "v-1", Rule: access.Rule{Level: access.TierLevel, Tiers: []string{"gold"}}},
	})
	if err != nil {
		t.Fatalf("Settle for staff failed: %v", err)
	}
	if len(settled) != 1 || !settled[0].Decision.Allowed || settled[0].Level != access.TierLevel {
		t.Fatalf("unexpected staff settlement: %+v", settled)
	}
}

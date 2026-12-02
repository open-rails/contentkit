package critical_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	ck "github.com/open-rails/contentkit"
	"github.com/open-rails/contentkit/access"
	"github.com/open-rails/contentkit/catalog"
	"github.com/open-rails/contentkit/importer"
)

// A typo search reads a bounded window of candidates per language. It keeps
// the newest the reader may see: hidden documents never fill it, and a filled
// window makes the summary a lower bound.
func TestTypoSearchWindowKeepsNewestVisible(t *testing.T) {
	w := newWorld(t)
	a := w.apps[0]
	startPublicationRuntime(t, a)
	admin := a.engine.Client()
	const hidden = 1000 // the typo window
	// Ids follow creation times: the two open works are the newest.
	start := w.clock.now().Add(-72 * time.Hour)
	record := func(external, title string, rule access.Rule, at time.Time) importer.ContentRecord {
		return importer.ContentRecord{ExternalID: external, Kind: "article", State: catalog.StatePublished, Access: &rule, CreatedAt: &at, PublishedAt: &at,
			Versions: []importer.VersionRecord{{ExternalID: external + "/version", Languages: []string{"en"}, State: catalog.StatePublished, CreatedAt: &at, PublishedAt: &at,
				Text: map[string]catalog.VersionText{"en": {Title: title}}}}}
	}
	locked := access.Rule{Level: access.TierLevel, Tiers: []string{"gold"}}
	batch := importer.Batch{Source: "typo-window"}
	for i := range hidden {
		batch.Contents = append(batch.Contents, record(fmt.Sprintf("locked-%04d", i), fmt.Sprintf("Naruto locked %04d", i), locked, start.Add(time.Duration(i)*time.Second)))
	}
	open := access.Rule{Level: access.Public}
	batch.Contents = append(batch.Contents, record("open-older", "Naruto open older", open, start.Add(24*time.Hour)), record("open-newest", "Naruto open newest", open, start.Add(48*time.Hour)))
	res, err := admin.PostImport(t.Context(), batch)
	must(t, err)
	if len(res.Failed) != 0 || res.Written[importer.SectionContents] != hidden+2 {
		t.Fatalf("import: failed=%+v written=%v", res.Failed, res.Written)
	}
	older, newest := res.IDs[importer.RecordContent]["open-older"], res.IDs[importer.RecordContent]["open-newest"]
	// 1,002 releases take about a minute at CI's pace.
	awaitDuePublicationsWithin(t, a, 4*time.Minute)
	public := a.client("")
	summary := true
	// The search sync has written every released work's document.
	documents := pgx.Identifier{w.schema, "content_search_documents"}.Sanitize()
	waitForWithin(t, 2*time.Minute, func() bool {
		var n int
		must(t, w.pool.QueryRow(t.Context(), `SELECT count(DISTINCT content_id) FROM `+documents+` WHERE tenant_id=$1 AND content_kind='article'`, a.cfg.Scope.AppID.String()).Scan(&n))
		return n >= hidden+2
	})
	t.Run("CK-J07-S69_typo_window_keeps_the_newest_visible_matches", func(t *testing.T) {
		// Locked works are hidden from a signed-out reader in hide mode: they
		// do not take the window from the two it may see.
		found, err := public.GetSearch(t.Context(), ck.GetSearchQuery{Q: "narto", Kind: "article", Sort: "newest", Mode: "hide", Summary: &summary})
		must(t, err)
		if len(found.Contents) != 2 || found.Contents[0].ID != newest || found.Contents[1].ID != older {
			t.Fatalf("hidden documents filled the typo window: %+v", found.Contents)
		}
		if found.Summary == nil || found.Summary.Total != 2 || found.Summary.Truncated {
			t.Fatalf("unfilled window summary: %+v", found.Summary)
		}
		// Staff see all 1,002: the window keeps the newest, and its count is a lower bound.
		all, err := admin.GetSearch(t.Context(), ck.GetSearchQuery{Q: "narto", Kind: "article", Sort: "newest", Summary: &summary, Limit: 2})
		must(t, err)
		if len(all.Contents) != 2 || all.Contents[0].ID != newest || all.Contents[1].ID != older {
			t.Fatalf("the typo window dropped the newest matches: %+v", all.Contents)
		}
		if all.Summary == nil || !all.Summary.Truncated {
			t.Fatalf("a filled window reported an exact total: %+v", all.Summary)
		}
	})
}

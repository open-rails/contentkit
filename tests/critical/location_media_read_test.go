package critical_test

import (
	"bytes"
	"net/http"
	"net/netip"
	"testing"

	"github.com/google/uuid"
	ck "github.com/open-rails/contentkit"
	"github.com/open-rails/contentkit/catalog"
	"github.com/open-rails/contentkit/content"
	"github.com/open-rails/contentkit/media"
)

// A media read's editor flag is a request, not authority: location rules
// still cover a visitor who sends it, while the item's editors keep their view.
func TestLocationRulesCoverEditorMediaReads(t *testing.T) {
	w := newWorld(t)
	a := w.apps[0]
	attachMedia(t, w, a, func(c *ck.Config) {
		c.Media.Kinds[0].Publish = &media.Publish{Pages: "pages/{name}", Renditions: []string{"reader"}}
	})
	admin := a.engine.Client()
	ref := galleryRef(t, admin, "Location-ruled gallery")
	_, err := admin.IngestMedia(t.Context(), http.DefaultClient, ref.Media(), uuid.NewString(), []ck.MediaFile{{Path: "pages/01.png", Type: "image/png", Body: bytes.NewReader(imageBytes(t))}})
	must(t, err)
	awaitMediaReady(t, admin, ref.Media())
	_, err = admin.PostContentPublish(t.Context(), ref.ID, catalog.PublishInput{})
	must(t, err)
	awaitEditionPublication(t, a, admin, ref.ID, ref.Version)
	blocked := a.engine.VisitorClient(netip.MustParseAddr("203.0.113.45"), "")
	uncovered := a.engine.VisitorClient(netip.MustParseAddr("203.0.114.45"), "")
	rule, err := admin.PostModerationLocationRules(t.Context(), content.LocationRuleInput{Locations: []content.LocationEntry{{Network: "203.0.113.0/24"}}, Target: "content", ContentIDs: []string{ref.ID}, Domains: []string{"main"}, Enabled: true})
	must(t, err)
	t.Run("CK-J07-S66_editor_flag_does_not_lift_location_rules", func(t *testing.T) {
		// The media item is the version, read by its id alone.
		for _, editor := range []bool{false, true} {
			_, err := blocked.GetMedia(t.Context(), ref.Kind, ref.Version, ck.GetMediaQuery{Editor: editor})
			requireError(t, err, 404, "not_found")
		}
		read, err := uncovered.GetMedia(t.Context(), ref.Kind, ref.Version, ck.GetMediaQuery{Editor: true})
		must(t, err)
		if len(read.Files) == 0 || read.Inspection {
			t.Fatalf("uncovered visitor lost the published read: %+v", read)
		}
		// Staff keep management of the item from inside the ruled range.
		staffRule, err := admin.PostModerationLocationRules(t.Context(), content.LocationRuleInput{Locations: []content.LocationEntry{{Network: "127.0.0.0/8"}}, Target: "content", ContentIDs: []string{ref.ID}, Domains: []string{"main"}, Enabled: true})
		must(t, err)
		_, err = admin.GetMedia(t.Context(), ref.Kind, ref.Version, ck.GetMediaQuery{})
		requireError(t, err, 404, "not_found")
		managed, err := admin.GetMedia(t.Context(), ref.Kind, ref.Version, ck.GetMediaQuery{Editor: true})
		must(t, err)
		if len(managed.Files) == 0 {
			t.Fatal("staff management lost a location-ruled item")
		}
		must(t, admin.DeleteModerationLocationRule(t.Context(), staffRule.ID))
	})
	must(t, admin.DeleteModerationLocationRule(t.Context(), rule.ID))
}

// The same holds for HLS playlists, which take their grant the same way.
func TestLocationRulesCoverEditorHLSReads(t *testing.T) {
	f := newTinyHLSConfiguredFixture(t, false, nil)
	ref := f.addClip(t, "Location-ruled clip")
	admin := f.app.engine.Client()
	blocked := f.app.engine.VisitorClient(netip.MustParseAddr("203.0.113.45"), "")
	uncovered := f.app.engine.VisitorClient(netip.MustParseAddr("203.0.114.45"), "")
	rule, err := admin.PostModerationLocationRules(t.Context(), content.LocationRuleInput{Locations: []content.LocationEntry{{Network: "203.0.113.0/24"}}, Target: "content", ContentIDs: []string{ref.ID}, Domains: []string{"main"}, Enabled: true})
	must(t, err)
	t.Run("CK-J07-S66_editor_flag_does_not_lift_location_rules_on_HLS", func(t *testing.T) {
		for _, editor := range []bool{false, true} {
			_, err := blocked.GetMediaHls(t.Context(), ref.Kind, ref.Version, f.MasterPath, ck.GetMediaHlsQuery{Editor: editor})
			requireError(t, err, 404, "not_found")
		}
		master, err := uncovered.GetMediaHls(t.Context(), ref.Kind, ref.Version, f.MasterPath, ck.GetMediaHlsQuery{Editor: true})
		must(t, err)
		if master.Status != 200 || len(master.Body) == 0 {
			t.Fatalf("uncovered visitor lost the published playlist: %d", master.Status)
		}
	})
	must(t, admin.DeleteModerationLocationRule(t.Context(), rule.ID))
}

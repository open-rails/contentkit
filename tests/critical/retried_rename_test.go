package critical_test

import (
	"bytes"
	"net/http"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	ck "github.com/open-rails/contentkit"
	"github.com/open-rails/contentkit/catalog"
	"github.com/open-rails/contentkit/media"
)

// A commit's rename moves chapter markers after its manifest write lands.
// When that step fails, the client's retry finds the write already landed
// and still moves the markers.
func TestRetriedRenameMovesChapterMarkers(t *testing.T) {
	w := newWorld(t)
	a := w.apps[0]
	attachMedia(t, w, a, func(c *ck.Config) {
		c.Media.Kinds[0].Publish = &media.Publish{Pages: "pages/{name}", Renditions: []string{"reader"}}
	})
	admin := a.engine.Client()
	ref := galleryRef(t, admin, "Renamed chapter start")
	_, err := admin.IngestMedia(t.Context(), http.DefaultClient, ref.Media(), uuid.NewString(), []ck.MediaFile{
		{Path: "pages/01.png", Type: "image/png", Body: bytes.NewReader(pageImage(t, 96, 64, 1))},
		{Path: "pages/02.png", Type: "image/png", Body: bytes.NewReader(pageImage(t, 96, 64, 2))},
	})
	must(t, err)
	awaitMediaReady(t, admin, ref.Media())
	_, err = admin.PutVersionSegments(t.Context(), ref.Version, catalog.SegmentsInput{Segments: []catalog.SegmentInput{
		{Position: 0, StartPage: "pages/01.png"}, {Position: 1, StartPage: "pages/02.png"}}})
	must(t, err)
	segments := pgx.Identifier{w.schema, "content_segments"}.Sanitize()
	markers := func() []string {
		t.Helper()
		rows, err := w.pool.Query(t.Context(), `SELECT coalesce(start_page,'') FROM `+segments+` WHERE tenant_id=$1 AND version_id=$2 ORDER BY position`, a.cfg.Scope.AppID.String(), ref.Version)
		must(t, err)
		out, err := pgx.CollectRows(rows, pgx.RowTo[string])
		must(t, err)
		return out
	}
	// The first marker move fails once, after the manifest write landed.
	once := pgx.Identifier{w.schema, "critical_marker_move_once"}.Sanitize()
	function := pgx.Identifier{w.schema, "critical_marker_move_fails"}.Sanitize()
	_, err = w.pool.Exec(t.Context(), `CREATE SEQUENCE `+once+`; CREATE FUNCTION `+function+`() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
	IF NEW.start_page IS DISTINCT FROM OLD.start_page AND nextval('`+once+`') = 1 THEN
		RAISE EXCEPTION 'critical: marker move fails once';
	END IF;
	RETURN NEW;
END $$; CREATE TRIGGER critical_marker_move_fails BEFORE UPDATE ON `+segments+` FOR EACH ROW EXECUTE FUNCTION `+function+`()`)
	must(t, err)
	t.Cleanup(func() {
		_, _ = w.pool.Exec(t.Context(), `DROP TRIGGER IF EXISTS critical_marker_move_fails ON `+segments+`; DROP FUNCTION IF EXISTS `+function+`(); DROP SEQUENCE IF EXISTS `+once)
	})
	t.Run("CK-J11-S14_retried_rename_moves_chapter_markers", func(t *testing.T) {
		commit := media.CommitBody{Ref: ref.Media(), OperationID: uuid.NewString(), Ops: []media.Op{{Op: media.OpRename, Path: "pages/02.png", To: "pages/02b.png"}}}
		if _, err := admin.PostMediaUploadCommit(t.Context(), commit); err == nil {
			t.Fatal("the injected marker failure did not fail the commit")
		}
		read, err := admin.GetMedia(t.Context(), ref.Kind, ref.Version, ck.GetMediaQuery{Editor: true})
		must(t, err)
		landed := false
		for _, f := range read.Files {
			landed = landed || f.Path == "pages/02b.png"
		}
		if !landed {
			t.Fatal("the rename's manifest write did not land before the marker step")
		}
		if got := markers(); !slices.Equal(got, []string{"pages/01.png", "pages/02.png"}) {
			t.Fatalf("a failed marker step moved markers: %v", got)
		}
		_, err = admin.PostMediaUploadCommit(t.Context(), commit)
		must(t, err)
		if got := markers(); !slices.Equal(got, []string{"pages/01.png", "pages/02b.png"}) {
			t.Fatalf("the retried rename left its chapter marker on the old path: %v", got)
		}
	})
}

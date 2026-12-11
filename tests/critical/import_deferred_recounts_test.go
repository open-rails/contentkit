package critical_test

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	ck "github.com/open-rails/contentkit"
	"github.com/open-rails/contentkit/catalog"
	"github.com/open-rails/contentkit/importer"
	"github.com/open-rails/contentkit/internal/readingstore"
)

// A bulk import defers its recounts: its chunks leave the counts alone and
// queue each target once, however many batches touch it. Live writes keep
// adding to the stale counts meanwhile. Draining the queue then recounts
// each target once, to counts that hold every imported and live row.
func TestImportDeferredRecounts(t *testing.T) {
	w := newWorld(t, func(cfg *ck.Config) { cfg.Interactions.Limits.Disabled = true })
	a := w.apps[0]
	_, token := w.person(t, 0)
	item := publishedArticle(t, a, "Deferred recounts")
	postComment(t, a.client(token), item.ID, "Live comment before")
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	qs := pgx.Identifier{w.schema}.Sanitize()
	type recount struct{ comments, likes, favorites int }
	counts := func() recount {
		t.Helper()
		var got recount
		must(t, w.pool.QueryRow(ctx, `SELECT comment_count, likes, favorites FROM `+qs+`.content_interaction_counts WHERE content_id=$1 AND content_version_id IS NULL`, item.ID).
			Scan(&got.comments, &got.likes, &got.favorites))
		return got
	}
	before := counts()
	_, err := w.pool.Exec(ctx, fmt.Sprintf(`CREATE TABLE %[1]s.critical_recounts (n bigserial, comments int, likes int, favorites int);
CREATE FUNCTION %[1]s.critical_recount() RETURNS trigger LANGUAGE plpgsql AS $$BEGIN
 INSERT INTO %[1]s.critical_recounts (comments, likes, favorites) VALUES (NEW.comment_count, NEW.likes, NEW.favorites); RETURN NEW; END$$;
CREATE TRIGGER critical_recount BEFORE UPDATE ON %[1]s.content_interaction_counts FOR EACH ROW
 WHEN (NEW.content_id = '%[2]s' AND NEW.content_version_id IS NULL) EXECUTE FUNCTION %[1]s.critical_recount()`, qs, item.ID))
	must(t, err)
	rewrites := func() int {
		t.Helper()
		var n int
		must(t, w.pool.QueryRow(ctx, `SELECT count(*) FROM `+qs+`.critical_recounts`).Scan(&n))
		return n
	}

	on := importer.TargetRef{Content: &importer.Ref{ID: item.ID}}
	parent := &importer.Ref{ExternalID: "parent"}
	comment := func(external, body string, replyTo *importer.Ref) importer.CommentRecord {
		return importer.CommentRecord{ExternalID: external, Target: on, ReplyTo: replyTo, AnonName: "Legacy guest", Body: body}
	}
	like := func(key string, value int16) importer.ReactionRecord {
		return importer.ReactionRecord{Target: on, AnonymousKey: key, Value: value}
	}
	queued := func(r importer.Result) int {
		t.Helper()
		if r.RecountsQueued == nil {
			t.Fatalf("result does not report the queue: %+v", r)
		}
		return *r.RecountsQueued
	}
	// One bad comment fails alone; the rest still only queue.
	first := importer.Batch{Source: "deferred-recounts", DeferRecounts: true,
		Comments: []importer.CommentRecord{comment("parent", "Parent", nil), comment("two", "Two", nil), comment("reply-one", "Reply one", parent),
			comment("blank", "   ", nil), comment("three", "Three", nil), comment("reply-two", "Reply two", parent)},
		Reactions: []importer.ReactionRecord{like("guest-1", 1), like("guest-2", 1), {Target: importer.TargetRef{Comment: parent}, AnonymousKey: "guest-3", Value: 1}},
		Favorites: []importer.FavoriteRecord{{Target: on, UserID: legacyAccount(1)}},
	}
	result, err := a.engine.Client().PostImport(ctx, first)
	must(t, err)
	wantWritten := map[string]int{importer.SectionComments: 5, importer.SectionReactions: 3, importer.SectionFavorites: 1}
	if len(result.Failed) != 1 || result.Failed[0].Index != 3 || !reflect.DeepEqual(result.Written, wantWritten) {
		t.Fatalf("bulk import wrote %v and failed %+v; want %v and the blank comment", result.Written, result.Failed, wantWritten)
	}
	// The article's counts, and the parent's comment counts and replies.
	if n := queued(result); n != 3 {
		t.Fatalf("queued %d targets; want 3", n)
	}
	ids := result.IDs[importer.RecordComment]
	if got := counts(); got != before || rewrites() != 0 {
		t.Fatalf("bulk import rewrote the counts %d times to %+v; want them left at %+v", rewrites(), got, before)
	}
	if got := readComment(t, a, item.ID, ids["parent"]); got.ReplyCount != 0 || got.Likes != 0 {
		t.Fatalf("bulk import recounted the parent: replies %d likes %d", got.ReplyCount, got.Likes)
	}

	// Live writes land on the stale counts while the targets wait.
	live := a.client(token)
	postComment(t, live, item.ID, "Live comment during")
	_, err = live.PostContentLike(ctx, item.ID)
	must(t, err)
	_, err = live.PostContentFavorite(ctx, item.ID)
	must(t, err)

	// A later batch touches the same targets, deleting a comment too: they
	// stay queued once and the counts hold only the live writes.
	second := importer.Batch{Source: first.Source, DeferRecounts: true,
		Comments:  []importer.CommentRecord{comment("four", "Four", nil)},
		Reactions: []importer.ReactionRecord{like("guest-4", 1)},
		Favorites: []importer.FavoriteRecord{{Target: on, UserID: legacyAccount(2)}},
		Deletes:   []importer.DeleteRecord{{Entity: importer.RecordComment, ExternalID: "two"}}}
	result, err = a.engine.Client().PostImport(ctx, second)
	must(t, err)
	if len(result.Failed) != 0 || queued(result) != 3 {
		t.Fatalf("second bulk batch failed %+v or queued %v; want 3 targets", result.Failed, result.RecountsQueued)
	}
	if got, want := counts(), (recount{before.comments + 1, 1, 1}); got != want {
		t.Fatalf("second bulk batch recounted to %+v; want only the live writes %+v", got, want)
	}
	drained := rewrites()

	result, err = a.engine.Client().PostImport(ctx, importer.Batch{Source: first.Source, Recount: 2})
	must(t, err)
	if result.Recounted != 2 || queued(result) != 1 {
		t.Fatalf("recounted %d with %v left; want 2 and 1", result.Recounted, result.RecountsQueued)
	}
	result, err = a.engine.Client().PostImport(ctx, importer.Batch{Source: first.Source, Recount: importer.MaxRecount})
	must(t, err)
	if result.Recounted != 1 || queued(result) != 0 {
		t.Fatalf("recounted %d with %v left; want 1 and 0", result.Recounted, result.RecountsQueued)
	}
	// Imported: four top-level comments, one deleted, three likes, two
	// favorites. Live: one more comment, like and favorite.
	if got, want := counts(), (recount{before.comments + 4, 4, 3}); got != want {
		t.Fatalf("drained counts %+v; want %+v", got, want)
	}
	if n := rewrites() - drained; n != 1 {
		t.Fatalf("draining rewrote the article's counts %d times; want once", n)
	}
	if got := readComment(t, a, item.ID, ids["parent"]); got.ReplyCount != 2 || got.Likes != 1 {
		t.Fatalf("parent reply count %d and likes %d; want 2 and 1", got.ReplyCount, got.Likes)
	}
	if _, err := a.engine.Client().PostImport(ctx, importer.Batch{Source: first.Source, Recount: importer.MaxRecount + 1}); err == nil {
		t.Fatal("a recount above the limit was accepted")
	}
	result, err = a.engine.Client().PostImport(ctx, importer.Batch{Source: first.Source})
	must(t, err)
	if result.RecountsQueued != nil {
		t.Fatalf("an import that neither defers nor recounts reported the queue: %d", *result.RecountsQueued)
	}
}

// A target an import queues again while a recount reads it stays queued:
// that recount counted without the new rows, so a later one recounts it.
func TestDeferredRecountKeepsRequeuedTarget(t *testing.T) {
	w := newWorld(t, func(cfg *ck.Config) { cfg.Interactions.Limits.Disabled = true })
	a := w.apps[0]
	item := publishedArticle(t, a, "Requeued recount")
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	on := importer.TargetRef{Content: &importer.Ref{ID: item.ID}}
	favorite := func(user string) importer.Batch {
		return importer.Batch{Source: "requeued-recount", DeferRecounts: true, Favorites: []importer.FavoriteRecord{{Target: on, UserID: user}}}
	}
	result, err := a.engine.Client().PostImport(ctx, favorite(legacyAccount(1)))
	must(t, err)
	if len(result.Failed) != 0 || result.RecountsQueued == nil || *result.RecountsQueued != 1 {
		t.Fatalf("bulk favorite failed %+v or queued %v", result.Failed, result.RecountsQueued)
	}
	qs := pgx.Identifier{w.schema}.Sanitize()
	favorites := func() int {
		t.Helper()
		var n int
		must(t, w.pool.QueryRow(ctx, `SELECT favorites FROM `+qs+`.content_interaction_counts WHERE content_id=$1 AND content_version_id IS NULL`, item.ID).Scan(&n))
		return n
	}
	mark := func() int64 {
		t.Helper()
		var m int64
		must(t, w.pool.QueryRow(ctx, `SELECT mark FROM `+qs+`.content_import_recounts WHERE content_id=$1`, item.ID).Scan(&m))
		return m
	}
	firstMark := mark()
	gate := w.schema + ":requeued-recount"
	holder, err := w.pool.Acquire(ctx)
	must(t, err)
	defer holder.Release()
	_, err = holder.Exec(ctx, "SELECT pg_advisory_lock(hashtextextended($1,0))", gate)
	must(t, err)
	locked := true
	defer func() {
		if locked {
			cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, _ = holder.Exec(cleanupCtx, "SELECT pg_advisory_unlock(hashtextextended($1,0))", gate)
		}
	}()
	// The recount waits inside its counts update, after its snapshot.
	_, err = w.pool.Exec(ctx, fmt.Sprintf(`CREATE FUNCTION %[1]s.critical_recount_gate() RETURNS trigger LANGUAGE plpgsql AS $$BEGIN PERFORM pg_advisory_xact_lock(hashtextextended(TG_ARGV[0],0)); RETURN NEW; END$$;
CREATE TRIGGER critical_recount_gate BEFORE UPDATE ON %[1]s.content_interaction_counts FOR EACH ROW
 WHEN (NEW.content_id = '%[2]s' AND NEW.content_version_id IS NULL) EXECUTE FUNCTION %[1]s.critical_recount_gate('%[3]s')`, qs, item.ID, gate))
	must(t, err)
	drained := make(chan importer.Result, 1)
	drainErr := make(chan error, 1)
	go func() {
		result, err := a.engine.Client().PostImport(ctx, importer.Batch{Source: "requeued-recount", Recount: 10})
		drained <- result
		drainErr <- err
	}()
	waitForWithin(t, 10*time.Second, func() bool {
		var waiting bool
		must(t, w.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE $1=ANY(pg_blocking_pids(pid)))`, holder.Conn().PgConn().PID()).Scan(&waiting))
		return waiting
	})
	result, err = a.engine.Client().PostImport(ctx, favorite(legacyAccount(2)))
	must(t, err)
	if len(result.Failed) != 0 {
		t.Fatalf("bulk favorite during the recount failed: %+v", result.Failed)
	}
	_, err = holder.Exec(ctx, "SELECT pg_advisory_unlock(hashtextextended($1,0))", gate)
	must(t, err)
	locked = false
	must(t, <-drainErr)
	// The first pass counted one favorite and left the target queued; the
	// same drain then recounted it again and dequeued it.
	result = <-drained
	left := -1
	if result.RecountsQueued != nil {
		left = *result.RecountsQueued
	}
	if result.Recounted != 1 || left != 0 || favorites() != 2 {
		t.Fatalf("drain dequeued %d at %d favorites with %d queued; want 1, 2 favorites and none queued", result.Recounted, favorites(), left)
	}
	// Queued again after the drain, the target takes a mark it never had, so
	// a drain that read an old mark cannot dequeue it.
	result, err = a.engine.Client().PostImport(ctx, favorite(legacyAccount(3)))
	must(t, err)
	if again := mark(); len(result.Failed) != 0 || again <= firstMark {
		t.Fatalf("queued again with mark %d after %d; marks must not repeat", again, firstMark)
	}
}

// A queued target whose recount fails holds back neither the targets queued
// after it nor later drains: it stays queued and each drain reports it.
func TestDeferredRecountSkipsFailingTarget(t *testing.T) {
	w := newWorld(t, func(cfg *ck.Config) { cfg.Interactions.Limits.Disabled = true })
	a := w.apps[0]
	poisoned := publishedArticle(t, a, "Poisoned recount")
	healthy := []catalog.Content{publishedArticle(t, a, "Healthy recount one"), publishedArticle(t, a, "Healthy recount two")}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	qs := pgx.Identifier{w.schema}.Sanitize()
	favorite := func(items ...catalog.Content) {
		t.Helper()
		batch := importer.Batch{Source: "failing-recount", DeferRecounts: true}
		for _, item := range items {
			batch.Favorites = append(batch.Favorites, importer.FavoriteRecord{Target: importer.TargetRef{Content: &importer.Ref{ID: item.ID}}, UserID: legacyAccount(1)})
		}
		result, err := a.engine.Client().PostImport(ctx, batch)
		must(t, err)
		if len(result.Failed) != 0 {
			t.Fatalf("bulk favorites failed: %+v", result.Failed)
		}
	}
	// The poisoned target is queued first, so every drain reaches it first.
	favorite(poisoned)
	favorite(healthy...)
	_, err := w.pool.Exec(ctx, fmt.Sprintf(`CREATE FUNCTION %[1]s.critical_recount_fails() RETURNS trigger LANGUAGE plpgsql AS $$BEGIN RAISE EXCEPTION 'poisoned recount'; END$$;
CREATE TRIGGER critical_recount_fails BEFORE INSERT OR UPDATE ON %[1]s.content_interaction_counts FOR EACH ROW
 WHEN (NEW.content_id = '%[2]s') EXECUTE FUNCTION %[1]s.critical_recount_fails()`, qs, poisoned.ID))
	must(t, err)
	favorites := func(item catalog.Content) int {
		t.Helper()
		var n int
		must(t, w.pool.QueryRow(ctx, `SELECT coalesce(max(favorites), 0) FROM `+qs+`.content_interaction_counts WHERE content_id=$1 AND content_version_id IS NULL`, item.ID).Scan(&n))
		return n
	}
	drain := func(recounted, failed, queued int) {
		t.Helper()
		result, err := a.engine.Client().PostImport(ctx, importer.Batch{Source: "failing-recount", Recount: 10})
		must(t, err)
		if result.RecountsQueued == nil || result.Recounted != recounted || result.RecountsFailed != failed || *result.RecountsQueued != queued {
			t.Fatalf("drain recounted %d, failed %d, left %v; want %d, %d and %d", result.Recounted, result.RecountsFailed, result.RecountsQueued, recounted, failed, queued)
		}
	}
	drain(2, 1, 1)
	for _, item := range healthy {
		if got := favorites(item); got != 1 {
			t.Fatalf("a target queued after the failing one has %d favorites; want 1", got)
		}
	}
	drain(0, 1, 1)
	_, err = w.pool.Exec(ctx, `DROP TRIGGER critical_recount_fails ON `+qs+`.content_interaction_counts`)
	must(t, err)
	drain(1, 0, 0)
	if got := favorites(poisoned); got != 1 {
		t.Fatalf("the repaired target has %d favorites; want 1", got)
	}
}

func TestImportEngagementRemovals(t *testing.T) {
	w := newWorld(t, func(c *ck.Config) { c.Interactions.Limits.Disabled = true })
	a := w.apps[0]
	item := publishedArticle(t, a, "Imported engagement removals")
	on := importer.TargetRef{Content: &importer.Ref{ID: item.ID}}
	version := importer.TargetRef{Version: &importer.Ref{ID: item.Versions[0].ID}}
	imported, _ := w.person(t, 0)
	native, nativeToken := w.person(t, 0)
	adopted, adoptedToken := w.person(t, 0)
	changed, changedToken := w.person(t, 0)
	unknown, _ := w.person(t, 0)
	other, _ := w.person(t, 0)
	admin := a.engine.Client()
	write := func(source string, users []string, removed, deferCounts bool) importer.Result {
		t.Helper()
		batch := importer.Batch{Source: source, DeferRecounts: deferCounts}
		value := int16(1)
		if removed {
			value = 0
		}
		for _, target := range []importer.TargetRef{on, version} {
			for _, user := range users {
				batch.Favorites = append(batch.Favorites, importer.FavoriteRecord{Target: target, UserID: user, Removed: removed})
				batch.Reactions = append(batch.Reactions, importer.ReactionRecord{Target: target, UserID: user, Value: value})
			}
		}
		result, err := admin.PostImport(t.Context(), batch)
		must(t, err)
		if len(result.Failed) != 0 {
			t.Fatalf("engagement import: %+v", result)
		}
		return result
	}
	write("legacy-a", []string{imported.ID, adopted.ID, changed.ID, unknown.ID}, false, false)
	write("legacy-b", []string{other.ID}, false, false)
	for _, token := range []string{nativeToken, adoptedToken} {
		client := a.client(token)
		_, err := client.PostContentFavorite(t.Context(), item.ID)
		must(t, err)
		_, err = client.PostContentLike(t.Context(), item.ID)
		must(t, err)
		_, err = client.PostVersionFavorite(t.Context(), item.Versions[0].ID)
		must(t, err)
		_, err = client.PostVersionLike(t.Context(), item.Versions[0].ID)
		must(t, err)
	}
	// A value-changing native write also takes over an imported row.
	client := a.client(changedToken)
	_, err := client.DeleteContentFavorite(t.Context(), item.ID)
	must(t, err)
	_, err = client.PostContentDislike(t.Context(), item.ID)
	must(t, err)
	_, err = client.PostContentFavorite(t.Context(), item.ID)
	must(t, err)
	_, err = client.PostContentLike(t.Context(), item.ID)
	must(t, err)
	_, err = client.DeleteVersionFavorite(t.Context(), item.Versions[0].ID)
	must(t, err)
	_, err = client.PostVersionDislike(t.Context(), item.Versions[0].ID)
	must(t, err)
	_, err = client.PostVersionFavorite(t.Context(), item.Versions[0].ID)
	must(t, err)
	_, err = client.PostVersionLike(t.Context(), item.Versions[0].ID)
	must(t, err)
	// Simulate imported rows written before provenance existed.
	for _, table := range []string{"content_favorites", "content_reactions"} {
		_, err := w.pool.Exec(t.Context(), `UPDATE `+w.schema+`.`+table+` SET import_source=NULL WHERE `+appColumn(table)+`=$1 AND user_id=$2`, a.cfg.Scope.AppID.String(), unknown.ID)
		must(t, err)
	}
	users := []string{imported.ID, native.ID, adopted.ID, changed.ID, unknown.ID, other.ID}
	// Non-clear imports cannot claim unknown rows.
	write("legacy-a", []string{unknown.ID}, false, false)
	for _, table := range []string{"content_favorites", "content_reactions"} {
		for _, id := range []string{"", item.Versions[0].ID} {
			for _, user := range users {
				var source *string
				must(t, w.pool.QueryRow(t.Context(), `SELECT import_source FROM `+w.schema+`.`+table+` WHERE `+appColumn(table)+`=$1 AND user_id=$2 AND content_id=$3 AND content_version_id::text IS NOT DISTINCT FROM NULLIF($4,'')`, a.cfg.Scope.AppID.String(), user, item.ID, id).Scan(&source))
				want := ""
				switch user {
				case unknown.ID:
					if source != nil {
						t.Fatalf("%s unknown row claimed by non-clear import: %q", table, *source)
					}
					continue
				case imported.ID:
					want = "legacy-a"
				case other.ID:
					want = "legacy-b"
				}
				if source == nil || *source != want {
					t.Fatalf("%s user %s: source=%v want=%q", table, user, source, want)
				}
			}
		}
	}
	write("legacy-c", []string{imported.ID, native.ID, adopted.ID, changed.ID, other.ID}, true, false)
	checkCounts := func(want int) {
		t.Helper()
		for _, id := range []string{"", item.Versions[0].ID} {
			var favorites, likes int
			must(t, w.pool.QueryRow(t.Context(), `SELECT favorites,likes FROM `+w.schema+`.content_interaction_counts WHERE tenant_id=$1 AND content_id=$2 AND content_version_id IS NOT DISTINCT FROM NULLIF($3,'')`, a.cfg.Scope.AppID.String(), item.ID, id).Scan(&favorites, &likes))
			if favorites != want || likes != want {
				t.Fatalf("counts for %q: favorites=%d likes=%d want=%d", id, favorites, likes, want)
			}
		}
	}
	checkCounts(6)
	write("legacy-a", users, true, true)
	checkCounts(6) // queued, not prematurely decremented
	result, err := admin.PostImport(t.Context(), importer.Batch{Source: "legacy-a", Recount: importer.MaxRecount})
	must(t, err)
	if len(result.Failed) != 0 {
		t.Fatalf("drain: %+v", result)
	}
	checkCounts(4)
	for _, table := range []string{"content_favorites", "content_reactions"} {
		for _, id := range []string{"", item.Versions[0].ID} {
			for _, user := range users {
				var value int16
				var source string
				must(t, w.pool.QueryRow(t.Context(), `SELECT value, import_source FROM `+w.schema+`.`+table+` WHERE `+appColumn(table)+`=$1 AND user_id=$2 AND content_id=$3 AND content_version_id::text IS NOT DISTINCT FROM NULLIF($4,'')`, a.cfg.Scope.AppID.String(), user, item.ID, id).Scan(&value, &source))
				want, wantSource := int16(1), ""
				switch user {
				case imported.ID, unknown.ID:
					want, wantSource = 0, "legacy-a"
				case other.ID:
					wantSource = "legacy-b"
				}
				if value != want || source != wantSource {
					t.Fatalf("%s version %q user %s: value=%d source=%q want value=%d source=%q", table, id, user, value, source, want, wantSource)
				}
			}
		}
	}
	for _, table := range []string{"content_favorites", "content_reactions"} {
		var before, after time.Time
		must(t, w.pool.QueryRow(t.Context(), `SELECT max(updated_at) FROM `+w.schema+`.`+table+` WHERE `+appColumn(table)+`=$1`, a.cfg.Scope.AppID.String()).Scan(&before))
		write("legacy-a", users, true, false)
		must(t, w.pool.QueryRow(t.Context(), `SELECT max(updated_at) FROM `+w.schema+`.`+table+` WHERE `+appColumn(table)+`=$1`, a.cfg.Scope.AppID.String()).Scan(&after))
		if !before.Equal(after) {
			t.Fatalf("%s tombstone replay rewrote rows: %s -> %s", table, before, after)
		}
	}
	checkCounts(4)
	// A later source addition restores the two cleared rows now owned by that source.
	write("legacy-a", users, false, false)
	checkCounts(6)
}

func TestImportLegacyReadingRemoval(t *testing.T) {
	x := newAnalyticsWorld(t)
	item := x.article(t, "Legacy reading removal", 10)
	at := x.clock.now().Add(-time.Minute)
	reader, legacyOnly := uuid.New(), uuid.New()
	row := importer.LegacyReadingRecord{Target: importer.TargetRef{Version: &importer.Ref{ID: item.Versions[0].ID}}, LastReadAt: at.Add(time.Second), Progress: 8, ProgressMax: 10, Completed: true}
	write := func(row importer.LegacyReadingRecord) {
		t.Helper()
		batch := importer.Batch{Source: "legacy-reading"}
		for _, user := range []uuid.UUID{reader, legacyOnly} {
			row.UserID = user.String()
			batch.LegacyReading = append(batch.LegacyReading, row)
		}
		result, err := x.a.engine.Client().PostImport(t.Context(), batch)
		must(t, err)
		if len(result.Failed) != 0 || result.Written[importer.SectionLegacyReading] != 2 {
			t.Fatalf("legacy import: %+v", result)
		}
	}
	write(row)
	if got, ok := x.state(t, reader, item.ID); !ok || got.furthest != 8 || got.outcome != readingstore.OutcomeComplete || got.position == nil || *got.position != 8 {
		t.Fatalf("legacy positive control: %+v", got)
	}
	tombstone := row
	tombstone.Removed, tombstone.LastReadAt = true, at.Add(2*time.Second)
	tombstone.Progress, tombstone.ProgressMax, tombstone.Completed = 0, 0, false
	for range 2 {
		write(tombstone)
	}
	for _, who := range []uuid.UUID{reader, legacyOnly} {
		if got, ok := x.state(t, who, item.ID); ok {
			t.Fatalf("removed legacy reading remains: %+v", got)
		}
	}
	row.LastReadAt = at.Add(3 * time.Second)
	write(row)
	if got, ok := x.state(t, legacyOnly, item.ID); !ok || got.furthest != 8 {
		t.Fatalf("new legacy fact did not restore progress: %+v", got)
	}
}

// Legacy reading imports hold only their own connection: more of them at once
// than the pool has connections all finish.
func TestImportLegacyReadingSmallPool(t *testing.T) {
	dsn := os.Getenv("CONTENTKIT_CRITICAL_PG")
	if parsed, err := url.Parse(dsn); err == nil && (parsed.Scheme == "postgres" || parsed.Scheme == "postgresql") {
		query := parsed.Query()
		query.Set("pool_max_conns", "8")
		parsed.RawQuery = query.Encode()
		dsn = parsed.String()
	} else if dsn != "" {
		dsn += " pool_max_conns=8"
	}
	t.Setenv("CONTENTKIT_CRITICAL_PG", dsn)
	x := newAnalyticsWorld(t)
	item := x.article(t, "Legacy reading pool", 10)
	at := x.clock.now().Add(-time.Minute)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	const imports = 30
	errs := make(chan error, imports)
	for range imports {
		go func() {
			row := importer.LegacyReadingRecord{Target: importer.TargetRef{Version: &importer.Ref{ID: item.Versions[0].ID}}, UserID: uuid.NewString(),
				LastReadAt: at, Progress: 4, ProgressMax: 10}
			result, err := x.a.engine.Client().PostImport(ctx, importer.Batch{Source: "legacy-reading-pool", LegacyReading: []importer.LegacyReadingRecord{row}})
			if err == nil && (len(result.Failed) != 0 || result.Written[importer.SectionLegacyReading] != 1) {
				err = fmt.Errorf("legacy reading import: %+v", result)
			}
			errs <- err
		}()
	}
	for range imports {
		must(t, <-errs)
	}
}

// legacyAccount is a host's imported account id: favorites name UUID accounts.
func legacyAccount(n int) string { return fmt.Sprintf("00000000-0000-4000-8000-%012d", n) }

// appColumn is a table's app key: favorites' app_id, else tenant_id.
func appColumn(table string) string {
	if table == "content_favorites" {
		return "app_id"
	}
	return "tenant_id"
}

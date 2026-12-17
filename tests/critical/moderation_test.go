package critical_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	contentstore "github.com/open-rails/contentkit/internal/contentstore"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/open-rails/authkit/authtest"
	"github.com/open-rails/authkit/iam"
	ck "github.com/open-rails/contentkit"
	ckauth "github.com/open-rails/contentkit/adapters/authkit"
	"github.com/open-rails/contentkit/catalog"
	"github.com/open-rails/contentkit/content"
	"github.com/open-rails/contentkit/importer"
)

func TestImportedCommentOwnershipRace(t *testing.T) {
	w := newWorld(t, func(cfg *ck.Config) { cfg.Interactions.Limits.Disabled = true })
	a := w.apps[0]
	for _, name := range []string{"edit", "delete", "edit_reference", "delete_reference"} {
		t.Run(name, func(t *testing.T) {
			action := strings.TrimSuffix(name, "_reference")
			movedReference := strings.HasSuffix(name, "_reference")
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			former, formerToken := w.person(t, 0)
			current, currentToken := w.person(t, 0)
			item := publishedArticle(t, a, "Imported comment ownership "+name)
			destination := item
			if movedReference {
				current, currentToken = former, formerToken
				destination = publishedArticle(t, a, "Imported destination "+name)
			}
			record := importer.CommentRecord{ExternalID: "comment", Target: importer.TargetRef{Content: &importer.Ref{ID: item.ID}}, UserID: former.ID, Body: "Original imported comment"}
			batch := importer.Batch{Source: "comment-ownership-" + name, Comments: []importer.CommentRecord{record}}
			initial, err := a.engine.Client().PostImport(ctx, batch)
			must(t, err)
			if len(initial.Failed) != 0 || initial.Written[importer.SectionComments] != 1 {
				t.Fatalf("ownership fixture failed: %+v", initial)
			}
			commentID := initial.IDs[importer.RecordComment][record.ExternalID]
			holder, err := w.pool.Acquire(ctx)
			must(t, err)
			defer holder.Release()
			gate := w.schema + ":import-owner:" + name
			_, err = holder.Exec(ctx, "SELECT pg_advisory_lock(hashtextextended($1,0))", gate)
			must(t, err)
			qs := pgx.Identifier{w.schema}.Sanitize()
			defer func() {
				cancel()
				cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cleanupCancel()
				_, _ = holder.Exec(cleanupCtx, "SELECT pg_advisory_unlock(hashtextextended($1,0))", gate)
				_, err := holder.Exec(cleanupCtx, `DROP TRIGGER IF EXISTS critical_import_owner ON `+qs+`.content_comments; DROP FUNCTION IF EXISTS `+qs+`.critical_import_owner()`)
				must(t, err)
			}()
			_, err = w.pool.Exec(ctx, fmt.Sprintf(`CREATE FUNCTION %s.critical_import_owner() RETURNS trigger LANGUAGE plpgsql AS $$BEGIN IF NEW.id::text=TG_ARGV[0] AND NEW.user_id=TG_ARGV[1] THEN PERFORM pg_advisory_xact_lock(hashtextextended(TG_ARGV[2],0)); END IF; RETURN NEW; END$$;
CREATE TRIGGER critical_import_owner BEFORE UPDATE OF user_id ON %s.content_comments FOR EACH ROW EXECUTE FUNCTION %s.critical_import_owner('%s','%s','%s')`, qs, qs, qs, commentID, current.ID, gate))
			must(t, err)
			blockedBy := func(pid uint32) uint32 {
				t.Helper()
				var waiter uint32
				waitForWithin(t, 10*time.Second, func() bool {
					must(t, w.pool.QueryRow(ctx, `SELECT coalesce(min(pid),0) FROM pg_stat_activity WHERE $1=ANY(pg_blocking_pids(pid))`, pid).Scan(&waiter))
					return waiter != 0
				})
				return waiter
			}
			batch.Comments[0].UserID, batch.Comments[0].Body = current.ID, "Imported replacement"
			batch.Comments[0].Target = importer.TargetRef{Content: &importer.Ref{ID: destination.ID}}
			imported, attempted := make(chan error, 1), make(chan error, 1)
			go func() {
				result, err := a.engine.Client().PostImport(ctx, batch)
				if err == nil && (len(result.Failed) != 0 || result.Written[importer.SectionComments] != 1) {
					err = fmt.Errorf("owner reassignment failed: %+v", result)
				}
				imported <- err
			}()
			importPID := blockedBy(holder.Conn().PgConn().PID())
			go func() {
				var err error
				if action == "edit" {
					_, err = a.client(formerToken).PatchComment(ctx, commentID, content.CommentEdit{Body: "Former author overwrote replacement"})
				} else {
					err = a.client(formerToken).DeleteComment(ctx, commentID)
				}
				attempted <- err
			}()
			waiter := blockedBy(importPID)
			var query string
			must(t, w.pool.QueryRow(ctx, "SELECT query FROM pg_stat_activity WHERE pid=$1", waiter).Scan(&query))
			waitQuery := "ORDER BY id FOR UPDATE"
			if movedReference {
				waitQuery = "pg_advisory_xact_lock"
			}
			if !strings.Contains(query, waitQuery) {
				t.Fatalf("stale action waited outside its mutation guard: %s", query)
			}
			_, err = holder.Exec(ctx, "SELECT pg_advisory_unlock(hashtextextended($1,0))", gate)
			must(t, err)
			must(t, <-imported)
			actionErr := <-attempted
			var refused *ck.Error
			if !errors.As(actionErr, &refused) || (refused.Status != 403 || refused.Code != "forbidden") && (refused.Status != 409 || refused.Code != "conflict") {
				t.Errorf("former owner's %s was not refused after import: %v", action, actionErr)
			}
			var owner, body, contentID string
			var deletedAt *time.Time
			must(t, w.pool.QueryRow(ctx, `SELECT user_id,body,content_id,deleted_at FROM `+qs+`.content_comments WHERE tenant_id=$1 AND id=$2`, a.cfg.Scope.AppID.String(), commentID).Scan(&owner, &body, &contentID, &deletedAt))
			if owner != current.ID || body != batch.Comments[0].Body || contentID != destination.ID || deletedAt != nil {
				t.Errorf("former owner's %s changed imported state: owner=%s body=%q deleted=%v", action, owner, body, deletedAt != nil)
			}
			comments, err := a.client(currentToken).GetContentComments(ctx, destination.ID, ck.GetContentCommentsQuery{})
			must(t, err)
			found := false
			for _, cm := range comments {
				if cm.ID == commentID {
					found = cm.UserID == current.ID && cm.Body == batch.Comments[0].Body && !cm.Deleted
				}
			}
			if !found {
				t.Errorf("imported replacement did not survive former owner's %s: %+v", action, comments)
			}
			if action == "edit" {
				updated, err := a.client(currentToken).PatchComment(ctx, commentID, content.CommentEdit{Body: "Current author's edit"})
				must(t, err)
				if updated.UserID != current.ID || updated.Body != "Current author's edit" {
					t.Fatalf("current owner could not edit the replacement: %+v", updated)
				}
			} else {
				must(t, a.client(currentToken).DeleteComment(ctx, commentID))
			}
		})
	}
}

func TestModeratorErasure(t *testing.T) {
	w := newWorld(t, func(cfg *ck.Config) { cfg.Interactions.Limits.Disabled = true })
	a := w.apps[0]
	admin := a.engine.Client()
	_, writerToken := w.person(t, 0)
	item := publishedArticle(t, a, "Reviewer attribution")
	for _, action := range []string{"approve", "reject", "hold", "release"} {
		for _, erased := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s_erased_%t", action, erased), func(t *testing.T) {
				reviewer, token := w.person(t, 0)
				authtest.GrantRole(t, w.tenant[0], a.group, iam.UserSubject(reviewer.ID), w.commentManager)
				comment := postComment(t, a.client(writerToken), item.ID, "Review "+action+fmt.Sprint(erased))
				var revision int64
				if action != "hold" {
					must(t, a.client(token).PostCommentHold(t.Context(), comment.ID))
					queue, err := admin.GetModerationHeld(t.Context(), ck.GetModerationHeldQuery{Kind: content.KindComment})
					must(t, err)
					for _, row := range queue.Items {
						if row.ID == comment.ID {
							revision = row.Revision
						}
					}
					if revision == 0 {
						t.Fatal("held comment is absent from review queue")
					}
				}
				if erased {
					// Cleanup can finish while a previously authenticated review is
					// running; its source must not restore the account attribution.
					must(t, a.engine.AnonymizeAccount(t.Context(), reviewer.ID))
				}
				var err error
				switch action {
				case "hold":
					err = a.client(token).PostCommentHold(t.Context(), comment.ID)
				case "release":
					err = a.client(token).PostCommentRelease(t.Context(), comment.ID)
				default:
					input := content.ResolveInput{Decision: content.Decision(action), Revision: revision, Reason: "Reviewed"}
					stale := input
					stale.Revision--
					_, err = a.client(token).PostModerationResolve(t.Context(), content.KindComment, comment.ID, stale)
					requireError(t, err, 404, "not_found")
					_, err = a.client(token).PostModerationResolve(t.Context(), content.KindComment, comment.ID, input)
				}
				must(t, err)
				var state string
				var by *string
				var stamped bool
				must(t, w.pool.QueryRow(t.Context(), `SELECT moderation,moderated_by,moderated_at IS NOT NULL FROM `+w.schema+`.content_comments WHERE tenant_id=$1 AND id=$2`, a.cfg.Scope.AppID.String(), comment.ID).Scan(&state, &by, &stamped))
				want := content.ModerationApproved
				if action == "reject" {
					want = content.ModerationRejected
				} else if action == "hold" {
					want = content.ModerationHeld
				}
				if state != want || !stamped || (erased && by != nil) || (!erased && (by == nil || *by != reviewer.ID)) {
					t.Fatalf("wrong review attribution: state=%s reviewer=%v erased=%t stamped=%t", state, by, erased, stamped)
				}
				assertCommentVisibility(t, a.client(""), item.ID, comment.ID, want == content.ModerationApproved)
			})
		}
	}
}

func TestModeratorErasureRaces(t *testing.T) {
	w := newWorld(t, func(cfg *ck.Config) { cfg.Interactions.Limits.Disabled = true })
	a := w.apps[0]
	item := publishedArticle(t, a, "Concurrent review attribution")
	for _, action := range []string{"approve", "reject", "hold", "release"} {
		for _, first := range []string{"review", "purge", "author_purge"} {
			if action == "hold" && first == "author_purge" {
				continue // Hold does not change author attribution or inherit resolve's author guard.
			}
			t.Run(action+"_"+first+"_first", func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
				defer cancel()
				writer, writerToken := w.person(t, 0)
				reviewer, token := w.person(t, 0)
				authtest.GrantRole(t, w.tenant[0], a.group, iam.UserSubject(reviewer.ID), w.commentManager)
				client := a.client(token)
				comment := postComment(t, a.client(writerToken), item.ID, "Concurrent "+action+first)
				var revision int64
				if action != "hold" {
					must(t, client.PostCommentHold(ctx, comment.ID))
					queue, err := client.GetModerationHeld(ctx, ck.GetModerationHeldQuery{Kind: content.KindComment})
					must(t, err)
					for _, row := range queue.Items {
						if row.ID == comment.ID {
							revision = row.Revision
						}
					}
					if revision == 0 {
						t.Fatal("held comment is absent from review queue")
					}
				}
				// Stop the first real write after it holds its subject fences.
				// Observe the second request waiting on that exact connection.
				erasedID := reviewer.ID
				if first == "author_purge" {
					erasedID = writer.ID
				}
				gate := w.schema + ":" + comment.ID
				holder, err := w.pool.Acquire(ctx)
				must(t, err)
				_, err = holder.Exec(ctx, "SELECT pg_advisory_lock(hashtextextended($1,0))", gate)
				must(t, err)
				var cleanup string
				locked := true
				defer holder.Release()
				defer func() {
					cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer cancel()
					if locked {
						_, _ = holder.Exec(cleanupCtx, "SELECT pg_advisory_unlock(hashtextextended($1,0))", gate)
					}
					if cleanup != "" {
						_, err := holder.Exec(cleanupCtx, cleanup)
						must(t, err)
					}
				}()
				table, event := "content_comments", "UPDATE"
				condition := "NEW.id::text=TG_ARGV[0] AND NEW.moderated_by=TG_ARGV[1]"
				if first != "review" {
					table, event = "content_erased_subjects", "INSERT"
					condition = "NEW.actor_id=TG_ARGV[1]"
				}
				qs := pgx.Identifier{w.schema}.Sanitize()
				_, err = w.pool.Exec(ctx, fmt.Sprintf(`CREATE FUNCTION %s.critical_pause_review() RETURNS trigger LANGUAGE plpgsql AS $$BEGIN IF %s THEN PERFORM pg_advisory_xact_lock(hashtextextended(TG_ARGV[2],0)); END IF; RETURN NEW; END$$;
CREATE TRIGGER critical_pause_review BEFORE %s ON %s.%s FOR EACH ROW EXECUTE FUNCTION %s.critical_pause_review('%s','%s','%s')`, qs, condition, event, qs, table, qs, comment.ID, erasedID, gate))
				must(t, err)
				cleanup = `DROP TRIGGER critical_pause_review ON ` + qs + `.` + table + `; DROP FUNCTION ` + qs + `.critical_pause_review()`
				blockedBy := func(pid uint32) uint32 {
					t.Helper()
					var waiter uint32
					waitForWithin(t, 10*time.Second, func() bool {
						must(t, w.pool.QueryRow(ctx, `SELECT coalesce(min(pid),0) FROM pg_stat_activity WHERE $1=ANY(pg_blocking_pids(pid))`, pid).Scan(&waiter))
						return waiter != 0
					})
					return waiter
				}
				reviewed, purged := make(chan error, 1), make(chan error, 1)
				review := func() {
					var err error
					switch action {
					case "hold":
						err = client.PostCommentHold(ctx, comment.ID)
					case "release":
						err = client.PostCommentRelease(ctx, comment.ID)
					default:
						_, err = client.PostModerationResolve(ctx, content.KindComment, comment.ID, content.ResolveInput{Decision: content.Decision(action), Revision: revision, Reason: "Reviewed"})
					}
					reviewed <- err
				}
				purge := func() { purged <- a.engine.AnonymizeAccount(ctx, erasedID) }
				if first == "review" {
					go review()
				} else {
					go purge()
				}
				firstPID := blockedBy(holder.Conn().PgConn().PID())
				if first == "review" {
					go purge()
				} else {
					go review()
				}
				blockedBy(firstPID)
				_, err = holder.Exec(ctx, "SELECT pg_advisory_unlock(hashtextextended($1,0))", gate)
				must(t, err)
				locked = false
				if first == "author_purge" {
					requireError(t, <-reviewed, 403, "forbidden")
				} else {
					must(t, <-reviewed)
				}
				must(t, <-purged)
				var state string
				var by *string
				must(t, w.pool.QueryRow(ctx, `SELECT moderation,moderated_by FROM `+qs+`.content_comments WHERE tenant_id=$1 AND id=$2`, a.cfg.Scope.AppID.String(), comment.ID).Scan(&state, &by))
				want := content.ModerationApproved
				if action == "reject" {
					want = content.ModerationRejected
				} else if action == "hold" {
					want = content.ModerationHeld
				}
				if first == "author_purge" {
					want = content.ModerationHeld
					if by == nil || *by != reviewer.ID {
						t.Fatal("refused review changed existing moderator attribution")
					}
				} else if by != nil {
					t.Fatal("review restored erased reviewer attribution")
				}
				if state != want {
					t.Fatalf("concurrent cleanup lost decision or restored reviewer: state=%s reviewer=%v", state, by)
				}
				assertCommentVisibility(t, a.client(""), item.ID, comment.ID, want == content.ModerationApproved)
				var rollup, visible int
				must(t, w.pool.QueryRow(ctx, `SELECT comment_count FROM `+qs+`.content_interaction_counts WHERE tenant_id=$1 AND content_kind='article' AND content_id=$2 AND content_version_id IS NULL`, a.cfg.Scope.AppID.String(), item.ID).Scan(&rollup))
				must(t, w.pool.QueryRow(ctx, `SELECT count(*) FROM `+qs+`.content_comments WHERE tenant_id=$1 AND content_id=$2 AND moderation='approved' AND deleted_at IS NULL`, a.cfg.Scope.AppID.String(), item.ID).Scan(&visible))
				if rollup != visible {
					t.Fatalf("review count changed during cleanup: rollup=%d visible=%d", rollup, visible)
				}
			})
		}
	}
}

func TestModeratorErasureLockOrder(t *testing.T) {
	w := newWorld(t, func(cfg *ck.Config) { cfg.Interactions.Limits.Disabled = true })
	a := w.apps[0]
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	low, lowToken := w.person(t, 0)
	high, highToken := w.person(t, 0)
	if low.ID > high.ID {
		low, high = high, low
		lowToken, highToken = highToken, lowToken
	}
	for _, id := range []string{low.ID, high.ID} {
		authtest.GrantRole(t, w.tenant[0], a.group, iam.UserSubject(id), w.commentManager)
	}
	item := publishedArticle(t, a, "Reciprocal reviewers")
	lowComment := postComment(t, a.client(lowToken), item.ID, "Low author's comment")
	highComment := postComment(t, a.client(highToken), item.ID, "High author's comment")
	for _, id := range []string{lowComment.ID, highComment.ID} {
		must(t, a.client(lowToken).PostCommentHold(ctx, id))
	}
	queue, err := a.client(lowToken).GetModerationHeld(ctx, ck.GetModerationHeldQuery{Kind: content.KindComment})
	must(t, err)
	revisions := map[string]int64{}
	for _, row := range queue.Items {
		revisions[row.ID] = row.Revision
	}
	holder, err := w.pool.Begin(ctx)
	must(t, err)
	defer holder.Rollback(t.Context())
	_, err = holder.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, w.schema+"\x1ferasure\x1f"+a.cfg.Scope.AppID.String()+"\x1f"+high.ID)
	must(t, err)
	blockedBy := func(pid uint32) uint32 {
		t.Helper()
		var waiter uint32
		waitForWithin(t, 10*time.Second, func() bool {
			must(t, w.pool.QueryRow(ctx, `SELECT coalesce(min(pid),0) FROM pg_stat_activity WHERE $1=ANY(pg_blocking_pids(pid))`, pid).Scan(&waiter))
			return waiter != 0
		})
		return waiter
	}
	results := make(chan error, 2)
	review := func(token, id string) {
		_, err := a.client(token).PostModerationResolve(ctx, content.KindComment, id, content.ResolveInput{Decision: content.DecisionApprove, Revision: revisions[id]})
		results <- err
	}
	// The first request must hold the lower fence while waiting for the
	// higher one. A reciprocal request then waits behind that lower fence.
	go review(lowToken, highComment.ID)
	firstPID := blockedBy(holder.Conn().PgConn().PID())
	go review(highToken, lowComment.ID)
	blockedBy(firstPID)
	must(t, holder.Commit(ctx))
	for range 2 {
		must(t, <-results)
	}
	for _, pair := range []struct{ comment, reviewer string }{{lowComment.ID, high.ID}, {highComment.ID, low.ID}} {
		var by string
		must(t, w.pool.QueryRow(ctx, `SELECT moderated_by FROM `+w.schema+`.content_comments WHERE tenant_id=$1 AND id=$2`, a.cfg.Scope.AppID.String(), pair.comment).Scan(&by))
		if by != pair.reviewer {
			t.Fatalf("review attributed to %s; want %s", by, pair.reviewer)
		}
	}
	self := postComment(t, a.client(lowToken), item.ID, "Self review")
	must(t, a.client(lowToken).PostCommentHold(ctx, self.ID))
	queue, err = a.client(lowToken).GetModerationHeld(ctx, ck.GetModerationHeldQuery{Kind: content.KindComment})
	must(t, err)
	if len(queue.Items) != 1 || queue.Items[0].ID != self.ID {
		t.Fatalf("unexpected self-review queue: %+v", queue)
	}
	// A reviewer never approves their own comment; rejecting it takes the
	// author's and reviewer's one fence once.
	_, err = a.client(lowToken).PostModerationResolve(ctx, content.KindComment, self.ID, content.ResolveInput{Decision: content.DecisionApprove, Revision: queue.Items[0].Revision})
	requireError(t, err, 403, "forbidden")
	_, err = a.client(lowToken).PostModerationResolve(ctx, content.KindComment, self.ID, content.ResolveInput{Decision: content.DecisionReject, Revision: queue.Items[0].Revision})
	must(t, err)
	assertCommentVisibility(t, a.client(""), item.ID, self.ID, false)
}

func authoredArticle(t *testing.T, a *application, author *ck.Client, entity string) catalog.Content {
	t.Helper()
	startPublicationRuntime(t, a)
	in := catalog.ContentInput{Kind: "article", ChannelID: entity, Versions: []catalog.VersionInput{{Languages: []string{"en"}, Text: map[string]catalog.VersionText{"en": {Title: "Moderated thread", Body: "Readable article"}}}}}
	if author == nil {
		author = a.engine.Client()
	}
	item, err := author.PostContents(t.Context(), in)
	must(t, err)
	item, err = author.PostContentPublish(t.Context(), item.ID, catalog.PublishInput{})
	must(t, err)
	awaitEditionPublication(t, a, a.engine.Client(), item.ID, item.Versions[0].ID)
	return item
}

func postComment(t *testing.T, c *ck.Client, id, body string) content.Comment {
	t.Helper()
	comment, err := c.PostContentComments(t.Context(), id, content.CommentInput{Body: body})
	must(t, err)
	if comment.ID == "" || comment.Body != body || comment.Moderation != "" {
		t.Fatalf("unexpected accepted comment: %+v", comment)
	}
	return comment
}

func assertCommentVisibility(t *testing.T, c *ck.Client, id, cid string, visible bool) {
	t.Helper()
	comments, err := c.GetContentComments(t.Context(), id, ck.GetContentCommentsQuery{})
	must(t, err)
	found := false
	for _, comment := range comments {
		if comment.ID == cid {
			found = true
		}
	}
	if found != visible {
		t.Fatalf("comment %s visible=%v; want %v: %+v", cid, found, visible, comments)
	}
}

func ownComment(t *testing.T, c *ck.Client, id, cid string) content.Comment {
	t.Helper()
	comments, err := c.GetContentComments(t.Context(), id, ck.GetContentCommentsQuery{})
	must(t, err)
	for _, comment := range comments {
		if comment.ID == cid {
			return comment
		}
	}
	t.Fatalf("comment %s missing from its author's thread: %+v", cid, comments)
	return content.Comment{}
}

func threadBodies(t *testing.T, c *ck.Client, id string) map[string]string {
	t.Helper()
	comments, err := c.GetContentComments(t.Context(), id, ck.GetContentCommentsQuery{})
	must(t, err)
	out := map[string]string{}
	for _, comment := range comments {
		out[comment.ID] = comment.Body
	}
	return out
}

func TestCommentModerationBoundaries(t *testing.T) {
	w := newWorld(t, func(cfg *ck.Config) { cfg.Interactions.Limits.Disabled = true })
	a, sibling := w.apps[0], w.apps[1]
	setDatabaseTime := useModerationDatabaseClock(t, w, a)
	manager, managerToken := w.person(t, 0)
	authtest.GrantRole(t, w.tenant[0], a.group, iam.UserSubject(manager.ID), w.commentManager)
	authtest.GrantRole(t, w.tenant[0], sibling.group, iam.UserSubject(manager.ID), w.commentManager)
	managerClient := a.client(managerToken)
	t.Run("CK-J20-S01_owner_ban_only_blocks_owned_targets", func(t *testing.T) {
		owner, ownerToken := w.person(t, 0)
		writer, token := w.person(t, 0)
		authtest.GrantRole(t, w.tenant[0], a.group, iam.UserSubject(owner.ID), w.contributor)
		mine, other := authoredArticle(t, a, a.client(ownerToken), ""), publishedArticle(t, a, "Other owner")
		client := a.client(token)
		old := postComment(t, client, mine.ID, "Existing contribution stays")
		ban, err := a.client(ownerToken).PutCommentBan(t.Context(), writer.ID, content.BanInput{Reason: "Owner boundary"})
		must(t, err)
		for _, id := range []string{"no-such-user", strings.ToUpper(writer.ID)} {
			_, err := a.client(ownerToken).PutCommentBan(t.Context(), id, content.BanInput{})
			requireError(t, err, 400, "invalid_request")
		}
		if ban.Scope != contentstore.OwnerScope(owner.ID) || ban.BannedBy != owner.ID {
			t.Fatalf("wrong owner ban: %+v", ban)
		}
		for _, write := range []struct {
			name string
			run  func() error
		}{
			{"new", func() error {
				_, err := client.PostContentComments(t.Context(), mine.ID, content.CommentInput{Body: "blocked"})
				return err
			}},
			{"reply", func() error {
				_, err := client.PostContentComments(t.Context(), mine.ID, content.CommentInput{Body: "blocked", ReplyToID: old.ID})
				return err
			}},
			{"edit", func() error {
				_, err := client.PatchComment(t.Context(), old.ID, content.CommentEdit{Body: "blocked"})
				return err
			}},
		} {
			t.Run(write.name, func(t *testing.T) { requireError(t, write.run(), 403, "comment_banned") })
		}
		assertCommentVisibility(t, a.client(""), mine.ID, old.ID, true)
		standing, err := client.GetContentCanComment(t.Context(), mine.ID, ck.GetContentCanCommentQuery{})
		must(t, err)
		if standing.CanComment || standing.Ban == nil || standing.Ban.Scope != ban.Scope {
			t.Fatalf("ban not reflected by standing: %+v", standing)
		}
		postComment(t, client, other.ID, "Different owner's thread remains open")
		_, err = client.PostContentFavorite(t.Context(), mine.ID)
		must(t, err)
		bans, err := a.client(ownerToken).GetCommentBans(t.Context(), ck.GetCommentBansQuery{})
		must(t, err)
		if len(bans) != 1 || bans[0].UserID != writer.ID {
			t.Fatalf("wrong owner ban list: %+v", bans)
		}
		must(t, a.client(ownerToken).DeleteCommentBan(t.Context(), writer.ID))
		postComment(t, client, mine.ID, "Lift restores commenting")
	})
	t.Run("CK-J03-S03_CK-J20-S02_scoped_moderator_cannot_author_or_cross_entity", func(t *testing.T) {
		_, _, one := ownedChannel(t, w, a, "Moderated channel")
		_, _, two := ownedChannel(t, w, a, "Other channel")
		moderator, moderatorToken := w.person(t, 0)
		group, err := ckauth.ChannelScopeID(*a.cfg.Scope, one.AuthScope)
		must(t, err)
		authtest.GrantRole(t, w.tenant[0], iam.GroupByID(group), iam.UserSubject(moderator.ID), w.channelModerator)
		writer, writerToken := w.person(t, 0)
		client, viewer := a.client(moderatorToken), a.client(writerToken)
		first, second := authoredArticle(t, a, nil, string(one.ID)), authoredArticle(t, a, nil, string(two.ID))
		comment := postComment(t, viewer, first.ID, "Scoped moderation target")
		other := postComment(t, viewer, second.ID, "Unrelated entity comment")
		must(t, client.PostCommentHold(t.Context(), comment.ID))
		assertCommentVisibility(t, a.client(""), first.ID, comment.ID, false)
		assertCommentVisibility(t, viewer, first.ID, comment.ID, true)
		held, err := client.GetChannelHeldComments(t.Context(), string(one.ID), ck.GetChannelHeldCommentsQuery{})
		must(t, err)
		if len(held.Items) != 1 || held.Items[0].ID != comment.ID || held.Items[0].Body != comment.Body {
			t.Fatalf("scoped held queue lost actual comment: %+v", held)
		}
		_, err = client.GetChannelHeldComments(t.Context(), string(two.ID), ck.GetChannelHeldCommentsQuery{})
		requireError(t, err, 403, "forbidden")
		requireError(t, client.PostCommentHold(t.Context(), other.ID), 403, "forbidden")
		assertCommentVisibility(t, a.client(""), second.ID, other.ID, true)
		must(t, client.PostCommentRelease(t.Context(), comment.ID))
		assertCommentVisibility(t, a.client(""), first.ID, comment.ID, true)
		_, err = client.PostContents(t.Context(), catalog.ContentInput{Kind: "article", ChannelID: string(one.ID)})
		requireError(t, err, 403, "forbidden")
		_, err = client.PutChannelCommentBan(t.Context(), string(two.ID), writer.ID, content.BanInput{})
		requireError(t, err, 403, "forbidden")
		ban, err := client.PutChannelCommentBan(t.Context(), string(one.ID), writer.ID, content.BanInput{Reason: "Entity boundary"})
		must(t, err)
		if ban.Scope != contentstore.ChannelScope(string(one.ID)) {
			t.Fatalf("wrong entity ban: %+v", ban)
		}
		standing, err := viewer.GetChannelCanComment(t.Context(), string(one.ID), ck.GetChannelCanCommentQuery{})
		must(t, err)
		if standing.CanComment || standing.Ban == nil {
			t.Fatal("entity standing omitted the active scoped ban")
		}
		_, err = viewer.PostChannelComments(t.Context(), string(one.ID), content.CommentInput{Body: "blocked on entity"})
		requireError(t, err, 403, "comment_banned")
		_, err = viewer.PostContentComments(t.Context(), first.ID, content.CommentInput{Body: "blocked on owned content"})
		requireError(t, err, 403, "comment_banned")
		postComment(t, viewer, second.ID, "Other channel still open")
		bans, err := client.GetChannelCommentBans(t.Context(), string(one.ID), ck.GetChannelCommentBansQuery{})
		must(t, err)
		if len(bans) != 1 || bans[0].UserID != writer.ID {
			t.Fatalf("entity ban list mismatch: %+v", bans)
		}
		must(t, client.DeleteChannelCommentBan(t.Context(), string(one.ID), writer.ID))
		standing, err = viewer.GetChannelCanComment(t.Context(), string(one.ID), ck.GetChannelCanCommentQuery{})
		must(t, err)
		if !standing.CanComment {
			t.Fatal("entity standing did not observe the lifted ban")
		}
		postComment(t, viewer, first.ID, "Entity lift takes effect")
	})
	t.Run("CK-J20-S03_global_ban_remains_inside_app", func(t *testing.T) {
		writer, token := w.person(t, 0)
		first, second := publishedArticle(t, a, "Global target"), publishedArticle(t, sibling, "Sibling target")
		_, err := managerClient.PutGlobalCommentBan(t.Context(), writer.ID, content.BanInput{})
		must(t, err)
		_, err = a.client(token).PostContentComments(t.Context(), first.ID, content.CommentInput{Body: "blocked globally"})
		requireError(t, err, 403, "comment_banned")
		postComment(t, sibling.client(token), second.ID, "Sibling app is independent")
		ban, err := managerClient.GetGlobalCommentBan(t.Context(), writer.ID)
		must(t, err)
		if ban.Scope != content.ScopeGlobal {
			t.Fatalf("wrong global scope: %+v", ban)
		}
		_, err = sibling.client(managerToken).GetGlobalCommentBan(t.Context(), writer.ID)
		requireError(t, err, 404, "not_found")
		bans, err := managerClient.GetGlobalCommentBans(t.Context(), ck.GetGlobalCommentBansQuery{})
		must(t, err)
		if len(bans) != 1 || bans[0].UserID != writer.ID {
			t.Fatalf("global ban list mismatch: %+v", bans)
		}
		must(t, managerClient.DeleteGlobalCommentBan(t.Context(), writer.ID))
	})
	t.Run("CK-J20-S04_expiry_and_lift_restore_eligibility", func(t *testing.T) {
		writer, token := w.person(t, 0)
		item := publishedArticle(t, a, "Expiry boundary")
		until := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
		setDatabaseTime(until.Add(-time.Microsecond))
		_, err := managerClient.PutGlobalCommentBan(t.Context(), writer.ID, content.BanInput{Until: &until})
		must(t, err)
		standing, err := a.client(token).GetContentCanComment(t.Context(), item.ID, ck.GetContentCanCommentQuery{})
		must(t, err)
		if standing.CanComment || standing.Ban == nil {
			t.Fatal("future ban was not active")
		}
		// Bans use PostgreSQL's time source. The owned connection resolves
		// now() to the fixture clock, so equality is exercised exactly.
		for _, sample := range []struct {
			name    string
			at      time.Time
			allowed bool
		}{{"before", until.Add(-time.Microsecond), false}, {"at", until, true}, {"after", until.Add(time.Microsecond), true}} {
			t.Run(sample.name, func(t *testing.T) {
				setDatabaseTime(sample.at)
				standing, err := a.client(token).GetContentCanComment(t.Context(), item.ID, ck.GetContentCanCommentQuery{})
				must(t, err)
				if standing.CanComment != sample.allowed {
					t.Fatalf("ban boundary %s: %+v", sample.name, standing)
				}
				_, err = a.client(token).PostContentComments(t.Context(), item.ID, content.CommentInput{Body: "Expiry boundary " + sample.name})
				if sample.allowed {
					must(t, err)
				} else {
					requireError(t, err, 403, "comment_banned")
				}
			})
		}
		ban, err := managerClient.GetGlobalCommentBan(t.Context(), writer.ID)
		must(t, err)
		if !ban.Expired {
			t.Fatal("elapsed ban was not reported expired")
		}
		_, err = managerClient.PutGlobalCommentBan(t.Context(), writer.ID, content.BanInput{})
		must(t, err)
		must(t, managerClient.DeleteGlobalCommentBan(t.Context(), writer.ID))
		must(t, managerClient.DeleteGlobalCommentBan(t.Context(), writer.ID))
		postComment(t, a.client(token), item.ID, "Idempotent lift restores writes")
	})
	t.Run("CK-J20-S05_normalized_words_and_networks_enforce_rules", func(t *testing.T) {
		_, token := w.person(t, 0)
		item := publishedArticle(t, a, "Rule normalization")
		admin, client := a.engine.Client(), a.client(token)
		words, err := admin.PostModerationBannedWords(t.Context(), []content.BannedWordInput{{Word: "ＦＯＲＢＩＤＤＥＮ", Action: content.WordReject}, {Word: "Masked", Action: content.WordMask}})
		must(t, err)
		if len(words) != 2 {
			t.Fatalf("rule batch not persisted: %+v", words)
		}
		storedWords, err := admin.GetModerationBannedWords(t.Context())
		must(t, err)
		present := map[string]bool{}
		for _, word := range storedWords {
			present[word.Word] = true
		}
		if len(storedWords) != 2 || !present["forbidden"] || !present["masked"] {
			t.Fatalf("rule list lost persisted words: %+v", storedWords)
		}
		for i, text := range []string{"forbidden", "FORBIDDEN", "for\u200bbidden", "ＦＯＲＢＩＤＤＥＮ"} {
			t.Run(fmt.Sprint(i), func(t *testing.T) {
				_, err := client.PostContentComments(t.Context(), item.ID, content.CommentInput{Body: text})
				requireError(t, err, 422, "moderation_rejected")
			})
		}
		// Format characters and whitespace runs fold away; a mask word is one word.
		_, err = admin.PostModerationBannedWords(t.Context(), []content.BannedWordInput{{Word: "bad  phrase", Action: content.WordReject}})
		must(t, err)
		for _, text := range []string{"for\u00adbidden", "for\u2060bidden", "for\u180ebidden", "for\u034fbidden", "a bad  phrase", "a bad\tphrase", "a bad\n\nphrase", "a bad \u00ad phrase"} {
			t.Run(fmt.Sprintf("%q", text), func(t *testing.T) {
				_, err := client.PostContentComments(t.Context(), item.ID, content.CommentInput{Body: text})
				requireError(t, err, 422, "moderation_rejected")
			})
		}
		for _, word := range []content.BannedWordInput{{Word: "mask phrase"}, {Word: "mask\tphrase", Action: content.WordMask}} {
			_, err = admin.PostModerationBannedWords(t.Context(), []content.BannedWordInput{word})
			requireError(t, err, 400, "invalid_request")
		}
		must(t, admin.DeleteModerationBannedWords(t.Context(), []string{"bad phrase"}))
		masked, err := client.PostContentComments(t.Context(), item.ID, content.CommentInput{Body: "A MASKED word"})
		must(t, err)
		if masked.Body != "A ****** word" {
			t.Fatalf("mask failed: %q", masked.Body)
		}
		// Imported history is masked like a new comment but never refused.
		out, err := admin.PostImport(t.Context(), importer.Batch{Source: "rule-normalization", Comments: []importer.CommentRecord{
			{ExternalID: "masked-history", Target: importer.TargetRef{Content: &importer.Ref{ID: item.ID}}, AnonName: "Masked guest", Body: "An old MASKED and forbidden word"},
		}})
		must(t, err)
		if len(out.Failed) != 0 {
			t.Fatalf("imported history was refused: %+v", out.Failed)
		}
		thread, err := client.GetContentComments(t.Context(), item.ID, ck.GetContentCommentsQuery{})
		must(t, err)
		var imported *content.Comment
		for i := range thread {
			if thread[i].ID == out.IDs["comment"]["masked-history"] {
				imported = &thread[i]
			}
		}
		if imported == nil || imported.Body != "An old ****** and forbidden word" || imported.AnonName != "****** guest" {
			t.Fatalf("imported comment was not masked: %+v", imported)
		}
		must(t, admin.DeleteModerationBannedWords(t.Context(), []string{"forbidden", "masked"}))
		postComment(t, client, item.ID, "forbidden")
		// Words stored under the older folding: one now folds to nothing and
		// must match nothing, one holds a tab and must still be deletable.
		_, err = w.pool.Exec(t.Context(), `INSERT INTO `+pgx.Identifier{w.schema, "content_banned_words"}.Sanitize()+` (tenant_id, word, action, created_by)
			VALUES ($1, $2, 'mask', ''), ($1, $3, 'reject', ''), ($1, $4, 'reject', '')`, a.cfg.Scope.AppID.String(), "\u00ad", "\u200e", "old\tword")
		must(t, err)
		must(t, admin.DeleteModerationBannedWords(t.Context(), []string{"old\tword"}))
		if stored, err := admin.GetModerationBannedWords(t.Context()); err != nil || len(stored) != 2 {
			t.Fatalf("old tab word not deleted: %+v %v", stored, err)
		}
		if plain := postComment(t, client, item.ID, "hello, world"); plain.Body != "hello, world" {
			t.Fatalf("an empty folded word masked a plain comment: %q", plain.Body)
		}
		must(t, admin.DeleteModerationBannedWords(t.Context(), []string{"\u00ad", "\u200e"}))
		bans, err := admin.PostModerationIpBans(t.Context(), []content.IPBanInput{{Network: "127.0.0.99/24", Reason: "Normalized subnet"}})
		must(t, err)
		if len(bans) != 1 || bans[0].Network != "127.0.0.0/24" {
			t.Fatalf("CIDR not normalized: %+v", bans)
		}
		storedBans, err := admin.GetModerationIpBans(t.Context())
		must(t, err)
		if len(storedBans) != 1 || storedBans[0].Network != "127.0.0.0/24" || storedBans[0].Reason != "Normalized subnet" {
			t.Fatalf("IP-ban list lost persisted rule: %+v", storedBans)
		}
		_, err = client.PostContentComments(t.Context(), item.ID, content.CommentInput{Body: "banned subnet"})
		requireError(t, err, 403, "comment_banned")
		must(t, admin.DeleteModerationIpBans(t.Context(), []string{"127.0.0.45/24"}))
		postComment(t, client, item.ID, "Network lift takes effect")
		_, err = admin.PostModerationIpBans(t.Context(), []content.IPBanInput{{Network: "::ffff:127.0.0.1"}})
		must(t, err)
		_, err = client.PostContentComments(t.Context(), item.ID, content.CommentInput{Body: "mapped address ban"})
		requireError(t, err, 403, "comment_banned")
		must(t, admin.DeleteModerationIpBans(t.Context(), []string{"127.0.0.1"}))
		_, err = admin.PostModerationIpBans(t.Context(), []content.IPBanInput{{Network: "192.0.2.1"}, {Network: "invalid"}})
		requireError(t, err, 400, "invalid_request")
		remaining, err := admin.GetModerationIpBans(t.Context())
		must(t, err)
		if len(remaining) != 0 {
			t.Fatalf("failed rule batch partially committed: %+v", remaining)
		}
	})
	t.Run("CK-J20-S06_unauthorized_moderation_preserves_public_and_held_state", func(t *testing.T) {
		_, writer := w.person(t, 0)
		_, outsider := w.person(t, 0)
		item := publishedArticle(t, a, "No authority")
		comment := postComment(t, a.client(writer), item.ID, "Original contribution")
		client := a.client(outsider)
		requireError(t, client.PostCommentHold(t.Context(), comment.ID), 403, "forbidden")
		_, err := client.PostModerationBannedWords(t.Context(), []content.BannedWordInput{{Word: "illicit"}})
		requireError(t, err, 403, "forbidden")
		_, err = client.PostModerationIpBans(t.Context(), []content.IPBanInput{{Network: "127.0.0.1"}})
		requireError(t, err, 403, "forbidden")
		assertCommentVisibility(t, a.client(""), item.ID, comment.ID, true)
		must(t, managerClient.PostCommentHold(t.Context(), comment.ID))
		requireError(t, client.PostCommentRelease(t.Context(), comment.ID), 403, "forbidden")
		assertCommentVisibility(t, a.client(""), item.ID, comment.ID, false)
		held, err := a.engine.Client().GetModerationHeld(t.Context(), ck.GetModerationHeldQuery{Kind: "comment"})
		must(t, err)
		found := false
		var revision int64
		for _, row := range held.Items {
			if row.ID == comment.ID {
				found = row.Body == comment.Body && row.Revision > 0
				revision = row.Revision
			}
		}
		if !found {
			t.Fatal("unauthorized release changed held source state")
		}
		decision := content.ResolveInput{Decision: content.DecisionApprove, Revision: revision}
		_, err = client.PostModerationResolve(t.Context(), "comment", comment.ID, decision)
		requireError(t, err, 403, "forbidden")
		if revision < 2 {
			t.Fatal("hold did not advance the review revision")
		}
		stale := decision
		stale.Revision--
		_, err = managerClient.PostModerationResolve(t.Context(), "comment", comment.ID, stale)
		requireError(t, err, 404, "not_found")
		assertCommentVisibility(t, a.client(""), item.ID, comment.ID, false)
		applied, err := managerClient.PostModerationResolve(t.Context(), "comment", comment.ID, decision)
		must(t, err)
		if applied.Decision != content.DecisionApprove {
			t.Fatalf("review applied a different decision: %+v", applied)
		}
		assertCommentVisibility(t, a.client(""), item.ID, comment.ID, true)
		words, err := a.engine.Client().GetModerationBannedWords(t.Context())
		must(t, err)
		for _, word := range words {
			if strings.Contains(word.Word, "illicit") {
				t.Fatal("unauthorized rule persisted")
			}
		}
	})
	t.Run("CK-J20-S07_author_edit_cannot_undo_hold_or_rejection", func(t *testing.T) {
		_, writerToken := w.person(t, 0)
		_, otherToken := w.person(t, 0)
		item := publishedArticle(t, a, "Edits after moderation")
		author, other, public, admin := a.client(writerToken), a.client(otherToken), a.client(""), a.engine.Client()
		held := postComment(t, author, item.ID, "Held original")
		rejected := postComment(t, author, item.ID, "Rejected original")
		must(t, managerClient.PostCommentHold(t.Context(), held.ID))
		must(t, managerClient.PostCommentHold(t.Context(), rejected.ID))
		queue, err := admin.GetModerationHeld(t.Context(), ck.GetModerationHeldQuery{Kind: content.KindComment})
		must(t, err)
		var revision int64
		for _, row := range queue.Items {
			if row.ID == rejected.ID {
				revision = row.Revision
			}
		}
		_, err = admin.PostModerationResolve(t.Context(), content.KindComment, rejected.ID, content.ResolveInput{Decision: content.DecisionReject, Revision: revision, Reason: "Off topic"})
		must(t, err)
		before := threadBodies(t, public, item.ID)
		for _, refused := range []struct {
			name    string
			comment content.Comment
		}{{"held", held}, {"rejected", rejected}} {
			t.Run(refused.name, func(t *testing.T) {
				_, err := author.PatchComment(t.Context(), refused.comment.ID, content.CommentEdit{Body: "Edited back onto the thread"})
				requireError(t, err, 403, "comment_moderated")
				if mine := ownComment(t, author, item.ID, refused.comment.ID); mine.Body != refused.comment.Body || mine.Moderation != refused.name {
					t.Fatalf("refused edit changed the %s comment: %+v", refused.name, mine)
				}
			})
		}
		if after := threadBodies(t, public, item.ID); fmt.Sprint(after) != fmt.Sprint(before) {
			t.Fatalf("refused edits changed the public thread: %v; want %v", after, before)
		}
		_, err = other.PatchComment(t.Context(), held.ID, content.CommentEdit{Body: "Not mine"})
		requireError(t, err, 403, "forbidden")
		approved := postComment(t, author, item.ID, "Approved original")
		_, err = other.PatchComment(t.Context(), approved.ID, content.CommentEdit{Body: "Not mine"})
		requireError(t, err, 403, "forbidden")
		changed, err := author.PatchComment(t.Context(), approved.ID, content.CommentEdit{Body: "Approved edit"})
		must(t, err)
		if changed.Body != "Approved edit" || changed.Moderation != "" || threadBodies(t, public, item.ID)[approved.ID] != "Approved edit" {
			t.Fatalf("approved edit not published: %+v", changed)
		}
		must(t, managerClient.PostCommentRelease(t.Context(), held.ID))
		changed, err = author.PatchComment(t.Context(), held.ID, content.CommentEdit{Body: "Edited after release"})
		must(t, err)
		if changed.Body != "Edited after release" || changed.Moderation != "" || threadBodies(t, public, item.ID)[held.ID] != "Edited after release" {
			t.Fatalf("released comment not editable: %+v", changed)
		}
		if _, ok := threadBodies(t, public, item.ID)[rejected.ID]; ok {
			t.Fatal("rejected comment reached the public thread")
		}
		staffEdited := postComment(t, author, item.ID, "Held for staff")
		must(t, managerClient.PostCommentHold(t.Context(), staffEdited.ID))
		changed, err = managerClient.PatchComment(t.Context(), staffEdited.ID, content.CommentEdit{Body: "Staff correction"})
		must(t, err)
		if changed.Moderation != "" || threadBodies(t, public, item.ID)[staffEdited.ID] != "Staff correction" {
			t.Fatalf("moderator edit of a held comment not screened and published: %+v", changed)
		}
		own := postComment(t, managerClient, item.ID, "Moderator's own")
		must(t, managerClient.PostCommentHold(t.Context(), own.ID))
		_, err = managerClient.PatchComment(t.Context(), own.ID, content.CommentEdit{Body: "Self-released"})
		requireError(t, err, 403, "comment_moderated")
	})
}

// Only this owned pool's search path changes the provider clock; AuthKit,
// sibling apps and every other fixture keep the ordinary PostgreSQL clock.
func useModerationDatabaseClock(t *testing.T, w *world, a *application) func(time.Time) {
	t.Helper()
	qs := pgx.Identifier{w.schema}.Sanitize()
	_, err := w.pool.Exec(t.Context(), `CREATE TABLE `+qs+`.critical_clock(instant timestamptz NOT NULL); CREATE FUNCTION `+qs+`.now() RETURNS timestamptz LANGUAGE SQL STABLE AS $$ SELECT instant FROM `+qs+`.critical_clock $$`)
	must(t, err)
	_, err = w.pool.Exec(t.Context(), `INSERT INTO `+qs+`.critical_clock VALUES ($1)`, w.clock.now())
	must(t, err)
	cfg := w.pool.Config().Copy()
	cfg.ConnConfig.RuntimeParams["search_path"] = qs + ",pg_catalog,public"
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	must(t, err)
	a.server.Close()
	must(t, a.engine.Close(t.Context()))
	a.cfg.Database.SkipMigrations = true
	a.deps.Postgres = pool
	a.engine, err = ck.New(t.Context(), a.cfg, a.deps)
	must(t, err)
	a.server = mountEngine(t, a.engine)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		a.server.Close()
		must(t, a.engine.Close(ctx))
		pool.Close()
	})
	return func(at time.Time) {
		_, err := w.pool.Exec(t.Context(), `UPDATE `+qs+`.critical_clock SET instant=$1`, at)
		must(t, err)
		var observed time.Time
		must(t, pool.QueryRow(t.Context(), "SELECT now()").Scan(&observed))
		if !observed.Equal(at) {
			t.Fatalf("database clock control failed: got %s want %s", observed, at)
		}
	}
}

func TestCommentInputLimits(t *testing.T) {
	t.Run("offset_and_anonymous_names", func(t *testing.T) {
		w := newWorld(t, func(cfg *ck.Config) {
			cfg.Interactions.Limits.Disabled = true
			cfg.Interactions.Anonymous.Comments = true
		})
		a := w.apps[0]
		item := publishedArticle(t, a, "Anonymous names")
		public, admin := a.client(""), a.engine.Client()
		_, err := public.GetCommentsLatest(t.Context(), ck.GetCommentsLatestQuery{Cursor: "not-a-position"})
		requireError(t, err, 400, "invalid_request")
		for _, cursor := range []string{"1:abc", ":abc", "1:" + strings.ToUpper(item.ID)} {
			_, err = admin.GetModerationHeld(t.Context(), ck.GetModerationHeldQuery{Kind: content.KindComment, Cursor: cursor})
			requireError(t, err, 400, "invalid_request")
		}
		_, err = public.GetContentComments(t.Context(), item.ID, ck.GetContentCommentsQuery{Offset: 10001})
		requireError(t, err, 400, "invalid_request")
		_, err = admin.GetCommentsAdmin(t.Context(), ck.GetCommentsAdminQuery{Offset: 10001})
		requireError(t, err, 400, "invalid_request")
		_, err = public.PostContentComments(t.Context(), item.ID, content.CommentInput{Body: "Text", AnonName: strings.Repeat("界", 61)})
		requireError(t, err, 400, "invalid_request")
		name := strings.Repeat("界", 60)
		cm, err := public.PostContentComments(t.Context(), item.ID, content.CommentInput{Body: "  <b>Plain text</b>  ", AnonName: "  " + name + "  "})
		must(t, err)
		if cm.AnonName != name || cm.Body != "<b>Plain text</b>" {
			t.Fatalf("plain text or trimmed rune boundary changed: %+v", cm)
		}
		_, err = public.GetCommentReplies(t.Context(), cm.ID, ck.GetCommentRepliesQuery{Offset: 10001})
		requireError(t, err, 400, "invalid_request")
		_, err = admin.PostModerationBannedWords(t.Context(), []content.BannedWordInput{{Word: "masked", Action: "mask"}, {Word: "forbidden", Action: "reject"}})
		must(t, err)
		cm, err = public.PostContentComments(t.Context(), item.ID, content.CommentInput{Body: "Text", AnonName: " A MASKED name "})
		must(t, err)
		if cm.AnonName != "A ****** name" || ownComment(t, public, item.ID, cm.ID).AnonName != cm.AnonName {
			t.Fatalf("anonymous name mask was not stored: %+v", cm)
		}
		_, err = public.PostContentComments(t.Context(), item.ID, content.CommentInput{Body: "Text", AnonName: "forbidden"})
		requireError(t, err, 422, "moderation_rejected")
	})
	t.Run("nul_and_invalid_utf8_are_refused", func(t *testing.T) {
		w := newWorld(t, func(cfg *ck.Config) {
			cfg.Interactions.Limits.Disabled = true
			cfg.Interactions.Anonymous.Comments = true
		})
		a := w.apps[0]
		_, token := w.person(t, 0)
		other, _ := w.person(t, 0)
		item := publishedArticle(t, a, "Text PostgreSQL refuses")
		public, member, admin := a.client(""), a.client(token), a.engine.Client()
		mine := postComment(t, member, item.ID, "Editable")
		held := postComment(t, member, item.ID, "Held")
		manager, managerToken := w.person(t, 0)
		authtest.GrantRole(t, w.tenant[0], a.group, iam.UserSubject(manager.ID), w.commentManager)
		must(t, a.client(managerToken).PostCommentHold(t.Context(), held.ID))
		ctx := t.Context()
		for _, c := range []struct {
			name string
			call func() error
		}{
			{"thread_language_nul", func() error {
				_, err := public.GetContentComments(ctx, item.ID, ck.GetContentCommentsQuery{Language: "\x00"})
				return err
			}},
			{"thread_language_invalid", func() error {
				_, err := public.GetContentComments(ctx, item.ID, ck.GetContentCommentsQuery{Language: "\xff"})
				return err
			}},
			{"can_comment_language", func() error {
				_, err := public.GetContentCanComment(ctx, item.ID, ck.GetContentCanCommentQuery{Language: "\x00"})
				return err
			}},
			{"latest_language", func() error {
				_, err := public.GetCommentsLatest(ctx, ck.GetCommentsLatestQuery{Language: "\x00"})
				return err
			}},
			{"anonymous_name", func() error {
				_, err := public.PostContentComments(ctx, item.ID, content.CommentInput{Body: "Text", AnonName: "a\x00b"})
				return err
			}},
			{"anonymous_body", func() error {
				_, err := public.PostContentComments(ctx, item.ID, content.CommentInput{Body: "a\x00b", AnonName: "Guest"})
				return err
			}},
			{"member_body", func() error {
				_, err := member.PostContentComments(ctx, item.ID, content.CommentInput{Body: "a\x00b"})
				return err
			}},
			{"edit_body", func() error {
				_, err := member.PatchComment(ctx, mine.ID, content.CommentEdit{Body: "a\x00b"})
				return err
			}},
			{"owner_ban_nul_user", func() error {
				_, err := member.PutCommentBan(ctx, "a\x00b", content.BanInput{})
				return err
			}},
			{"owner_ban_invalid_user", func() error {
				_, err := member.PutCommentBan(ctx, "a\xffb", content.BanInput{})
				return err
			}},
			{"owner_ban_reason", func() error {
				_, err := member.PutCommentBan(ctx, other.ID, content.BanInput{Reason: "a\x00b"})
				return err
			}},
			{"add_banned_word", func() error {
				_, err := admin.PostModerationBannedWords(ctx, []content.BannedWordInput{{Word: "a\x00b"}})
				return err
			}},
			{"remove_banned_word", func() error {
				return admin.DeleteModerationBannedWords(ctx, []string{"a\x00b"})
			}},
			{"ip_ban_reason", func() error {
				_, err := admin.PostModerationIpBans(ctx, []content.IPBanInput{{Network: "192.0.2.7", Reason: "a\x00b"}})
				return err
			}},
			{"put_global_ban_user", func() error {
				_, err := admin.PutGlobalCommentBan(ctx, "a\x00b", content.BanInput{})
				return err
			}},
			{"get_global_ban_user", func() error {
				_, err := admin.GetGlobalCommentBan(ctx, "a\x00b")
				return err
			}},
			{"global_ban_reason", func() error {
				_, err := admin.PutGlobalCommentBan(ctx, other.ID, content.BanInput{Reason: "a\x00b"})
				return err
			}},
			{"admin_author_nul", func() error {
				_, err := admin.GetCommentsAdmin(ctx, ck.GetCommentsAdminQuery{Author: "\x00"})
				return err
			}},
			{"admin_author_invalid", func() error {
				_, err := admin.GetCommentsAdmin(ctx, ck.GetCommentsAdminQuery{Author: "\xff"})
				return err
			}},
			{"admin_content_kind", func() error {
				_, err := admin.GetCommentsAdmin(ctx, ck.GetCommentsAdminQuery{ContentKind: "\x00"})
				return err
			}},
			{"held_cursor", func() error {
				_, err := admin.GetModerationHeld(ctx, ck.GetModerationHeldQuery{Kind: content.KindComment, Cursor: "1:\x00"})
				return err
			}},
			{"resolve_reason", func() error {
				_, err := admin.PostModerationResolve(ctx, content.KindComment, held.ID, content.ResolveInput{Decision: content.DecisionReject, Revision: 2, Reason: "a\x00b"})
				return err
			}},
		} {
			t.Run(c.name, func(t *testing.T) {
				if strings.HasSuffix(c.name, "_user") {
					requireError(t, c.call(), 404, "not_found") // a path id that cannot exist
				} else {
					requireError(t, c.call(), 400, "invalid_request")
				}
			})
		}
		// An escaped backslash before u0000 is text, not NUL.
		cm, err := member.PostContentComments(ctx, item.ID, content.CommentInput{Body: `a\u0000b`})
		must(t, err)
		if cm.Body != `a\u0000b` {
			t.Fatalf("escaped backslash changed: %q", cm.Body)
		}
	})
	t.Run("banned_word_list_is_capped", func(t *testing.T) {
		w := newWorld(t, func(cfg *ck.Config) { cfg.Interactions.Limits.Disabled = true })
		a := w.apps[0]
		_, token := w.person(t, 0)
		item := publishedArticle(t, a, "Banned word cap")
		admin, table := a.engine.Client(), pgx.Identifier{w.schema, "content_banned_words"}.Sanitize()
		_, err := w.pool.Exec(t.Context(), `INSERT INTO `+table+` (tenant_id, word, action, created_by)
			SELECT $1, 'word' || g, 'reject', '' FROM generate_series(1, 9999) g`, a.cfg.Scope.AppID.String())
		must(t, err)
		_, err = admin.PostModerationBannedWords(t.Context(), []content.BannedWordInput{{Word: "over"}, {Word: "cap"}})
		requireError(t, err, 400, "invalid_request")
		words, err := admin.PostModerationBannedWords(t.Context(), []content.BannedWordInput{{Word: "last", Action: content.WordReject}})
		must(t, err)
		if len(words) != 10000 {
			t.Fatalf("banned words=%d; want 10000", len(words))
		}
		_, err = a.client(token).PostContentComments(t.Context(), item.ID, content.CommentInput{Body: "the last word"})
		requireError(t, err, 422, "moderation_rejected")
		postComment(t, a.client(token), item.ID, "a clean comment")
	})
	t.Run("edits_share_create_allowance", func(t *testing.T) {
		w := newWorld(t, func(cfg *ck.Config) {
			cfg.Interactions.Limits.Disabled = false
			cfg.Interactions.Limits.Comment = []ck.Rate{{Count: 2, Per: time.Hour}}
		})
		a := w.apps[0]
		_, token := w.person(t, 0)
		client := a.client(token)
		item := publishedArticle(t, a, "Edit rate limit")
		cm := postComment(t, client, item.ID, "First allowance")
		_, err := client.PatchComment(t.Context(), cm.ID, content.CommentEdit{Body: "Second allowance"})
		must(t, err)
		_, err = client.PatchComment(t.Context(), cm.ID, content.CommentEdit{Body: "No third allowance"})
		requireError(t, err, 429, "rate_limited")
		_, err = client.PostContentComments(t.Context(), item.ID, content.CommentInput{Body: "No create allowance either"})
		requireError(t, err, 429, "rate_limited")
	})
	t.Run("refused_comments_spend_no_allowance", func(t *testing.T) {
		w := newWorld(t, func(cfg *ck.Config) {
			cfg.Interactions.Limits.Disabled = false
			cfg.Interactions.Limits.Comment = []ck.Rate{{Count: 2, Per: time.Hour}}
		})
		a := w.apps[0]
		_, token := w.person(t, 0)
		client := a.client(token)
		item := publishedArticle(t, a, "Refusals keep allowance")
		_, err := a.engine.Client().PostModerationBannedWords(t.Context(), []content.BannedWordInput{{Word: "forbidden", Action: "reject"}})
		must(t, err)
		_, err = client.PostContentComments(t.Context(), item.ID, content.CommentInput{Body: "   "})
		requireError(t, err, 400, "invalid_request")
		_, err = client.PostContentComments(t.Context(), item.ID, content.CommentInput{Body: strings.Repeat("a", 10001)})
		requireError(t, err, 422, "comment_too_long")
		_, err = client.PostContentComments(t.Context(), item.ID, content.CommentInput{Body: "a forbidden word"})
		requireError(t, err, 422, "moderation_rejected")
		cm := postComment(t, client, item.ID, "First allowance")
		_, err = client.PatchComment(t.Context(), cm.ID, content.CommentEdit{Body: "  "})
		requireError(t, err, 400, "invalid_request")
		_, err = client.PatchComment(t.Context(), cm.ID, content.CommentEdit{Body: "Second allowance"})
		must(t, err)
		_, err = client.PostContentComments(t.Context(), item.ID, content.CommentInput{Body: "No third allowance"})
		requireError(t, err, 429, "rate_limited")
	})
	t.Run("refused_comment_floods_hit_the_attempt_cap", func(t *testing.T) {
		w := newWorld(t, func(cfg *ck.Config) { cfg.Interactions.Limits.Disabled = false })
		a := w.apps[0]
		_, token := w.person(t, 0)
		client := a.client(token)
		item := publishedArticle(t, a, "Refusal flood")
		for i := 0; i < 30; i++ {
			_, err := client.PostContentComments(t.Context(), item.ID, content.CommentInput{Body: " "})
			requireError(t, err, 400, "invalid_request")
		}
		_, err := client.PostContentComments(t.Context(), item.ID, content.CommentInput{Body: "Valid but flooded"})
		requireError(t, err, 429, "rate_limited")
	})
}

func TestDuplicateComments(t *testing.T) {
	for _, window := range []time.Duration{0, time.Hour} {
		t.Run(window.String(), func(t *testing.T) {
			w := newWorld(t, func(cfg *ck.Config) {
				cfg.Interactions.Limits.Disabled = true
				cfg.Interactions.DuplicateWindow = window
				cfg.Interactions.Anonymous.Comments = true
			})
			a := w.apps[0]
			_, token := w.person(t, 0)
			client := a.client(token)
			first := publishedArticle(t, a, "Duplicate target")
			parent := postComment(t, client, first.ID, "Same text")
			_, err := client.PostContentComments(t.Context(), first.ID, content.CommentInput{Body: "  Same text  "})
			if window == 0 {
				must(t, err)
				return
			}
			requireError(t, err, 422, "duplicate_comment")
			_, err = w.pool.Exec(t.Context(), `UPDATE `+pgx.Identifier{w.schema, "content_comments"}.Sanitize()+` SET created_at=now()-interval '2 hours' WHERE tenant_id=$1 AND id=$2`, a.cfg.Scope.AppID.String(), parent.ID)
			must(t, err)
			postComment(t, client, first.ID, "Same text")
			second := publishedArticle(t, a, "Another target")
			postComment(t, client, second.ID, "Same text")
			for _, language := range []string{"en", "de"} {
				_, err = client.PostContentComments(t.Context(), first.ID, content.CommentInput{Body: "Same text", Language: language})
				must(t, err)
			}
			_, err = client.PostContentComments(t.Context(), first.ID, content.CommentInput{Body: "Same text", ReplyToID: parent.ID})
			must(t, err)
			_, err = client.PostContentComments(t.Context(), first.ID, content.CommentInput{Body: "Same text", ReplyToID: parent.ID})
			requireError(t, err, 422, "duplicate_comment")
			deleted := postComment(t, client, first.ID, "Delete parent")
			must(t, a.engine.Client().DeleteComment(t.Context(), deleted.ID))
			_, err = client.PostContentComments(t.Context(), first.ID, content.CommentInput{Body: "Retry after failed save", ReplyToID: deleted.ID})
			requireError(t, err, 400, "invalid_request")
			_, err = a.engine.Client().PostCommentRestore(t.Context(), deleted.ID)
			must(t, err)
			_, err = client.PostContentComments(t.Context(), first.ID, content.CommentInput{Body: "Retry after failed save", ReplyToID: deleted.ID})
			must(t, err)
			must(t, client.DeleteComment(t.Context(), deleted.ID))
			postComment(t, client, first.ID, "Delete parent")
			for range 2 {
				_, err = a.client("").PostContentComments(t.Context(), first.ID, content.CommentInput{Body: "Anonymous repeat", AnonName: "Visitor"})
				must(t, err)
			}
			results := make(chan error, 2)
			for range 2 {
				go func() {
					_, err := client.PostContentComments(t.Context(), first.ID, content.CommentInput{Body: "Concurrent duplicate"})
					results <- err
				}()
			}
			accepted := 0
			for range 2 {
				if err := <-results; err == nil {
					accepted++
				} else {
					requireError(t, err, 422, "duplicate_comment")
				}
			}
			if accepted != 1 {
				t.Fatalf("concurrent duplicate accepted %d times", accepted)
			}
			var count int
			must(t, w.pool.QueryRow(t.Context(), `SELECT comment_count FROM `+pgx.Identifier{w.schema, "content_interaction_counts"}.Sanitize()+` WHERE tenant_id=$1 AND content_kind='article' AND content_id=$2 AND content_version_id IS NULL`, a.cfg.Scope.AppID.String(), first.ID).Scan(&count))
			if count != 8 {
				t.Fatalf("failed creates changed comment_count: %d; want 8", count)
			}
		})
	}
}

func TestDeletedCommentThreads(t *testing.T) {
	t.Run("CK-J20-S09_a_deleted_root_stays_only_while_it_holds_replies", func(t *testing.T) {
		w := newWorld(t, func(cfg *ck.Config) { cfg.Interactions.Limits.Disabled = true })
		a := w.apps[0]
		_, token := w.person(t, 0)
		client, public := a.client(token), a.client("")
		item := publishedArticle(t, a, "Deleted threads")
		count := func(want int) {
			t.Helper()
			standing, err := public.GetContentCanComment(t.Context(), item.ID, ck.GetContentCanCommentQuery{})
			must(t, err)
			if standing.Count == nil || *standing.Count != want {
				t.Fatalf("standing count=%v; want %d", standing.Count, want)
			}
		}
		lone := postComment(t, client, item.ID, "Lone root")
		parent := postComment(t, client, item.ID, "Answered root")
		reply, err := client.PostContentComments(t.Context(), item.ID, content.CommentInput{Body: "An answer", ReplyToID: parent.ID})
		must(t, err)
		count(2)
		must(t, a.engine.Client().DeleteComment(t.Context(), lone.ID))
		must(t, client.DeleteComment(t.Context(), parent.ID))
		assertCommentVisibility(t, public, item.ID, lone.ID, false)
		assertCommentVisibility(t, public, item.ID, parent.ID, true)
		count(1)
		must(t, client.DeleteComment(t.Context(), reply.ID))
		assertCommentVisibility(t, public, item.ID, parent.ID, false)
		count(0)
		_, err = a.engine.Client().PostCommentRestore(t.Context(), lone.ID)
		must(t, err)
		assertCommentVisibility(t, public, item.ID, lone.ID, true)
		count(1)
	})
}

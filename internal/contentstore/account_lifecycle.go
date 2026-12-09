package contentstore

import (
	"context"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	content "github.com/open-rails/contentkit/content"
	"github.com/open-rails/contentkit/contentref"
	"github.com/open-rails/contentkit/internal/versionid"
)

func (rt *Runtime) accountLifecycleTable() string {
	return pgx.Identifier{rt.schema, "content_account_lifecycle"}.Sanitize()
}

// SetAccountDeleted changes author presentation during the recovery period.
// It preserves every interaction and never reverses a completed hard deletion.
func (rt *Runtime) SetAccountDeleted(ctx context.Context, actorID string, deleted bool) error {
	if strings.TrimSpace(actorID) == "" {
		return badRequest("subject id is required")
	}
	err := pgx.BeginFunc(ctx, rt.store.pool, func(tx pgx.Tx) error {
		if err := rt.lockErasureSubject(ctx, tx, actorID); err != nil {
			return err
		}
		if deleted {
			_, err := tx.Exec(ctx, `INSERT INTO `+rt.accountLifecycleTable()+` (tenant_id,actor_id,state)
VALUES ($1,$2,'deleted') ON CONFLICT (tenant_id,actor_id) DO NOTHING`, rt.tenant, actorID)
			return err
		}
		_, err := tx.Exec(ctx, `DELETE FROM `+rt.accountLifecycleTable()+` WHERE tenant_id=$1 AND actor_id=$2 AND state='deleted'`, rt.tenant, actorID)
		return err
	})
	return err
}

func (rt *Runtime) hiddenAuthorsTable() string {
	return pgx.Identifier{rt.schema, "content_hidden_authors"}.Sanitize()
}

// SetAccountHidden changes comment visibility without changing moderation or
// account deletion state. Repeating the same state leaves counts unchanged.
func (rt *Runtime) SetAccountHidden(ctx context.Context, actorID string, hidden bool) error {
	if strings.TrimSpace(actorID) == "" {
		return badRequest("subject id is required")
	}
	return pgx.BeginTxFunc(ctx, rt.store.pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		if err := rt.lockErasureSubject(ctx, tx, actorID); err != nil {
			return err
		}
		var tag pgconn.CommandTag
		var err error
		if hidden {
			tag, err = tx.Exec(ctx, `INSERT INTO `+rt.hiddenAuthorsTable()+` (tenant_id,actor_id)
VALUES ($1,$2) ON CONFLICT (tenant_id,actor_id) DO NOTHING`, rt.tenant, actorID)
		} else {
			tag, err = tx.Exec(ctx, `DELETE FROM `+rt.hiddenAuthorsTable()+` WHERE tenant_id=$1 AND actor_id=$2`, rt.tenant, actorID)
		}
		if err != nil {
			return err
		}
		c := rt.comments
		// Lock every affected comment, its parent and the comments the account
		// reacted to at once, in id order, the order lockThread takes two in. Content rollups follow, once
		// each in key order, as recount and erasure lock them.
		// Only canonical UUID text matched id::text; guard the cast for other content IDs.
		if _, err := tx.Exec(ctx, `SELECT 1 FROM `+c.s.t.comments+` WHERE tenant_id=$1 AND id = ANY(ARRAY(
SELECT id FROM `+c.s.t.comments+` WHERE tenant_id=$1 AND user_id=$2
UNION SELECT reply_to_id FROM `+c.s.t.comments+` WHERE tenant_id=$1 AND user_id=$2
UNION SELECT CASE WHEN content_id ~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$' THEN content_id::uuid END
FROM `+c.s.t.reactions+` WHERE tenant_id=$1 AND user_id=$2 AND content_kind='comment')) ORDER BY id FOR UPDATE`, rt.tenant, actorID); err != nil {
			return err
		}
		type updatedComment struct {
			id        string
			replyTo   *string
			deletedAt *time.Time
			state     string
			key       contentref.ContentKey
		}
		rows, err := tx.Query(ctx, `UPDATE `+c.s.t.comments+` SET author_hidden=$3
WHERE tenant_id=$1 AND user_id=$2 AND author_hidden<>$3
RETURNING id::text,reply_to_id::text,deleted_at,moderation,`+keyCols, rt.tenant, actorID, hidden)
		if err != nil {
			return err
		}
		updated, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (updatedComment, error) {
			var u updatedComment
			err := row.Scan(&u.id, &u.replyTo, &u.deletedAt, &u.state, &u.key.TenantID, &u.key.ContentKind, &u.key.ContentID, versionid.Into(&u.key.ContentVersionID))
			return u, err
		})
		if err != nil {
			return err
		}
		slices.SortFunc(updated, func(a, b updatedComment) int { return strings.Compare(a.id, b.id) })
		delta := 1
		if hidden {
			delta = -1
		}
		type counts struct{ likes, dislikes, comments int }
		rollups := map[contentref.ContentKey]counts{}
		replyDeltas := map[string]int{}
		noticeIDs := make([]string, 0, len(updated))
		for _, u := range updated {
			if u.state != content.ModerationApproved || u.deletedAt != nil {
				continue
			}
			if u.replyTo == nil {
				n := rollups[u.key]
				n.comments += delta
				rollups[u.key] = n
			} else {
				replyDeltas[*u.replyTo] += delta
			}
			noticeIDs = append(noticeIDs, u.id)
		}
		if len(replyDeltas) > 0 {
			parentIDs := slices.Sorted(maps.Keys(replyDeltas))
			deltas := make([]int, len(parentIDs))
			for i, pid := range parentIDs {
				deltas[i] = replyDeltas[pid]
			}
			if _, err := tx.Exec(ctx, `UPDATE `+c.s.t.comments+` c
SET reply_count = GREATEST(c.reply_count + d.delta, 0), updated_at = now()
FROM unnest($2::uuid[], $3::int[]) AS d(id, delta)
WHERE c.tenant_id = $1 AND c.id = d.id`, rt.tenant, parentIDs, deltas); err != nil {
				return err
			}
		}
		for _, id := range noticeIDs {
			if hidden {
				err = c.withdrawNotices(ctx, tx, id)
			} else {
				err = c.restoreNotices(ctx, tx, id)
			}
			if err != nil {
				return err
			}
		}
		if tag.RowsAffected() != 0 {
			rows, err := tx.Query(ctx, `UPDATE `+c.s.t.reactions+` SET author_hidden=$3
WHERE tenant_id=$1 AND user_id=$2 AND author_hidden<>$3 RETURNING `+keyCols+`,value`, rt.tenant, actorID, hidden)
			if err != nil {
				return err
			}
			type reaction struct {
				key   contentref.ContentKey
				value int16
			}
			reactions, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (reaction, error) {
				var r reaction
				err := row.Scan(&r.key.TenantID, &r.key.ContentKind, &r.key.ContentID, versionid.Into(&r.key.ContentVersionID), &r.value)
				return r, err
			})
			if err != nil {
				return err
			}
			type commentDelta struct{ likes, dislikes int }
			commentDeltas := map[string]commentDelta{}
			var likeNoticeComments []string
			for _, r := range reactions {
				if r.value == 0 {
					continue
				}
				likes, dislikes := 0, 0
				if r.value == 1 {
					likes = delta
				} else {
					dislikes = delta
				}
				n := rollups[r.key]
				n.likes += likes
				n.dislikes += dislikes
				rollups[r.key] = n
				if r.key.ContentKind != content.KindComment || r.key.ContentVersionID != "" {
					continue
				}
				cd := commentDeltas[r.key.ContentID]
				cd.likes += likes
				cd.dislikes += dislikes
				commentDeltas[r.key.ContentID] = cd
				if r.value == 1 {
					likeNoticeComments = append(likeNoticeComments, r.key.ContentID)
				}
			}
			if len(commentDeltas) > 0 {
				cids := slices.Sorted(maps.Keys(commentDeltas))
				likeVals := make([]int, len(cids))
				dislikeVals := make([]int, len(cids))
				for i, cid := range cids {
					likeVals[i] = commentDeltas[cid].likes
					dislikeVals[i] = commentDeltas[cid].dislikes
				}
				if _, err := tx.Exec(ctx, `UPDATE `+c.s.t.comments+` c
SET likes = c.likes + d.likes, dislikes = c.dislikes + d.dislikes
FROM unnest($2::uuid[], $3::int[], $4::int[]) AS d(id, likes, dislikes)
WHERE c.tenant_id = $1 AND c.id = d.id`, rt.tenant, cids, likeVals, dislikeVals); err != nil {
					return err
				}
			}
			slices.Sort(likeNoticeComments)
			for _, cid := range likeNoticeComments {
				if hidden {
					err = c.withdrawLikeNotice(ctx, tx, actorID, cid)
				} else {
					err = c.restoreLikeNotices(ctx, tx, cid, actorID)
				}
				if err != nil {
					return err
				}
			}
		}
		keys := slices.Collect(maps.Keys(rollups))
		slices.SortFunc(keys, func(a, b contentref.ContentKey) int {
			return strings.Compare(a.ContentKind+"\x00"+a.ContentID+"\x00"+a.ContentVersionID, b.ContentKind+"\x00"+b.ContentID+"\x00"+b.ContentVersionID)
		})
		for _, k := range keys {
			n := rollups[k]
			if err := bumpCounts(ctx, tx, c.s, k, n.likes, n.dislikes, 0, n.comments); err != nil {
				return err
			}
		}
		return nil
	})
}

// AnonymizeAccount permanently removes account attribution without removing
// comments or contribution rows. Counters are unchanged.
func (rt *Runtime) AnonymizeAccount(ctx context.Context, actorID, anonymousID string) error {
	if strings.TrimSpace(actorID) == "" {
		return badRequest("subject id is required")
	}
	if _, err := uuid.Parse(anonymousID); err != nil {
		return badRequest("anonymous actor must be a random UUID")
	}
	err := pgx.BeginFunc(ctx, rt.store.pool, func(tx pgx.Tx) error {
		if err := rt.lockErasureSubject(ctx, tx, actorID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO `+rt.erasedSubjectsTable()+` (tenant_id,actor_id,engine_cleanup_complete)
VALUES ($1,$2,false) ON CONFLICT (tenant_id,actor_id) DO NOTHING`, rt.tenant, actorID); err != nil {
			return err
		}
		s := rt.store
		favorites := `UPDATE ` + s.t.favorites + ` SET user_id=NULL,anonymous_actor_id=$3 WHERE app_id=$1::uuid AND user_id=$2::uuid`
		if !isUUID(actorID) {
			favorites = "" // only a UUID account holds favorites and feedback
		} else if _, err := tx.Exec(ctx, `DELETE FROM `+pgx.Identifier{rt.schema, "content_reaction_feedback"}.Sanitize()+` WHERE app_id=$1::uuid AND user_id=$2::uuid`, rt.tenant, actorID); err != nil {
			return err // feedback, free text included, is deleted rather than kept anonymously
		}
		for _, q := range []string{
			`UPDATE ` + s.t.reactions + ` SET user_id=NULL,anonymous_actor_id=$3 WHERE tenant_id=$1 AND user_id=$2`,
			favorites,
			`UPDATE ` + s.t.pollVotes + ` SET user_id=NULL,ip=NULL,anonymous_actor_id=$3 WHERE tenant_id=$1 AND user_id=$2`,
		} {
			if q == "" {
				continue
			}
			if _, err := tx.Exec(ctx, q, rt.tenant, actorID, anonymousID); err != nil {
				return err
			}
		}
		if err := rt.comments.eraseLikeNotices(ctx, tx, actorID); err != nil {
			return err
		}
		if err := rt.comments.eraseReplyActor(ctx, tx, actorID); err != nil {
			return err
		}
		for _, q := range []string{
			`DELETE FROM ` + pgx.Identifier{rt.schema, "content_comment_notifications"}.Sanitize() + ` WHERE tenant_id=$1 AND recipient=$2`,
			`UPDATE ` + s.t.comments + ` SET user_id=NULL,anon_name='<Deleted>' WHERE tenant_id=$1 AND user_id=$2`,
			`DELETE FROM ` + rt.hiddenAuthorsTable() + ` WHERE tenant_id=$1 AND actor_id=$2`,
			`UPDATE ` + s.t.comments + ` SET moderated_by=NULL WHERE tenant_id=$1 AND moderated_by=$2`,
			`DELETE FROM ` + s.t.commentBans + ` WHERE tenant_id=$1 AND (user_id=$2 OR scope='owner:' || $2)`,
			`UPDATE ` + s.t.commentBans + ` SET banned_by='' WHERE tenant_id=$1 AND banned_by=$2`,
			`UPDATE ` + s.t.ipBans + ` SET banned_by='' WHERE tenant_id=$1 AND banned_by=$2`,
			`UPDATE ` + s.t.bannedWords + ` SET created_by='' WHERE tenant_id=$1 AND created_by=$2`,
			`DELETE FROM ` + pgx.Identifier{rt.schema, "content_creators"}.Sanitize() + ` WHERE tenant_id=$1 AND user_id=$2`,
			`UPDATE ` + s.t.items + ` SET created_by=NULL WHERE tenant_id=$1 AND created_by=$2`,
			`UPDATE ` + s.t.entities + ` SET owner_user_id=NULL WHERE tenant_id=$1 AND owner_user_id=$2`,
			`UPDATE ` + pgx.Identifier{rt.schema, "content_channel_reposts"}.Sanitize() + ` SET actor_id=NULL WHERE tenant_id=$1 AND actor_id=$2`,
			`DELETE FROM ` + pgx.Identifier{rt.schema, "content_filter_prefs"}.Sanitize() + ` WHERE tenant_id=$1 AND user_id=$2`,
			`UPDATE ` + rt.locationTable("rules") + ` SET created_by=CASE WHEN created_by=$2 THEN '' ELSE created_by END,
 updated_by=CASE WHEN updated_by=$2 THEN '' ELSE updated_by END WHERE tenant_id=$1 AND (created_by=$2 OR updated_by=$2)`,
			// History keeps what changed and when, not who: the actor and the
			// snapshot's attribution lose the id.
			`UPDATE ` + rt.locationTable("rule_history") + ` SET actor=CASE WHEN actor=$2 THEN '' ELSE actor END,
 snapshot=snapshot || CASE WHEN snapshot->>'created_by'=$2 THEN '{"created_by":""}'::jsonb ELSE '{}'::jsonb END
  || CASE WHEN snapshot->>'updated_by'=$2 THEN '{"updated_by":"","updated_by_name":""}'::jsonb ELSE '{}'::jsonb END
 WHERE tenant_id=$1 AND (actor=$2 OR snapshot->>'created_by'=$2 OR snapshot->>'updated_by'=$2)`,
		} {
			if _, err := tx.Exec(ctx, q, rt.tenant, actorID); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if rt.providerEraser != nil {
		return rt.providerEraser.EraseSubjects(ctx, rt.tenant, []string{actorID})
	}
	return nil
}

package contentstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/contentkit/access"
	"github.com/open-rails/contentkit/contentref"
	"github.com/open-rails/helpers/notify"
)

// commentNotice carries references, never copied comment bodies, private
// moderation details or anonymous IP addresses. The app resolves content with
// its current access checks when presenting or following a notification.
type commentNotice struct {
	contentref.ContentRef
	ActorID   string `json:"actor_id,omitempty"`
	CommentID string `json:"comment_id"`
	ReplyToID string `json:"reply_to_id,omitempty"`
}

// notifyReply publishes only visible replies to another registered person's
// published comment. The reply's identity deduplicates review/edit reapproval.
func (c *comments) notifyReply(ctx context.Context, tx pgx.Tx, replyID string) error {
	var recipient, actor, parent string
	var ref contentref.ContentRef
	err := tx.QueryRow(ctx, `SELECT reply.id::text,parent.user_id,coalesce(reply.user_id,''),parent.id::text,reply.content_kind,reply.content_id,reply.content_version_id
 FROM `+c.s.t.comments+` reply JOIN `+c.s.t.comments+` parent ON parent.id=reply.reply_to_id AND parent.tenant_id=reply.tenant_id
 WHERE reply.id=$1 AND reply.tenant_id=$2 AND reply.moderation='approved' AND reply.deleted_at IS NULL AND NOT reply.author_hidden
 AND parent.moderation='approved' AND parent.deleted_at IS NULL AND NOT parent.author_hidden AND parent.user_id IS NOT NULL`, replyID, c.s.tenant).
		Scan(&replyID, &recipient, &actor, &parent, &ref.ContentKind, &ref.ContentID, &ref.ContentVersionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("content: resolve reply notification: %w", err)
	}
	if recipient == "" || recipient == actor {
		return nil
	}
	ref.TenantID = c.s.tenant
	return c.publishNotice(ctx, tx, recipient, "comment.reply", "comment.reply:"+replyID, commentNotice{ContentRef: ref, ActorID: actor, CommentID: replyID, ReplyToID: parent})
}

// notifyLike uses one identity per liker and comment across unlike/re-like.
func (c *comments) notifyLike(ctx context.Context, tx pgx.Tx, actor access.Actor, cid string, ref contentref.ContentRef) error {
	if !actor.Member() {
		return nil
	}
	var recipient string
	err := tx.QueryRow(ctx, `SELECT coalesce(user_id,'') FROM `+c.s.t.comments+` WHERE id=$1 AND tenant_id=$2`, cid, c.s.tenant).Scan(&recipient)
	if err != nil {
		return fmt.Errorf("content: resolve like recipient: %w", err)
	}
	if recipient == "" || recipient == actor.AccountID() {
		return nil
	}
	return c.publishNotice(ctx, tx, recipient, "comment.liked", "comment.liked:"+cid+":"+actor.AccountID(), commentNotice{ContentRef: ref, ActorID: actor.AccountID(), CommentID: cid})
}

// clockMicros is the database clock in microseconds. A notice's sequence
// orders its changes for the inbox: each publication and withdrawal stamps
// greatest(sequence + 1, clockMicros) under the notice's row lock, so it
// rises in commit order and past a restored database's older values.
const clockMicros = `floor(extract(epoch FROM clock_timestamp())*1000000)::bigint`

func (c *comments) publishNotice(ctx context.Context, tx pgx.Tx, recipient, kind, eventID string, payload commentNotice) error {
	if c.rt.notifier == nil {
		return nil
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("content: encode notification: %w", err)
	}
	// The first created_at is kept, so publishing the same notice again is
	// the same state and leaves its read state alone.
	var createdAt time.Time
	var sequence int64
	err = tx.QueryRow(ctx, `INSERT INTO `+c.noticeTable()+` AS n
	(tenant_id,comment_id,recipient,source_id,kind,sequence,created_at) VALUES ($1,$2,$3,$4,$5,`+clockMicros+`,clock_timestamp())
	ON CONFLICT (tenant_id,recipient,source_id) DO UPDATE SET withdrawn=false,sequence=greatest(n.sequence+1,`+clockMicros+`)
	RETURNING sequence,created_at`, c.s.tenant, payload.CommentID, recipient, eventID, kind).Scan(&sequence, &createdAt)
	if err != nil {
		return fmt.Errorf("content: record notification identity: %w", err)
	}
	// The inbox drops an erased recipient's notices without failing the batch.
	if err := c.rt.notifier.Publish(ctx, []notify.Publication{{RecipientID: recipient, ID: eventID, Sequence: sequence, Kind: kind, Data: data, CreatedAt: createdAt}}, tx); err != nil {
		return fmt.Errorf("content: publish notification: %w", err)
	}
	return nil
}

func (c *comments) noticeTable() string {
	return pgx.Identifier{c.s.schema, "content_comment_notifications"}.Sanitize()
}

// withdrawNotices uses source-owned notice identities, never an inbox scan.
// Replies survive parent deletion, but their reply-to-parent notices do not.
// The caller holds the thread lock and records all withdrawals in its transaction.
func (c *comments) withdrawNotices(ctx context.Context, tx pgx.Tx, cid string) error {
	if c.rt.notifier == nil {
		return nil
	}
	for {
		rows, err := tx.Query(ctx, `WITH selected AS (
	SELECT tenant_id,recipient,source_id FROM `+c.noticeTable()+`
	WHERE tenant_id=$1 AND NOT withdrawn AND (comment_id=$2 OR
	 (kind='comment.reply' AND comment_id IN (SELECT id FROM `+c.s.t.comments+` WHERE tenant_id=$1 AND reply_to_id=$2)))
	ORDER BY recipient,source_id LIMIT $3 FOR UPDATE
)
	UPDATE `+c.noticeTable()+` n SET withdrawn=true,sequence=greatest(n.sequence+1,`+clockMicros+`) FROM selected s
	WHERE n.tenant_id=s.tenant_id AND n.recipient=s.recipient AND n.source_id=s.source_id
	RETURNING n.recipient,n.source_id,n.sequence`, c.s.tenant, cid, notify.MaxMutations)
		if err != nil {
			return err
		}
		withdrawals, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (notify.Withdrawal, error) {
			var m notify.Withdrawal
			err := row.Scan(&m.RecipientID, &m.ID, &m.Sequence)
			return m, err
		})
		if err != nil || len(withdrawals) == 0 {
			return err
		}
		if err := c.rt.notifier.Withdraw(ctx, withdrawals, tx); err != nil {
			return fmt.Errorf("content: withdraw comment notifications: %w", err)
		}
	}
}

// restoreNotices republishes visible replies and active likes under their
// existing identities; the inbox shows a withdrawn one again, unread.
func (c *comments) restoreNotices(ctx context.Context, tx pgx.Tx, cid string) error {
	if err := c.notifyReply(ctx, tx, cid); err != nil {
		return err
	}
	rows, err := tx.Query(ctx, `SELECT id::text FROM `+c.s.t.comments+` WHERE tenant_id=$1 AND reply_to_id=$2 AND deleted_at IS NULL AND moderation='approved' AND NOT author_hidden ORDER BY id`, c.s.tenant, cid)
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := c.notifyReply(ctx, tx, id); err != nil {
			return err
		}
	}
	return c.restoreLikeNotices(ctx, tx, cid, "")
}

func (c *comments) restoreLikeNotices(ctx context.Context, tx pgx.Tx, cid, actorID string) error {
	rows, err := tx.Query(ctx, `SELECT c.user_id,r.user_id,c.content_kind,c.content_id,c.content_version_id
FROM `+c.s.t.comments+` c
JOIN `+c.s.t.reactions+` r ON r.tenant_id=c.tenant_id AND r.content_kind='comment' AND r.content_id=c.id::text
 AND r.content_version_id IS NULL AND r.value=1 AND NOT r.author_hidden AND r.user_id<>c.user_id
JOIN `+c.noticeTable()+` n ON n.tenant_id=c.tenant_id AND n.recipient=c.user_id
 AND n.source_id='comment.liked:' || c.id::text || ':' || r.user_id AND n.withdrawn
WHERE c.tenant_id=$1 AND c.id=$2 AND c.moderation='approved' AND c.deleted_at IS NULL AND NOT c.author_hidden
 AND ($3='' OR r.user_id=$3)`, c.s.tenant, cid, actorID)
	if err != nil {
		return err
	}
	type likeNotice struct {
		recipient string
		notice    commentNotice
	}
	likes, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (likeNotice, error) {
		var out likeNotice
		n := &out.notice
		n.TenantID, n.CommentID = c.s.tenant, cid
		err := row.Scan(&out.recipient, &n.ActorID, &n.ContentKind, &n.ContentID, &n.ContentVersionID)
		return out, err
	})
	if err != nil {
		return err
	}
	for _, like := range likes {
		n := like.notice
		if err := c.publishNotice(ctx, tx, like.recipient, "comment.liked", "comment.liked:"+cid+":"+n.ActorID, n); err != nil {
			return err
		}
	}
	return nil
}

// recordHiddenLike keeps a hidden liker's like as a withdrawn notice identity,
// so unhiding restores it like any withdrawn notice; a like that never had an
// identity (an import) never notifies.
func (c *comments) recordHiddenLike(ctx context.Context, tx pgx.Tx, actor access.Actor, cid string) error {
	if c.rt.notifier == nil || !actor.Member() {
		return nil
	}
	_, err := tx.Exec(ctx, `INSERT INTO `+c.noticeTable()+` (tenant_id,comment_id,recipient,source_id,kind,withdrawn,sequence,created_at)
SELECT c.tenant_id,c.id,c.user_id,'comment.liked:'||c.id::text||':'||$3,'comment.liked',true,`+clockMicros+`,clock_timestamp()
FROM `+c.s.t.comments+` c JOIN `+c.rt.hiddenAuthorsTable()+` h ON h.tenant_id=c.tenant_id AND h.actor_id=$3
WHERE c.tenant_id=$1 AND c.id=$2 AND c.user_id IS NOT NULL AND c.user_id<>$3
ON CONFLICT (tenant_id,recipient,source_id) DO NOTHING`, c.s.tenant, cid, actor.AccountID())
	return err
}

func (c *comments) withdrawLikeNotice(ctx context.Context, tx pgx.Tx, actorID, cid string) error {
	if c.rt.notifier == nil || actorID == "" {
		return nil
	}
	var m notify.Withdrawal
	err := tx.QueryRow(ctx, `UPDATE `+c.noticeTable()+` SET withdrawn=true,sequence=greatest(sequence+1,`+clockMicros+`)
WHERE tenant_id=$1 AND comment_id=$2 AND source_id=$3 AND NOT withdrawn RETURNING recipient,source_id,sequence`,
		c.s.tenant, cid, "comment.liked:"+cid+":"+actorID).Scan(&m.RecipientID, &m.ID, &m.Sequence)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return c.rt.notifier.Withdraw(ctx, []notify.Withdrawal{m}, tx)
}

// eraseLikeNotices removes the notices whose identity names an erased liker:
// they leave each recipient's inbox, then this table. A recipient already
// erased from the inbox has nothing to withdraw, and must not block this one.
func (c *comments) eraseLikeNotices(ctx context.Context, tx pgx.Tx, actorID string) error {
	rows, err := tx.Query(ctx, `DELETE FROM `+c.noticeTable()+`
WHERE tenant_id=$1 AND source_id='comment.liked:'||comment_id::text||':'||$2
RETURNING recipient,source_id,greatest(sequence+1,`+clockMicros+`),withdrawn`, c.s.tenant, actorID)
	if err != nil {
		return err
	}
	type notice struct {
		notify.Withdrawal
		withdrawn bool
	}
	notices, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (notice, error) {
		var n notice
		err := row.Scan(&n.RecipientID, &n.ID, &n.Sequence, &n.withdrawn)
		return n, err
	})
	if err != nil || c.rt.notifier == nil {
		return err
	}
	for _, n := range notices {
		if n.withdrawn {
			continue
		}
		if err := c.rt.notifier.Withdraw(ctx, []notify.Withdrawal{n.Withdrawal}, tx); err != nil {
			return fmt.Errorf("content: withdraw erased liker's notices: %w", err)
		}
	}
	return nil
}

// eraseReplyActor republishes the erased author's live reply notices without their id.
func (c *comments) eraseReplyActor(ctx context.Context, tx pgx.Tx, actorID string) error {
	if c.rt.notifier == nil {
		return nil
	}
	rows, err := tx.Query(ctx, `SELECT n.recipient,n.source_id,reply.id::text,reply.reply_to_id::text,reply.content_kind,reply.content_id,reply.content_version_id
FROM `+c.noticeTable()+` n
JOIN `+c.s.t.comments+` reply ON reply.tenant_id=n.tenant_id AND reply.id=n.comment_id
WHERE n.tenant_id=$1 AND n.kind='comment.reply' AND NOT n.withdrawn AND reply.user_id=$2`, c.s.tenant, actorID)
	if err != nil {
		return err
	}
	type replyNotice struct {
		recipient string
		sourceID  string
		notice    commentNotice
	}
	notices, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (replyNotice, error) {
		var out replyNotice
		n := &out.notice
		n.TenantID = c.s.tenant
		err := row.Scan(&out.recipient, &out.sourceID, &n.CommentID, &n.ReplyToID, &n.ContentKind, &n.ContentID, &n.ContentVersionID)
		return out, err
	})
	if err != nil {
		return err
	}
	for _, reply := range notices {
		if err := c.publishNotice(ctx, tx, reply.recipient, "comment.reply", reply.sourceID, reply.notice); err != nil {
			return err
		}
	}
	return nil
}

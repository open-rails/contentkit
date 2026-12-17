package contentstore

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/contentkit/access"
	content "github.com/open-rails/contentkit/content"
	"github.com/open-rails/contentkit/contentref"
	"github.com/open-rails/contentkit/internal/httpapi"
	"github.com/open-rails/contentkit/internal/resolve"
	"github.com/open-rails/contentkit/internal/versionid"
	"github.com/open-rails/contentkit/kinds"
)

// comments is the threaded comment module over a content key. Threading is
// two-level: a list returns top-level comments with a reply_count, and replies
// (one level deep) are fetched lazily per comment. Split like/dislike counters
// live on the row and are bumped via reactions.applyTx. Soft-delete tombstones
// a row so a thread stays navigable.
type comments struct {
	rt *Runtime
	s  *store
}

func newComments(rt *Runtime) *comments {
	return &comments{rt: rt, s: rt.store}
}

// commentTombstone is the body shown for a soft-deleted comment.
const commentTombstone = "[deleted]"

// deletedAuthorName is the sentinel anon_name written when an account is
// erased or masked during recovery. Guests cannot claim it and moderation
// cannot filter by it as a single guest author.
const deletedAuthorName = "<Deleted>"

// uuidRe validates an id before it reaches a uuid column, so a malformed id
// is a clean 404/400 instead of a cast error. Letter case does not change the
// row it names, so text keys (a comment's reactions) take the row's id::text.
var uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// create gates on the content opening for actor (commentsLocked) and comment
// bans, sanitizes and screens the body and inserts. A reply must target a published top-level comment on the
// same reference; replies are one level deep. A held comment is stored
// author-only and counted only once a reviewer approves it.
func (c *comments) create(ctx context.Context, actor access.Actor, target contentref.ContentRef, in content.CommentInput) (content.Comment, error) {
	if !actor.Anonymous && !actor.Member() {
		return content.Comment{}, errForbidden
	}
	ref, res, err := c.rt.resolveTarget(ctx, target, actor, false)
	if err == nil {
		err = c.rt.commentsLocked(ref, res)
	}
	if err == nil {
		err = commentsOpen(res)
	}
	if err != nil {
		return content.Comment{}, err
	}
	key := ref.Key()
	if in.Language != "" && !slices.Contains(c.rt.cfg.Languages, in.Language) {
		return content.Comment{}, badRequest("language %q is not one of the site's", in.Language)
	}
	if err := c.rt.checkIPBan(ctx, actor); err != nil {
		return content.Comment{}, err
	}

	loggedIn := actor.Member()
	var userID, anonName any
	if loggedIn {
		if err := c.rt.checkCommentBan(ctx, actor.AccountID, res); err != nil {
			return content.Comment{}, err
		}
		userID = actor.AccountID
	} else {
		name := strings.TrimSpace(in.AnonName)
		if name == "" {
			return content.Comment{}, badRequest("anon_name is required for an anonymous comment")
		}
		if strings.EqualFold(name, deletedAuthorName) {
			return content.Comment{}, badRequest("anon_name %q is reserved", deletedAuthorName)
		}
		if utf8.RuneCountInString(name) > 60 {
			return content.Comment{}, badRequest("anon_name is at most 60 characters")
		}
		name, err = c.rt.rules.apply(ctx, name)
		if err != nil {
			return content.Comment{}, err
		}
		if strings.EqualFold(strings.TrimSpace(name), deletedAuthorName) {
			return content.Comment{}, badRequest("anon_name %q is reserved", deletedAuthorName)
		}
		anonName = name
	}

	clean, err := c.cleanBody(ctx, in.Body)
	if err != nil {
		return content.Comment{}, err
	}
	// Spent once the comment passed every local refusal, before screening.
	if err := c.rt.limit(ctx, content.ActionComment, actor); err != nil {
		return content.Comment{}, err
	}
	sc, err := c.rt.screen(ctx, content.ModerationInput{Actor: actor, Ref: ref, Kind: content.KindComment, Text: clean})
	if err != nil {
		return content.Comment{}, err
	}

	tx, err := c.s.beginMutation(ctx)
	if err != nil {
		return content.Comment{}, err
	}
	defer tx.Rollback(ctx)
	if err := c.rt.guardErasedSubject(ctx, tx, viewerID(actor)); err != nil {
		return content.Comment{}, err
	}

	var replyTo any
	if in.ReplyToID != "" {
		if !uuidRe.MatchString(in.ReplyToID) {
			return content.Comment{}, badRequest("invalid reply_to_id")
		}
		var target contentref.ContentKey
		var targetReply *string
		var targetDeleted *time.Time
		var targetState, targetLanguage string
		var targetHidden bool
		if err := c.lockThread(ctx, tx, in.ReplyToID); err != nil {
			return content.Comment{}, err
		}
		row := tx.QueryRow(ctx, `SELECT id::text, `+keyCols+`, reply_to_id::text, deleted_at, moderation, language, author_hidden FROM `+c.s.t.comments+` WHERE tenant_id = $2 AND id = $1 FOR UPDATE`, in.ReplyToID, c.s.tenant)
		if err := row.Scan(&in.ReplyToID, &target.TenantID, &target.ContentKind, &target.ContentID, versionid.Into(&target.ContentVersionID), &targetReply, &targetDeleted, &targetState, &targetLanguage, &targetHidden); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return content.Comment{}, badRequest("comment to reply to not found")
			}
			return content.Comment{}, err
		}
		if target != key || targetState != content.ModerationApproved || targetHidden { // exactly one published target
			return content.Comment{}, badRequest("comment to reply to not found")
		}
		if targetDeleted != nil {
			return content.Comment{}, badRequest("cannot reply to a deleted comment")
		}
		if targetReply != nil { // single level: replies attach to a top-level comment
			return content.Comment{}, badRequest("cannot reply to a reply")
		}
		if in.Language != "" && in.Language != targetLanguage {
			return content.Comment{}, badRequest("a reply joins its comment's language")
		}
		replyTo, in.Language = in.ReplyToID, targetLanguage
	}

	var hidden bool
	if loggedIn {
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM `+c.rt.hiddenAuthorsTable()+` WHERE tenant_id=$1 AND actor_id=$2)`, c.s.tenant, userID).Scan(&hidden); err != nil {
			return content.Comment{}, err
		}
		if c.rt.duplicateWindow > 0 {
			var duplicate bool
			where, args, next := keyWhere(key, 1)
			args = append(args, userID)
			where += fmt.Sprintf(" AND user_id=$%d", next)
			next++
			if replyTo == nil {
				where += " AND reply_to_id IS NULL"
			} else {
				args = append(args, replyTo)
				where += fmt.Sprintf(" AND reply_to_id=$%d::uuid", next)
				next++
			}
			args = append(args, in.Language, clean, c.rt.duplicateWindow.Seconds())
			where += fmt.Sprintf(" AND language=$%d AND body=$%d AND deleted_at IS NULL AND created_at >= clock_timestamp() - $%d::double precision * interval '1 second'", next, next+1, next+2)
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM `+c.s.t.comments+` WHERE `+where+`)`, args...).Scan(&duplicate); err != nil {
				return content.Comment{}, err
			}
			if duplicate {
				return content.Comment{}, errDuplicateComment
			}
		}
	}

	out := content.Comment{ReplyToID: in.ReplyToID, Body: clean, Language: in.Language}
	row := tx.QueryRow(ctx, `INSERT INTO `+c.s.t.comments+` (`+keyCols+`, reply_to_id, user_id, anon_name, body, moderation, moderation_reason, moderation_verdict, id, language, author_hidden)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14) RETURNING id::text, created_at, updated_at`,
		append(keyArgs(key), replyTo, userID, anonName, clean, sc.state, sc.reason, sc.meta, contentref.NewID(), in.Language, hidden)...)
	if err := row.Scan(&out.ID, &out.CreatedAt, &out.UpdatedAt); err != nil {
		return content.Comment{}, err
	}
	if sc.state == content.ModerationApproved && !hidden {
		var replyID *string
		if replyTo != nil {
			replyID = &in.ReplyToID
		}
		if err := c.count(ctx, tx, replyID, key, 1); err != nil {
			return content.Comment{}, err
		}
		if replyTo != nil {
			if err := c.notifyReply(ctx, tx, out.ID); err != nil {
				return content.Comment{}, err
			}
		}
	} else if sc.state != content.ModerationApproved {
		out.Moderation, out.ModerationReason = sc.state, deref(sc.reason)
	}
	if err := tx.Commit(ctx); err != nil {
		return content.Comment{}, err
	}
	if loggedIn {
		out.UserID = actor.AccountID
	} else {
		out.AnonName, _ = anonName.(string)
	}
	return c.present(ctx, actor, out, false), nil
}

// present attaches a written comment's author and, when withMine is set, the
// caller's reaction as a list shows it. The write has committed, so a failed
// lookup leaves them out.
func (c *comments) present(ctx context.Context, actor access.Actor, cm content.Comment, withMine bool) content.Comment {
	list := []content.Comment{cm}
	var ids []string
	if cm.UserID != "" {
		ids = []string{cm.UserID}
	}
	c.enrichAuthors(ctx, list, ids)
	if withMine {
		if err := c.attachMine(ctx, actor, list); err != nil {
			c.rt.log.WarnContext(ctx, "content: comment reaction lookup failed", "err", err.Error())
		}
	}
	return list[0]
}

// cleanBody trims and sanitizes a comment body; empty after either is a 400,
// longer than Options.CommentMaxLength (as written) a 422 comment_too_long.
func (c *comments) cleanBody(ctx context.Context, raw string) (string, error) {
	body := strings.TrimSpace(raw)
	if body == "" {
		return "", badRequest("body is required")
	}
	if utf8.RuneCountInString(body) > c.rt.commentMax {
		return "", &content.TooLongError{Max: c.rt.commentMax}
	}
	clean, err := c.rt.processor.ProcessText(ctx, body)
	if err != nil {
		return "", err
	}
	if clean = strings.TrimSpace(clean); clean == "" {
		return "", badRequest("body is required")
	}
	return c.rt.rules.apply(ctx, clean)
}

const commentCols = `id::text, reply_to_id::text, user_id, anon_name, body, likes, dislikes, reply_count, deleted_at, deleted_by_author, created_at, updated_at, moderation, coalesce(moderation_reason, ''), language`

// scanComment reads one commentCols row; state/reason are surfaced only when
// the comment is not approved (a reader only ever receives their own).
func scanComment(row pgx.Row, cm *content.Comment) (replyTo, userID, anonName *string, deletedAt *time.Time, deletedByAuthor bool, err error) {
	var state, reason string
	if err = row.Scan(&cm.ID, &replyTo, &userID, &anonName, &cm.Body, &cm.Likes, &cm.Dislikes, &cm.ReplyCount, &deletedAt, &deletedByAuthor, &cm.CreatedAt, &cm.UpdatedAt, &state, &reason, &cm.Language); err != nil {
		return
	}
	if state != content.ModerationApproved {
		cm.Moderation, cm.ModerationReason = state, reason
	}
	return
}

// threadWhere is shared by the top-level page and its authoritative count.
// A tombstone remains only while it still holds replies; the author's
// unpublished rows remain in both. Omitting the language predicate when
// language is empty and using keyWhere lets content_comments_toplevel_idx do
// index-ordered scans.
func threadWhere(k contentref.ContentKey, viewer, language string) (string, []any, int) {
	where, args, next := keyWhere(k, 1)
	args = append(args, viewer)
	where += " AND reply_to_id IS NULL AND (deleted_at IS NULL OR reply_count > 0) AND " + visiblePred(next)
	next++
	if language != "" {
		args = append(args, language)
		where += fmt.Sprintf(" AND language = $%d", next)
		next++
	}
	return where, args, next
}

// threadCount reads a canonical target already admitted by the caller. It
// must only be used when that target's comments are visible to the actor.
func (c *comments) threadCount(ctx context.Context, actor access.Actor, ref contentref.ContentRef, language string) (int, error) {
	var n int
	where, args, _ := threadWhere(ref.Key(), viewerID(actor), language)
	err := c.s.readPool.QueryRow(ctx, `SELECT count(*) FROM `+c.s.t.comments+` WHERE `+where, args...).Scan(&n)
	return n, err
}

// list returns the target's published top-level comments (plus the caller's
// own held/rejected ones) in language ("" for every language), newest-first
// and paginated, each with reply_count. Requires the target be visible; on
// content the actor can't open they are withheld, like a locked body (the
// standing says why).
func (c *comments) list(ctx context.Context, actor access.Actor, target contentref.ContentRef, language, sort string, limit, offset int) ([]content.Comment, error) {
	ref, res, err := c.rt.resolveTarget(ctx, target, actor, false)
	if err != nil || res.Comments == content.CommentsHidden || !c.rt.shows(ref, res, kinds.ShowComments) {
		return []content.Comment{}, err
	}
	where, args, next := threadWhere(ref.Key(), viewerID(actor), language)
	args = append(args, limit, offset)
	rows, err := c.s.readPool.Query(ctx, fmt.Sprintf(`SELECT %s FROM %s
		WHERE %s
		%s
		LIMIT $%d OFFSET $%d`, commentCols, c.s.t.comments, where, orderBy(sort, "likes", "dislikes", "created_at", "id"), next, next+1), args...)
	if err != nil {
		return nil, err
	}
	return c.hydrate(ctx, actor, rows)
}

// replies returns a comment's direct published replies (plus the caller's
// own), oldest-first + paginated. Gated on the target content's visibility
// and, like list, withheld where the actor can't open it.
func (c *comments) replies(ctx context.Context, actor access.Actor, replyToID string, limit, offset int) ([]content.Comment, error) {
	if !uuidRe.MatchString(replyToID) {
		return nil, ErrNotFound
	}
	ref, err := c.refOf(ctx, c.s.readPool, replyToID)
	if err != nil {
		return nil, err
	}
	if _, res, err := c.rt.resolveTarget(ctx, ref, actor, false); err != nil || res.Comments == content.CommentsHidden || !c.rt.shows(ref, res, kinds.ShowComments) {
		return []content.Comment{}, err
	}
	rows, err := c.s.readPool.Query(ctx, `SELECT `+commentCols+` FROM `+c.s.t.comments+`
		WHERE tenant_id = $5 AND reply_to_id = $1 AND `+visiblePred(2)+` ORDER BY created_at ASC NULLS LAST, id ASC LIMIT $3 OFFSET $4`, replyToID, viewerID(actor), limit, offset, c.s.tenant)
	if err != nil {
		return nil, err
	}
	return c.hydrate(ctx, actor, rows)
}

// refOf returns the reference a comment of this tenant belongs to.
func (c *comments) refOf(ctx context.Context, q querier, cid string) (contentref.ContentRef, error) {
	var k contentref.ContentKey
	err := q.QueryRow(ctx, `SELECT `+keyCols+` FROM `+c.s.t.comments+` WHERE id = $1 AND tenant_id = $2`, cid, c.s.tenant).
		Scan(&k.TenantID, &k.ContentKind, &k.ContentID, versionid.Into(&k.ContentVersionID))
	if errors.Is(err, pgx.ErrNoRows) {
		return contentref.ContentRef{}, ErrNotFound
	}
	return k.Ref(), err
}

// latestCursor encodes a continuation position for GET /v1/comments/latest
// without exposing hidden comments' UUIDs or timestamps. When skip is 0 it
// matches timeCursor; when trailing or all rows on a page were filtered out it
// anchors at the last visible comment (or the start of the feed as "::<skip>").
func latestCursor(at *time.Time, id string, skip int) string {
	if skip > maxCommentOffset {
		return ""
	}
	if id == "" {
		if skip <= 0 {
			return ""
		}
		return "::" + strconv.Itoa(skip)
	}
	base := timeCursor(at, id)
	if skip <= 0 {
		return base
	}
	return base + ":" + strconv.Itoa(skip)
}

func parseSkipOffset(raw string) (int, error) {
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > maxCommentOffset || strconv.Itoa(n) != raw {
		return 0, badRequest("invalid cursor")
	}
	return n, nil
}

// parseLatestCursor decodes latestCursor; "" starts from the beginning.
func parseLatestCursor(cursor string) (*time.Time, string, int, error) {
	if cursor == "" {
		return nil, "", 0, nil
	}
	if rest, ok := strings.CutPrefix(cursor, "::"); ok {
		skip, err := parseSkipOffset(rest)
		if err != nil {
			return nil, "", 0, err
		}
		return nil, "", skip, nil
	}
	parts := strings.Split(cursor, ":")
	switch len(parts) {
	case 2:
		at, id, err := parseTimeCursor(cursor)
		return at, id, 0, err
	case 3:
		at, id, err := parseTimeCursor(parts[0] + ":" + parts[1])
		if err != nil {
			return nil, "", 0, err
		}
		skip, err := parseSkipOffset(parts[2])
		if err != nil {
			return nil, "", 0, err
		}
		return at, id, skip, nil
	default:
		return nil, "", 0, badRequest("invalid cursor")
	}
}

// latest pages the newest published comments across all content of the
// tenant (tombstones excluded) after cursor: dated ones newest first, then
// those of unknown time. It reads limit of them, by index from the cursor,
// and keeps those whose target the resolver shows this actor and it can open,
// so a page may be short or empty; Next continues past the read window without
// disclosing filtered-out comment ids or timestamps, and is empty once none is
// left. The page's distinct references are resolved in one resolver call.
func (c *comments) latest(ctx context.Context, actor access.Actor, language, cursor string, limit int) (content.FeedPage, error) {
	page := content.FeedPage{Items: []content.FeedItem{}}
	after, afterID, skip, err := parseLatestCursor(cursor)
	if err != nil {
		return page, err
	}
	// content_comments_latest_idx (content_comments_latest_language_idx with a
	// language) holds exactly these rows in this order, so each branch reads at
	// most limit+1+skip entries. The order names c.id: a bare id is the text
	// output column.
	fromBase := `SELECT ` + commentCols + `, content_kind, content_id, content_version_id FROM ` + c.s.t.comments + ` c
		WHERE tenant_id = $1 AND deleted_at IS NULL AND moderation = 'approved' AND NOT author_hidden`
	var args []any
	var query string
	if afterID != "" && after == nil {
		args = []any{c.s.tenant, limit + 1, skip, afterID}
		from := fromBase
		if language != "" {
			args = append(args, language)
			from += fmt.Sprintf(` AND language = $%d`, len(args))
		}
		query = from + ` AND created_at IS NULL AND id < $4::uuid ORDER BY c.created_at DESC NULLS LAST, c.id DESC LIMIT $2 OFFSET $3`
	} else {
		args = []any{c.s.tenant, limit + 1 + skip, limit + 1, skip}
		from := fromBase
		if language != "" {
			args = append(args, language)
			from += fmt.Sprintf(` AND language = $%d`, len(args))
		}
		const innerOrder = ` ORDER BY c.created_at DESC NULLS LAST, c.id DESC LIMIT $2`
		dated := from + ` AND created_at IS NOT NULL`
		if after != nil {
			args = append(args, *after, afterID)
			dated += fmt.Sprintf(` AND (created_at, id) < ($%d, $%d::uuid)`, len(args)-1, len(args))
		}
		query = `SELECT * FROM ((` + dated + innerOrder + `) UNION ALL (` + from + ` AND created_at IS NULL` + innerOrder + `)) latest
		ORDER BY created_at DESC NULLS LAST, id::uuid DESC LIMIT $3 OFFSET $4`
	}
	rows, err := c.s.readPool.Query(ctx, query, args...)
	if err != nil {
		return page, err
	}
	defer rows.Close()

	var items []content.FeedItem
	for rows.Next() {
		var it content.FeedItem
		var replyTo, userID, anonName *string
		var deletedAt *time.Time
		var deletedByAuthor bool
		var kind, id, version, state, reason string
		if err := rows.Scan(&it.ID, &replyTo, &userID, &anonName, &it.Body, &it.Likes, &it.Dislikes, &it.ReplyCount, &deletedAt, &deletedByAuthor, &it.CreatedAt, &it.UpdatedAt, &state, &reason, &it.Language, &kind, &id, versionid.Into(&version)); err != nil {
			return page, err
		}
		it.ContentRef = contentref.NewVersion(c.s.tenant, kind, id, version)
		it.ReplyToID, it.UserID, it.AnonName = deref(replyTo), deref(userID), deref(anonName)
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return page, err
	}
	hasMore := len(items) > limit
	if hasMore {
		items = items[:limit]
	}

	var refs []contentref.ContentRef
	seen := map[contentref.ContentKey]bool{}
	for _, it := range items {
		if ref := it.ContentRef; !seen[ref.Key()] && c.rt.routable(ref) {
			seen[ref.Key()] = true
			refs = append(refs, ref)
		}
	}
	visible := map[contentref.ContentKey]bool{}
	if len(refs) > 0 {
		res, err := c.rt.resolver.Resolve(ctx, refs, actor)
		if err != nil {
			return page, err
		}
		for _, ref := range refs {
			_, err := c.rt.admit(ref, res, false)
			visible[ref.Key()] = err == nil && res[ref.Key()].Comments != content.CommentsHidden && c.rt.shows(ref, res[ref.Key()], kinds.ShowComments)
		}
	}
	kept := items[:0]
	var flat []content.Comment
	lastVisibleIdx := -1
	for i, it := range items {
		if visible[it.ContentRef.Key()] {
			kept = append(kept, it)
			flat = append(flat, it.Comment)
			lastVisibleIdx = i
		}
	}
	if hasMore {
		if lastVisibleIdx >= 0 {
			last := kept[len(kept)-1]
			page.Next = latestCursor(last.CreatedAt, last.ID, len(items)-1-lastVisibleIdx)
		} else {
			page.Next = latestCursor(after, afterID, skip+len(items))
		}
	}
	if len(kept) == 0 {
		return page, nil
	}
	var authorIDs []string
	for i := range flat {
		if flat[i].UserID != "" {
			authorIDs = append(authorIDs, flat[i].UserID)
		}
	}
	c.enrichAuthors(ctx, flat, authorIDs)
	if err := c.attachMine(ctx, actor, flat); err != nil {
		return page, err
	}
	for i := range kept {
		kept[i].Comment = flat[i]
	}
	page.Items = kept
	return page, nil
}

// adminCommentFilter narrows adminList by content kind, target, author, status,
// or text query.
type adminCommentFilter struct {
	contentKind string
	contentID   string
	author      string
	anonName    string
	status      string
	query       string
}

func validAdminCommentStatus(s string) bool {
	switch s {
	case "", "published", "held", "rejected", "deleted":
		return true
	}
	return false
}

// adminList returns comments newest-first for moderation, soft-deleted, held
// and rejected ones included with their real bodies, optionally narrowed by f.
func (c *comments) adminList(ctx context.Context, f adminCommentFilter, limit, offset int) ([]content.AdminComment, error) {
	if !textValue(f.anonName) {
		return nil, badRequest("invalid anon_name")
	}
	if strings.EqualFold(strings.TrimSpace(f.anonName), deletedAuthorName) {
		return nil, badRequest("anon_name %q represents erased accounts and cannot be filtered as a guest", deletedAuthorName)
	}
	if !textValue(f.query) {
		return nil, badRequest("invalid q")
	}
	if !textValue(f.contentID) {
		return nil, badRequest("invalid content_id")
	}
	if !validAdminCommentStatus(f.status) {
		return nil, badRequest("status must be published, held, rejected or deleted")
	}
	where, args := "", []any{c.s.tenant, limit, offset}
	if f.contentKind != "" {
		args = append(args, f.contentKind)
		where += fmt.Sprintf(` AND content_kind = $%d`, len(args))
	}
	if f.contentID != "" {
		args = append(args, strings.ToLower(f.contentID))
		where += fmt.Sprintf(` AND content_id = $%d`, len(args))
	}
	if f.author != "" {
		args = append(args, f.author)
		where += fmt.Sprintf(` AND user_id = $%d`, len(args))
	}
	if f.anonName != "" {
		args = append(args, f.anonName)
		where += fmt.Sprintf(` AND user_id IS NULL AND lower(anon_name) = lower($%d)`, len(args))
	}
	if f.query != "" {
		args = append(args, f.query)
		where += fmt.Sprintf(` AND strpos(lower(body), lower($%d)) > 0`, len(args))
	}
	switch f.status {
	case "deleted":
		where += ` AND deleted_at IS NOT NULL`
	case "published":
		where += ` AND deleted_at IS NULL AND moderation = '` + content.ModerationApproved + `'`
	case "held":
		where += ` AND deleted_at IS NULL AND moderation = '` + content.ModerationHeld + `'`
	case "rejected":
		where += ` AND deleted_at IS NULL AND moderation = '` + content.ModerationRejected + `'`
	}
	rows, err := c.s.pool.Query(ctx, `SELECT `+commentCols+`, content_kind, content_id, content_version_id, author_hidden, coalesce(deleted_by, ''), coalesce(restored_by, ''), restored_at
		FROM `+c.s.t.comments+` WHERE tenant_id = $1`+where+`
		ORDER BY created_at DESC NULLS LAST, id DESC LIMIT $2 OFFSET $3`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []content.AdminComment
	var authorIDs []string
	for rows.Next() {
		var it content.AdminComment
		var replyTo, userID, anonName *string
		var deletedByAuthor bool
		var kindCol, id, version, state, reason string
		if err := rows.Scan(&it.ID, &replyTo, &userID, &anonName, &it.Body, &it.Likes, &it.Dislikes, &it.ReplyCount, &it.DeletedAt, &deletedByAuthor, &it.CreatedAt, &it.UpdatedAt, &state, &reason, &it.Language, &kindCol, &id, versionid.Into(&version), &it.AuthorHidden, &it.DeletedBy, &it.RestoredBy, &it.RestoredAt); err != nil {
			return nil, err
		}
		it.Moderation, it.ModerationReason = state, reason
		it.ContentRef = contentref.NewVersion(c.s.tenant, kindCol, id, version)
		it.ReplyToID, it.UserID, it.AnonName = deref(replyTo), deref(userID), deref(anonName)
		if it.UserID != "" {
			authorIDs = append(authorIDs, it.UserID)
		}
		it.Deleted = it.DeletedAt != nil
		if it.Deleted {
			it.DeletedByAuthor = deletedByAuthor
			it.Restorable = !deletedByAuthor
		}
		out = append(out, it)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return []content.AdminComment{}, nil
	}
	// Moderators see deleted comments' authors too.
	users := c.rt.authors(ctx, authorIDs)
	for i := range out {
		if u, ok := users[out[i].UserID]; ok && out[i].UserID != "" {
			out[i].Author = &u
		}
	}
	return out, nil
}

// restore un-deletes a moderator-deleted tombstoned comment (moderator-only),
// re-incrementing the replied-to comment's reply_count / the reference's
// comment_count when it is a published comment. Author-deleted comments are
// refused with ErrAuthorDeleted.
func (c *comments) restore(ctx context.Context, actor access.Actor, cid string) error {
	if !uuidRe.MatchString(cid) {
		return ErrNotFound
	}
	tx, err := c.s.beginMutation(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := c.rt.lockErasureSubject(ctx, tx, actor.ID); err != nil {
		return err
	}
	by, err := c.rt.provenance(ctx, tx, actor.ID)
	if err != nil {
		return err
	}
	if err := c.lockThread(ctx, tx, cid); err != nil {
		return err
	}
	var deletedAt *time.Time
	var deletedByAuthor bool
	err = tx.QueryRow(ctx, `SELECT deleted_at, deleted_by_author FROM `+c.s.t.comments+` WHERE id = $1 AND tenant_id = $2 FOR UPDATE`, cid, c.s.tenant).
		Scan(&deletedAt, &deletedByAuthor)
	if errors.Is(err, pgx.ErrNoRows) || deletedAt == nil {
		return ErrNotFound // missing or not deleted
	}
	if err != nil {
		return err
	}
	if deletedByAuthor {
		return ErrAuthorDeleted
	}
	var replyTo *string
	var k contentref.ContentKey
	var state string
	var hidden bool
	err = tx.QueryRow(ctx, `UPDATE `+c.s.t.comments+`
		SET deleted_at = NULL, deleted_by = NULL, deleted_by_author = false, restored_by = NULLIF($3, ''), restored_at = now(), updated_at = now()
		WHERE id = $1 AND tenant_id = $2 AND deleted_at IS NOT NULL AND NOT deleted_by_author
		RETURNING reply_to_id::text, moderation, author_hidden, `+keyCols, cid, c.s.tenant, by).
		Scan(&replyTo, &state, &hidden, &k.TenantID, &k.ContentKind, &k.ContentID, versionid.Into(&k.ContentVersionID))
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound // missing or not deleted
	}
	if err != nil {
		return err
	}
	if state == content.ModerationApproved && !hidden {
		if err := c.count(ctx, tx, replyTo, k, 1); err != nil {
			return err
		}
		if err := c.restoreNotices(ctx, tx, cid); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// hydrate scans comment rows (tombstoning soft-deleted ones), then batch-attaches
// authors + the caller's own reaction.
func (c *comments) hydrate(ctx context.Context, actor access.Actor, rows pgx.Rows) ([]content.Comment, error) {
	defer rows.Close()
	var out []content.Comment
	var authorIDs []string
	for rows.Next() {
		var cm content.Comment
		replyTo, userID, anonName, deletedAt, deletedByAuthor, err := scanComment(rows, &cm)
		if err != nil {
			return nil, err
		}
		cm.ReplyToID = deref(replyTo)
		if deletedAt != nil { // tombstone: keep the row, hide content + author
			cm.Deleted = true
			cm.DeletedByAuthor = deletedByAuthor
			cm.Restorable = !deletedByAuthor
			cm.Body = commentTombstone
		} else {
			cm.UserID, cm.AnonName = deref(userID), deref(anonName)
			if cm.UserID != "" {
				authorIDs = append(authorIDs, cm.UserID)
			}
		}
		out = append(out, cm)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	c.enrichAuthors(ctx, out, authorIDs)
	if err := c.attachMine(ctx, actor, out); err != nil {
		return nil, err
	}
	return out, nil
}

// enrichAuthors shows the non-tombstoned authors (Runtime.authors).
func (c *comments) enrichAuthors(ctx context.Context, list []content.Comment, authorIDs []string) {
	users := c.rt.authors(ctx, authorIDs)
	for i := range list {
		if list[i].Deleted || list[i].UserID == "" {
			continue
		}
		if u, ok := users[list[i].UserID]; ok {
			if u.Deleted {
				// Keep ownership in storage for account recovery, but use the
				// established anonymous-author wire shape so older clients also
				// hide the account and its profile link.
				list[i].UserID, list[i].AnonName = "", deletedAuthorName
				continue
			}
			pu := u
			list[i].Author = &pu
		}
	}
}

// attachMine sets each comment's Mine via one query over the comment kind.
func (c *comments) attachMine(ctx context.Context, actor access.Actor, list []content.Comment) error {
	if len(list) == 0 {
		return nil
	}
	userID := reactorUser(actor)
	if userID == "" {
		return nil
	}
	ids := make([]string, len(list))
	for i := range list {
		ids[i] = list[i].ID
	}
	rows, err := c.s.readPool.Query(ctx, `SELECT content_id, value FROM `+c.s.t.reactions+`
		WHERE tenant_id = $1 AND content_kind = $2 AND content_version_id IS NULL AND content_id = ANY($3) AND user_id = $4`,
		c.s.tenant, content.KindComment, ids, userID)
	if err != nil {
		return err
	}
	defer rows.Close()
	mine := make(map[string]int16, len(list))
	for rows.Next() {
		var id string
		var v int16
		if err := rows.Scan(&id, &v); err != nil {
			return err
		}
		mine[id] = v
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for i := range list {
		list[i].Mine = mine[list[i].ID]
	}
	return nil
}

// edit re-sanitizes, re-screens and updates a comment's body: the verdict on
// the new text sets its state, so a published one is withdrawn on review and
// a held one a moderator edits publishes on approval. Allowed for the owner
// or a moderator; an owner banned in the content's scope, or who can't open
// the content, may not, nor may the owner of a held or rejected comment
// (only a reviewer's approval publishes it). 404 if missing or soft-deleted.
func (c *comments) edit(ctx context.Context, actor access.Actor, cid, rawBody string) (content.Comment, error) {
	target, err := c.loadForWrite(ctx, actor, cid, false)
	if err != nil {
		return content.Comment{}, err
	}
	author := deref(target.ownerID)
	own := author != "" && author == viewerID(actor)
	if own && target.state != content.ModerationApproved {
		return content.Comment{}, errCommentModerated
	}
	if err := c.rt.checkIPBan(ctx, actor); err != nil {
		return content.Comment{}, err
	}
	res, err := resolve.One(ctx, c.rt.resolver, target.ref, actor)
	if err == nil {
		err = commentsOpen(res)
	}
	if err != nil {
		return content.Comment{}, err
	}
	if own {
		if err := c.rt.commentsLocked(target.ref, res); err != nil {
			return content.Comment{}, err
		}
		if err := c.rt.checkCommentBan(ctx, author, res); err != nil {
			return content.Comment{}, err
		}
	}
	clean, err := c.cleanBody(ctx, rawBody)
	if err != nil {
		return content.Comment{}, err
	}
	if err := c.rt.limit(ctx, content.ActionComment, actor); err != nil {
		return content.Comment{}, err
	}
	sc, err := c.rt.screen(ctx, content.ModerationInput{SubjectID: deref(target.ownerID), Actor: actor, Ref: target.ref, Kind: content.KindComment, ItemID: cid, Text: clean})
	if err != nil {
		return content.Comment{}, err
	}
	tx, err := c.s.beginMutation(ctx)
	if err != nil {
		return content.Comment{}, err
	}
	defer tx.Rollback(ctx)
	if err := c.rt.guardErasedSubject(ctx, tx, deref(target.ownerID)); err != nil {
		return content.Comment{}, err
	}
	if err := c.lockThread(ctx, tx, cid); err != nil {
		return content.Comment{}, err
	}
	var hidden bool
	var before string
	var revision int64
	var currentAuthor string
	var k contentref.ContentKey
	err = tx.QueryRow(ctx, `SELECT moderation, moderation_revision, author_hidden, coalesce(user_id, ''), `+keyCols+` FROM `+c.s.t.comments+` WHERE id = $1 AND tenant_id = $2 AND deleted_at IS NULL FOR UPDATE`, cid, c.s.tenant).
		Scan(&before, &revision, &hidden, &currentAuthor, &k.TenantID, &k.ContentKind, &k.ContentID, versionid.Into(&k.ContentVersionID))
	if errors.Is(err, pgx.ErrNoRows) {
		return content.Comment{}, ErrNotFound
	}
	if err != nil {
		return content.Comment{}, err
	}
	if currentAuthor != author || k != target.ref.Key() {
		return content.Comment{}, ErrForbidden
	}
	if revision != target.revision {
		return content.Comment{}, errContentChanged
	}
	var cm content.Comment
	replyTo, userID, anonName, _, _, err := scanComment(tx.QueryRow(ctx, `UPDATE `+c.s.t.comments+`
		SET body = $2, moderation_revision = moderation_revision + 1, moderated_by = NULL, moderated_at = NULL, moderation = $3, moderation_reason = $4, moderation_verdict = $5, updated_at = now()
		WHERE tenant_id = $6 AND id = $1 RETURNING `+commentCols, cid, clean, sc.state, sc.reason, sc.meta, c.s.tenant), &cm)
	if err != nil {
		return content.Comment{}, err
	}
	if delta := b2i(sc.state == content.ModerationApproved && !hidden) - b2i(before == content.ModerationApproved && !hidden); delta != 0 {
		if err := c.count(ctx, tx, replyTo, k, delta); err != nil {
			return content.Comment{}, err
		}
	}
	if !hidden && sc.state == content.ModerationApproved && before != content.ModerationApproved {
		if err := c.restoreNotices(ctx, tx, cid); err != nil {
			return content.Comment{}, err
		}
	} else if !hidden && sc.state != content.ModerationApproved && before == content.ModerationApproved {
		if err := c.withdrawNotices(ctx, tx, cid); err != nil {
			return content.Comment{}, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return content.Comment{}, err
	}
	cm.ReplyToID, cm.UserID, cm.AnonName = deref(replyTo), deref(userID), deref(anonName)
	return c.present(ctx, actor, cm, true), nil
}

// softDelete tombstones a comment (keeps the row for thread integrity). Allowed
// for the owner or a moderator. Decrements the replied-to comment's
// reply_count / the reference's comment_count when a published comment is
// deleted.
func (c *comments) softDelete(ctx context.Context, actor access.Actor, cid string) error {
	_, err := c.deleteComment(ctx, actor, cid)
	return err
}

func (c *comments) deleteComment(ctx context.Context, actor access.Actor, cid string) (isAuthor bool, err error) {
	target, err := c.loadForWrite(ctx, actor, cid, true)
	if err != nil {
		return false, err
	}
	isAuthor = target.ownerID != nil && actor.Member() && actor.AccountID == *target.ownerID
	tx, err := c.s.beginMutation(ctx)
	if err != nil {
		return isAuthor, err
	}
	defer tx.Rollback(ctx)
	if err := c.rt.lockErasureSubject(ctx, tx, actor.ID); err != nil {
		return isAuthor, err
	}
	by, err := c.rt.provenance(ctx, tx, actor.ID)
	if err != nil {
		return isAuthor, err
	}
	if err := c.lockThread(ctx, tx, cid); err != nil {
		return isAuthor, err
	}
	wantAuthor := deref(target.ownerID)
	wantKey := target.ref.Key()
	var currentAuthor, state string
	var k contentref.ContentKey
	var replyTo *string
	var hidden, deleted bool
	err = tx.QueryRow(ctx, `WITH cur AS (
		SELECT id, coalesce(user_id, '') AS author, deleted_at, reply_to_id::text AS reply_to, moderation, author_hidden, `+keyCols+`
		FROM `+c.s.t.comments+` WHERE id = $1 AND tenant_id = $2 FOR UPDATE
	), upd AS (
		UPDATE `+c.s.t.comments+` c
		SET deleted_at = now(), deleted_by = NULLIF($8, ''), deleted_by_author = $9, updated_at = now()
		FROM cur
		WHERE c.id = cur.id AND c.tenant_id = cur.tenant_id
		  AND cur.deleted_at IS NULL
		  AND cur.author = $3
		  AND cur.tenant_id = $4 AND cur.content_kind = $5 AND cur.content_id = $6
		  AND cur.content_version_id IS NOT DISTINCT FROM $7::text
		RETURNING 1
	)
	SELECT cur.author, cur.tenant_id, cur.content_kind, cur.content_id, cur.content_version_id,
		cur.reply_to, cur.moderation, cur.author_hidden, EXISTS(SELECT 1 FROM upd)
	FROM cur`,
		cid, c.s.tenant, wantAuthor, wantKey.TenantID, wantKey.ContentKind, wantKey.ContentID, versionid.Arg(wantKey.ContentVersionID), by, isAuthor).
		Scan(&currentAuthor, &k.TenantID, &k.ContentKind, &k.ContentID, versionid.Into(&k.ContentVersionID), &replyTo, &state, &hidden, &deleted)
	if errors.Is(err, pgx.ErrNoRows) {
		return isAuthor, nil
	}
	if err != nil {
		return isAuthor, err
	}
	if currentAuthor != wantAuthor || k != wantKey {
		return isAuthor, ErrForbidden
	}
	if !deleted {
		return isAuthor, nil // already deleted
	}
	if state == content.ModerationApproved && !hidden {
		if err := c.count(ctx, tx, replyTo, k, -1); err != nil {
			return isAuthor, err
		}
	}
	if err := c.withdrawNotices(ctx, tx, cid); err != nil {
		return isAuthor, err
	}
	return isAuthor, tx.Commit(ctx)
}

// writeTarget is what loadForWrite resolves: the owner (nil for an anonymous
// comment), its moderation state and the content the comment belongs to.
type writeTarget struct {
	revision int64
	ownerID  *string
	state    string
	ref      contentref.ContentRef
}

// loadForWrite resolves a live comment and authorizes actor as its author or
// a moderator: a root:comments:moderate holder, and with group its target's
// group comment moderators (moderates), asked only then.
func (c *comments) loadForWrite(ctx context.Context, actor access.Actor, cid string, entity bool) (writeTarget, error) {
	t, err := c.loadComment(ctx, cid)
	if err != nil {
		return t, err
	}
	if t.ownerID != nil && actor.Member() && actor.AccountID == *t.ownerID {
		return t, nil
	}
	err = c.rt.requirePerm(ctx, actor, access.CommentsModerate)
	if err == nil || !entity || !errors.Is(err, errForbidden) {
		return t, err
	}
	return t, c.rt.moderates(ctx, actor, t.ref)
}

// loadComment reads a live comment's write target.
func (c *comments) loadComment(ctx context.Context, cid string) (writeTarget, error) {
	if !uuidRe.MatchString(cid) {
		return writeTarget{}, ErrNotFound
	}
	var t writeTarget
	var k contentref.ContentKey
	var deletedAt *time.Time
	row := c.s.pool.QueryRow(ctx, `SELECT user_id, `+keyCols+`, deleted_at, moderation_revision, moderation FROM `+c.s.t.comments+` WHERE id = $1 AND tenant_id = $2`, cid, c.s.tenant)
	if err := row.Scan(&t.ownerID, &k.TenantID, &k.ContentKind, &k.ContentID, versionid.Into(&k.ContentVersionID), &deletedAt, &t.revision, &t.state); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return writeTarget{}, ErrNotFound
		}
		return writeTarget{}, err
	}
	if deletedAt != nil {
		return writeTarget{}, ErrNotFound
	}
	t.ref = k.Ref()
	return t, nil
}

// reactTx writes the caller's reaction to a comment and denormalizes the split
// counter on the comment row in the same tx. Its owning content must be visible
// and open to the actor; the comment must still be published and not deleted
// when its row is locked.
func (c *comments) reactTx(ctx context.Context, actor access.Actor, userID, cid string, value int16) (content.ReactionCounts, error) {
	if !uuidRe.MatchString(cid) {
		return content.ReactionCounts{}, ErrNotFound
	}
	ref, err := c.refOf(ctx, c.s.pool, cid)
	if err != nil {
		return content.ReactionCounts{}, err
	}
	if _, res, err := c.rt.resolveTarget(ctx, ref, actor, false); err != nil || res.Comments == content.CommentsHidden || !c.rt.shows(ref, res, kinds.ShowComments) {
		return content.ReactionCounts{}, cmp.Or(err, ErrNotFound)
	}
	tx, err := c.s.beginMutation(ctx)
	if err != nil {
		return content.ReactionCounts{}, err
	}
	defer tx.Rollback(ctx)
	if err := c.rt.guardErasedSubject(ctx, tx, viewerID(actor)); err != nil {
		return content.ReactionCounts{}, err
	}
	var deletedAt *time.Time
	var state string
	var hidden bool
	// Key by the stored id: every spelling of cid is one comment, one reaction.
	if err := tx.QueryRow(ctx, `SELECT id::text, deleted_at, moderation, author_hidden FROM `+c.s.t.comments+` WHERE id = $1 AND tenant_id = $2 FOR UPDATE`, cid, c.s.tenant).Scan(&cid, &deletedAt, &state, &hidden); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return content.ReactionCounts{}, ErrNotFound
		}
		return content.ReactionCounts{}, err
	}
	if deletedAt != nil || state != content.ModerationApproved || hidden {
		return content.ReactionCounts{}, ErrNotFound
	}
	key := c.rt.Ref(content.KindComment, cid).Key()
	dLikes, dDislikes, err := c.rt.reactions.applyTx(ctx, tx, userID, key, value)
	if err != nil {
		return content.ReactionCounts{}, err
	}
	if dLikes != 0 || dDislikes != 0 {
		if _, err := tx.Exec(ctx, `UPDATE `+c.s.t.comments+` SET likes = likes + $2, dislikes = dislikes + $3, updated_at = now() WHERE tenant_id = $4 AND id = $1`, cid, dLikes, dDislikes, c.s.tenant); err != nil {
			return content.ReactionCounts{}, err
		}
	}
	if dLikes > 0 {
		if err := c.notifyLike(ctx, tx, actor, cid, ref); err != nil {
			return content.ReactionCounts{}, err
		}
	} else if value == 1 && dLikes == 0 {
		if err := c.recordHiddenLike(ctx, tx, actor, cid); err != nil {
			return content.ReactionCounts{}, err
		}
	}
	if dLikes < 0 {
		if err := c.withdrawLikeNotice(ctx, tx, viewerID(actor), cid); err != nil {
			return content.ReactionCounts{}, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return content.ReactionCounts{}, err
	}
	return c.rt.reactions.counts(ctx, c.s.pool, userID, key, true)
}

func commentRoutes() []httpapi.Route[*comments] {
	var out []httpapi.Route[*comments]
	for _, typ := range commentFavoriteTargets {
		noun := targetNoun(typ)
		withheld := ""
		if isContent(typ) {
			withheld = " Withheld (empty) where the caller can't open the content; the standing says so."
		}
		out = append(out,
			httpapi.Route[*comments]{Spec: httpapi.Spec{Method: httpapi.GET, Path: "/" + string(typ) + "/{id}/comments", Resource: "comments", Auth: httpapi.Public,
				Doc:       "The top-level comments on " + noun + " with reply counts; the caller also sees its own held and rejected ones." + withheld,
				Query:     append([]httpapi.Param{languageParam, sortParam}, httpapi.Page...),
				Responses: []httpapi.Reply{httpapi.OK([]content.Comment{})}, Errors: []string{content.CodeNotFound}},
				Serve: func(c *comments) http.HandlerFunc { return c.rt.targetHandler(typ, c.handleList) }},
			httpapi.Route[*comments]{Spec: httpapi.Spec{Method: httpapi.POST, Path: "/" + string(typ) + "/{id}/comments", Resource: "comments", Auth: httpapi.Public,
				Doc:     "Comments on " + noun + " in a language's thread, or replies to a top-level comment; a signed-out caller gives anon_name, where Config.anonymous.comments allows it. 202 when the moderator holds it.",
				Request: content.CommentInput{}, Responses: []httpapi.Reply{httpapi.Created(content.Comment{}), httpapi.Accepted(content.Comment{})},
				Errors: []string{content.CodeCommentBanned, content.CodeCommentTooLong, content.CodeCommentsClosed, content.CodeCommentsLocked, content.CodeForbidden, content.CodeModerationRejected, content.CodeDuplicateComment, content.CodeNotFound, content.CodeRateLimited, content.CodeUnauthorized}},
				Serve: func(c *comments) http.HandlerFunc { return c.handleCreate(typ) }})
	}
	return append(append(append(out, otherCommentRoutes...), commentModerationRoutes...), commentReportRoutes...)
}

var languageParam = httpapi.Text("language", "only this language's comments; every language by default")

var otherCommentRoutes = []httpapi.Route[*comments]{
	{Spec: httpapi.Spec{Method: httpapi.GET, Path: "/comments/latest", Resource: "comments", Auth: httpapi.Public,
		Doc: "The newest published comments across the tenant, with their targets: dated ones newest first, then those of unknown time. " +
			"A page holds only the comments the caller may see of the limit it read, so it may be short or empty while next continues; next is absent at the end.",
		Query:     []httpapi.Param{languageParam, httpapi.Text("cursor", "the previous page's next"), httpapi.Int("limit", "comments read: 20 by default, at most 100")},
		Responses: []httpapi.Reply{httpapi.OK(content.FeedPage{})}},
		Serve: httpapi.H((*comments).handleLatest)},
	{Spec: httpapi.Spec{Method: httpapi.GET, Path: "/comments/admin", Resource: "comments", Auth: httpapi.Staff, Perm: string(access.CommentsModerate),
		Doc: "Every comment, newest first, deleted, held and rejected ones with their real bodies.",
		Query: append([]httpapi.Param{httpapi.Text("content_kind", "only comments on this kind"),
			httpapi.Text("content_id", "only comments on this content or entity id"),
			httpapi.Text("author", "only comments by this user id"),
			httpapi.Text("anon_name", "only anonymous comments with this display name"),
			httpapi.Text("status", "only comments in this state: published, held, rejected or deleted"),
			httpapi.Text("q", "only comments whose text contains this substring (case-insensitive)")}, httpapi.Page...),
		Responses: []httpapi.Reply{httpapi.OK([]content.AdminComment{})}},
		Serve: httpapi.H((*comments).handleAdminList)},
	{Spec: httpapi.Spec{Method: httpapi.POST, Path: "/comments/{cid}/restore", Resource: "comments", Auth: httpapi.Staff, Perm: string(access.CommentsModerate),
		Doc:       "Restores a moderator-deleted comment; refuses comments deleted by their author.",
		Responses: []httpapi.Reply{httpapi.OK(content.Restored{})}, Errors: []string{content.CodeCommentAuthorDeleted, content.CodeNotFound}},
		Serve: httpapi.H((*comments).handleRestore)},
	{Spec: httpapi.Spec{Method: httpapi.GET, Path: "/comments/{cid}/replies", Resource: "comments", Auth: httpapi.Public,
		Doc:   "A comment's replies, oldest first; withheld (empty) where the caller can't open the content.",
		Query: httpapi.Page, Responses: []httpapi.Reply{httpapi.OK([]content.Comment{})}, Errors: []string{content.CodeNotFound}},
		Serve: httpapi.H((*comments).handleReplies)},
	{Spec: httpapi.Spec{Method: httpapi.PATCH, Path: "/comments/{cid}", Resource: "comments", Auth: httpapi.Editor, Perm: string(access.CommentsModerate), Reader: true,
		Doc:       "Edits a comment: its author, or a root:comments:moderate holder. 202 when the moderator holds the new text. Its author can't edit it while it is held or rejected.",
		Request:   content.CommentEdit{},
		Responses: []httpapi.Reply{httpapi.OK(content.Comment{}), httpapi.Accepted(content.Comment{})},
		Errors:    []string{content.CodeCommentBanned, content.CodeCommentModerated, content.CodeCommentTooLong, content.CodeCommentsClosed, content.CodeCommentsLocked, content.CodeConflict, content.CodeForbidden, content.CodeModerationRejected, content.CodeNotFound, content.CodeRateLimited}},
		Serve: httpapi.H((*comments).handleEdit)},
	{Spec: httpapi.Spec{Method: httpapi.DELETE, Path: "/comments/{cid}", Resource: "comments", Auth: httpapi.Editor, Perm: string(access.CommentsModerate), Reader: true,
		Doc:       "Deletes a comment, leaving a tombstone: its author, or a root:comments:moderate holder.",
		Responses: []httpapi.Reply{httpapi.NoContent}, Errors: []string{content.CodeForbidden, content.CodeNotFound}},
		Serve: httpapi.H((*comments).handleDelete)},
	commentReaction(httpapi.POST, "like", "Likes a comment.", 1),
	commentReaction(httpapi.POST, "dislike", "Dislikes a comment.", -1),
	commentReaction(httpapi.DELETE, "reaction", "Clears the caller's reaction to a comment.", 0),
}

func commentReaction(method, verb, doc string, value int16) httpapi.Route[*comments] {
	return httpapi.Route[*comments]{Spec: httpapi.Spec{Method: method, Path: "/comments/{cid}/" + verb, Resource: "comments", Auth: httpapi.User,
		Doc: doc, Responses: []httpapi.Reply{httpapi.OK(content.ReactionCounts{})}, Errors: []string{content.CodeCommentsLocked, content.CodeForbidden, content.CodeInvalidRequest, content.CodeNotFound, content.CodeRateLimited}},
		Serve: func(c *comments) http.HandlerFunc { return c.handleReact(value) }}
}

// maxCommentOffset bounds offset paging on comment lists, which reads and
// discards every skipped row.
const maxCommentOffset = 10000

// commentPage is parsePage for comment lists, refusing offsets past
// maxCommentOffset.
func commentPage(w http.ResponseWriter, req *http.Request) (limit, offset int, ok bool) {
	limit, offset = parsePage(req)
	if offset > maxCommentOffset {
		writeErr(w, badRequest("offset is at most %d", maxCommentOffset))
		return 0, 0, false
	}
	return limit, offset, true
}

func (c *comments) handleList(w http.ResponseWriter, req *http.Request, target contentref.ContentRef) {
	actor := c.rt.actor(req.Context())
	limit, offset, ok := commentPage(w, req)
	if !ok {
		return
	}
	q := req.URL.Query()
	list, err := c.list(req.Context(), actor, target, q.Get("language"), q.Get("sort"), limit, offset)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, orEmpty(list))
}

// handleAdminList serves the moderation queue (root:comments:moderate-gated).
func (c *comments) handleAdminList(w http.ResponseWriter, req *http.Request) {
	limit, offset, ok := commentPage(w, req)
	if !ok {
		return
	}
	q := req.URL.Query()
	items, err := c.adminList(req.Context(), adminCommentFilter{
		contentKind: strings.TrimSpace(q.Get("content_kind")),
		contentID:   strings.TrimSpace(q.Get("content_id")),
		author:      strings.TrimSpace(q.Get("author")),
		anonName:    strings.TrimSpace(q.Get("anon_name")),
		status:      strings.TrimSpace(q.Get("status")),
		query:       strings.TrimSpace(q.Get("q")),
	}, limit, offset)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, orEmpty(items))
}

func (c *comments) handleRestore(w http.ResponseWriter, req *http.Request) {
	actor := c.rt.actor(req.Context())
	if err := c.restore(req.Context(), actor, req.PathValue("cid")); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, content.Restored{Restored: true})
}

func (c *comments) handleLatest(w http.ResponseWriter, req *http.Request) {
	limit, _ := parsePage(req)
	q := req.URL.Query()
	page, err := c.latest(req.Context(), c.rt.actor(req.Context()), q.Get("language"), q.Get("cursor"), limit)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, page)
}

func (c *comments) handleReplies(w http.ResponseWriter, req *http.Request) {
	actor := c.rt.actor(req.Context())
	limit, offset, ok := commentPage(w, req)
	if !ok {
		return
	}
	list, err := c.replies(req.Context(), actor, req.PathValue("cid"), limit, offset)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, orEmpty(list))
}

func (c *comments) handleCreate(typ content.TargetType) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		actor := c.rt.actor(req.Context())
		err := participant(actor, c.rt.anonymous.Comments)
		if err == nil {
			err = c.rt.limit(req.Context(), actionCommentAttempt, actor)
		}
		var target contentref.ContentRef
		if err == nil {
			target, err = c.rt.target(req, typ)
		}
		var in content.CommentInput
		if err == nil {
			err = decodeJSON(req, &in)
		}
		var cm content.Comment
		if err == nil {
			cm, err = c.create(req.Context(), actor, target, in)
		}
		if err != nil {
			writeErr(w, err)
			return
		}
		status := http.StatusCreated
		if cm.Moderation == content.ModerationHeld { // stored, not published
			status = http.StatusAccepted
		}
		writeJSON(w, status, cm)
	}
}

func (c *comments) handleEdit(w http.ResponseWriter, req *http.Request) {
	actor := c.rt.actor(req.Context())
	if err := c.rt.limit(req.Context(), actionCommentAttempt, actor); err != nil {
		writeErr(w, err)
		return
	}
	var in content.CommentEdit
	if err := decodeJSON(req, &in); err != nil {
		writeErr(w, err)
		return
	}
	cm, err := c.edit(req.Context(), actor, req.PathValue("cid"), in.Body)
	if err != nil {
		writeErr(w, err)
		return
	}
	status := http.StatusOK
	if cm.Moderation == content.ModerationHeld {
		status = http.StatusAccepted
	}
	writeJSON(w, status, cm)
}

func (c *comments) handleDelete(w http.ResponseWriter, req *http.Request) {
	actor := c.rt.actor(req.Context())
	isAuthor, err := c.deleteComment(req.Context(), actor, req.PathValue("cid"))
	if err != nil {
		writeErr(w, err)
		return
	}
	if !isAuthor && !actor.Anonymous && actor.ID != "" {
		httpapi.SetActor(w, actor.ID, true)
	}
	writeJSON(w, http.StatusNoContent, nil)
}

func (c *comments) handleReact(value int16) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		actor := c.rt.actor(req.Context())
		if err := c.rt.limit(req.Context(), content.ActionCommentReaction, actor); err != nil {
			writeErr(w, err)
			return
		}
		cnt, err := c.reactTx(req.Context(), actor, reactorUser(actor), req.PathValue("cid"), value)
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, cnt)
	}
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// dedup returns the input with duplicate ids removed, preserving order.
func dedup(ids []string) []string {
	seen := make(map[string]struct{}, len(ids))
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}

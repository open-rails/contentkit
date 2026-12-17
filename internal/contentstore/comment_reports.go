package contentstore

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/open-rails/contentkit/access"
	content "github.com/open-rails/contentkit/content"
	"github.com/open-rails/contentkit/contentref"
	"github.com/open-rails/contentkit/internal/httpapi"
	"github.com/open-rails/contentkit/internal/versionid"
	"github.com/open-rails/contentkit/kinds"
)

const maxCommentReportDetails = 500

func validReportReason(r string) bool {
	switch r {
	case content.ReportReasonSpam,
		content.ReportReasonHarassment,
		content.ReportReasonIllegal,
		content.ReportReasonSpoilers,
		content.ReportReasonOther:
		return true
	}
	return false
}

func validReportStatus(s string) bool {
	switch s {
	case "", content.ReportStatusOpen, content.ReportStatusResolved, content.ReportStatusDismissed, "all":
		return true
	}
	return false
}

func validReportAction(a string) bool {
	switch a {
	case content.ReportActionDismiss, content.ReportActionHold, content.ReportActionDelete:
		return true
	}
	return false
}

// report records one signed-in viewer's report on a published comment they can
// see. One open report per reporter per comment is accepted; duplicates answer
// 409 conflict.
func (c *comments) report(ctx context.Context, actor access.Actor, cid string, in content.CommentReportInput) (content.CommentReport, error) {
	reporter := viewerID(actor)
	if actor.Anonymous || reporter == "" {
		return content.CommentReport{}, errUnauthorized
	}
	reason := strings.TrimSpace(in.Reason)
	if !validReportReason(reason) {
		return content.CommentReport{}, badRequest("reason must be spam, harassment, illegal, spoilers or other")
	}
	details := strings.TrimSpace(in.Details)
	if !textValue(details) {
		return content.CommentReport{}, badRequest("details must be valid UTF-8 without NUL")
	}
	if utf8.RuneCountInString(details) > maxCommentReportDetails {
		return content.CommentReport{}, badRequest("details are at most %d characters", maxCommentReportDetails)
	}
	t, err := c.loadComment(ctx, cid)
	if err != nil {
		return content.CommentReport{}, err
	}
	if t.state != content.ModerationApproved {
		return content.CommentReport{}, ErrNotFound
	}
	if t.ownerID != nil && *t.ownerID == reporter {
		return content.CommentReport{}, badRequest("you cannot report your own comment")
	}
	if _, res, err := c.rt.resolveTarget(ctx, t.ref, actor, false); err != nil || res.Comments == content.CommentsHidden || !c.rt.shows(t.ref, res, kinds.ShowComments) {
		return content.CommentReport{}, cmp.Or(err, ErrNotFound)
	}
	tx, err := c.s.beginMutation(ctx)
	if err != nil {
		return content.CommentReport{}, err
	}
	defer tx.Rollback(ctx)
	if err := c.rt.guardErasedSubject(ctx, tx, reporter); err != nil {
		return content.CommentReport{}, err
	}
	var rep content.CommentReport
	err = tx.QueryRow(ctx, `INSERT INTO `+c.s.t.commentReports+` (tenant_id, comment_id, reporter_id, reason, details)
		VALUES ($1, $2, $3, $4, $5)
		RETURNING id::text, comment_id::text, reason, details, status, reporter_id, created_at`,
		c.s.tenant, cid, reporter, reason, details).
		Scan(&rep.ID, &rep.CommentID, &rep.Reason, &rep.Details, &rep.Status, &rep.ReporterID, &rep.CreatedAt)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return content.CommentReport{}, httpError{status: http.StatusConflict, msg: "you have already reported this comment"}
		}
		return content.CommentReport{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return content.CommentReport{}, err
	}
	rep.Ref = t.ref
	return rep, nil
}

// listReports pages comment reports for moderation review, oldest first for
// open reports and newest first otherwise.
func (c *comments) listReports(ctx context.Context, status, cursor string, limit int) (content.CommentReportPage, error) {
	status = strings.TrimSpace(status)
	if !validReportStatus(status) {
		return content.CommentReportPage{}, badRequest("status must be open, resolved, dismissed or all")
	}
	if status == "" {
		status = content.ReportStatusOpen
	}
	if limit <= 0 {
		limit = 20
	} else if limit > 100 {
		limit = 100
	}
	after, afterID, err := parseTimeCursor(cursor)
	if err != nil {
		return content.CommentReportPage{}, err
	}
	args := []any{c.s.tenant, limit + 1}
	where := ""
	if status != "all" {
		args = append(args, status)
		where += fmt.Sprintf(` AND r.status = $%d`, len(args))
	}
	order := ` ORDER BY r.created_at ASC, r.id ASC`
	cmpOp := ">"
	if status != content.ReportStatusOpen {
		order = ` ORDER BY r.created_at DESC, r.id DESC`
		cmpOp = "<"
	}
	if after != nil {
		args = append(args, *after, afterID)
		where += fmt.Sprintf(` AND (r.created_at, r.id) %s ($%d, $%d::uuid)`, cmpOp, len(args)-1, len(args))
	}
	rows, err := c.s.pool.Query(ctx, `SELECT r.id::text, r.comment_id::text, r.reason, r.details, r.status, r.reporter_id,
		coalesce(r.resolved_by, ''), r.resolved_at, r.created_at,
		c.content_kind, c.content_id, c.content_version_id, c.body, coalesce(c.user_id, ''), coalesce(c.anon_name, ''),
		c.deleted_at IS NOT NULL, c.moderation
		FROM `+c.s.t.commentReports+` r
		JOIN `+c.s.t.comments+` c ON c.tenant_id = r.tenant_id AND c.id = r.comment_id
		WHERE r.tenant_id = $1`+where+order+` LIMIT $2`, args...)
	if err != nil {
		return content.CommentReportPage{}, err
	}
	defer rows.Close()
	page := content.CommentReportPage{Items: []content.CommentReport{}}
	var userIDs []string
	for rows.Next() {
		var rep content.CommentReport
		var kindCol, contentID, version string
		if err := rows.Scan(&rep.ID, &rep.CommentID, &rep.Reason, &rep.Details, &rep.Status, &rep.ReporterID,
			&rep.ResolvedBy, &rep.ResolvedAt, &rep.CreatedAt,
			&kindCol, &contentID, versionid.Into(&version), &rep.CommentBody, &rep.CommentAuthorID, &rep.CommentAnonName,
			&rep.CommentDeleted, &rep.CommentModeration); err != nil {
			return content.CommentReportPage{}, err
		}
		rep.Ref = contentref.NewVersion(c.s.tenant, kindCol, contentID, version)
		if rep.ReporterID != "" {
			userIDs = append(userIDs, rep.ReporterID)
		}
		if rep.CommentAuthorID != "" {
			userIDs = append(userIDs, rep.CommentAuthorID)
		}
		page.Items = append(page.Items, rep)
	}
	if err := rows.Err(); err != nil {
		return content.CommentReportPage{}, err
	}
	if len(page.Items) > limit {
		page.Items = page.Items[:limit]
		last := page.Items[len(page.Items)-1]
		at := last.CreatedAt
		page.Next = timeCursor(&at, last.ID)
	}
	if len(userIDs) > 0 {
		users := c.rt.authors(ctx, dedup(userIDs))
		for i := range page.Items {
			if u, ok := users[page.Items[i].ReporterID]; ok && page.Items[i].ReporterID != "" {
				pu := u
				page.Items[i].Reporter = &pu
			}
			if u, ok := users[page.Items[i].CommentAuthorID]; ok && page.Items[i].CommentAuthorID != "" {
				pu := u
				page.Items[i].CommentAuthor = &pu
			}
		}
	}
	return page, nil
}

// resolveReport resolves an open comment report: dismiss leaves the comment
// untouched, while hold or delete acts on the comment and resolves every open
// report on it.
func (c *comments) resolveReport(ctx context.Context, actor access.Actor, reportID, action string) (content.ResolveCommentReportOutcome, error) {
	if !uuidRe.MatchString(reportID) {
		return content.ResolveCommentReportOutcome{}, ErrNotFound
	}
	action = strings.TrimSpace(action)
	if !validReportAction(action) {
		return content.ResolveCommentReportOutcome{}, badRequest("action must be dismiss, hold or delete")
	}
	var commentID, status string
	err := c.s.pool.QueryRow(ctx, `SELECT comment_id::text, status FROM `+c.s.t.commentReports+` WHERE tenant_id = $1 AND id = $2`,
		c.s.tenant, reportID).Scan(&commentID, &status)
	if errors.Is(err, pgx.ErrNoRows) {
		return content.ResolveCommentReportOutcome{}, ErrNotFound
	}
	if err != nil {
		return content.ResolveCommentReportOutcome{}, err
	}
	if status != content.ReportStatusOpen {
		return content.ResolveCommentReportOutcome{}, ErrNotFound
	}
	switch action {
	case content.ReportActionHold:
		if err := c.hold(ctx, actor, commentID); err != nil {
			var he httpError
			if !errors.Is(err, ErrNotFound) && (!errors.As(err, &he) || he.status != http.StatusConflict) {
				return content.ResolveCommentReportOutcome{}, err
			}
		}
	case content.ReportActionDelete:
		if err := c.softDelete(ctx, actor, commentID); err != nil && !errors.Is(err, ErrNotFound) {
			return content.ResolveCommentReportOutcome{}, err
		}
	}
	tx, err := c.s.beginMutation(ctx)
	if err != nil {
		return content.ResolveCommentReportOutcome{}, err
	}
	defer tx.Rollback(ctx)
	if err := c.rt.lockErasureSubject(ctx, tx, actor.ID); err != nil {
		return content.ResolveCommentReportOutcome{}, err
	}
	by, err := c.rt.provenance(ctx, tx, actor.ID)
	if err != nil {
		return content.ResolveCommentReportOutcome{}, err
	}
	var n int64
	if action == content.ReportActionDismiss {
		tag, err := tx.Exec(ctx, `UPDATE `+c.s.t.commentReports+`
			SET status = $3, resolved_by = NULLIF($4, ''), resolved_at = now()
			WHERE tenant_id = $1 AND id = $2 AND status = 'open'`,
			c.s.tenant, reportID, content.ReportStatusDismissed, by)
		if err != nil {
			return content.ResolveCommentReportOutcome{}, err
		}
		n = tag.RowsAffected()
	} else {
		tag, err := tx.Exec(ctx, `UPDATE `+c.s.t.commentReports+`
			SET status = $3, resolved_by = NULLIF($4, ''), resolved_at = now()
			WHERE tenant_id = $1 AND comment_id = $2 AND status = 'open'`,
			c.s.tenant, commentID, content.ReportStatusResolved, by)
		if err != nil {
			return content.ResolveCommentReportOutcome{}, err
		}
		n = tag.RowsAffected()
	}
	if n == 0 {
		return content.ResolveCommentReportOutcome{}, ErrNotFound
	}
	if err := tx.Commit(ctx); err != nil {
		return content.ResolveCommentReportOutcome{}, err
	}
	return content.ResolveCommentReportOutcome{Action: action, ResolvedCount: int(n)}, nil
}

var commentReportRoutes = []httpapi.Route[*comments]{
	{Spec: httpapi.Spec{Method: httpapi.POST, Path: "/comments/{cid}/report", Resource: "comments", Auth: httpapi.User,
		Doc:       "Reports a published comment for moderator review. One open report per member per comment.",
		Request:   content.CommentReportInput{},
		Responses: []httpapi.Reply{httpapi.Created(content.CommentReport{})},
		Errors:    []string{content.CodeConflict, content.CodeInvalidRequest, content.CodeNotFound, content.CodeRateLimited}},
		Serve: httpapi.H((*comments).handleReport)},
}

var commentReportModerationRoutes = []httpapi.Route[*comments]{
	{Spec: httpapi.Spec{Method: httpapi.GET, Path: "/moderation/comment-reports", Resource: "moderation", Auth: httpapi.Staff, Perm: string(access.CommentsModerate),
		Doc: "User-submitted comment reports for moderation review (open reports oldest first).",
		Query: []httpapi.Param{
			httpapi.Text("status", "open (the default), resolved, dismissed or all"),
			httpapi.Text("cursor", "the previous page's next"),
			httpapi.Int("limit", "page size: 20 by default, at most 100"),
		},
		Responses: []httpapi.Reply{httpapi.OK(content.CommentReportPage{})}},
		Serve: httpapi.H((*comments).handleListReports)},
	{Spec: httpapi.Spec{Method: httpapi.POST, Path: "/moderation/comment-reports/{id}/resolve", Resource: "moderation", Auth: httpapi.Staff, Perm: string(access.CommentsModerate),
		Doc:       "Resolves an open comment report: dismiss leaves the comment untouched; hold or delete acts on the comment and closes all open reports on it.",
		Request:   content.ResolveCommentReportInput{},
		Responses: []httpapi.Reply{httpapi.OK(content.ResolveCommentReportOutcome{})},
		Errors:    []string{content.CodeInvalidRequest, content.CodeNotFound}},
		Serve: httpapi.H((*comments).handleResolveReport)},
}

func (c *comments) handleReport(w http.ResponseWriter, req *http.Request) {
	actor := c.rt.actor(req.Context())
	err := c.rt.limit(req.Context(), actionCommentAttempt, actor)
	var in content.CommentReportInput
	if err == nil {
		err = decodeJSON(req, &in)
	}
	var rep content.CommentReport
	if err == nil {
		rep, err = c.report(req.Context(), actor, req.PathValue("cid"), in)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, rep)
}

func (c *comments) handleListReports(w http.ResponseWriter, req *http.Request) {
	q := req.URL.Query()
	limit, _ := parsePage(req)
	page, err := c.listReports(req.Context(), q.Get("status"), q.Get("cursor"), limit)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, page)
}

func (c *comments) handleResolveReport(w http.ResponseWriter, req *http.Request) {
	actor := c.rt.actor(req.Context())
	var in content.ResolveCommentReportInput
	if err := decodeJSON(req, &in); err != nil {
		writeErr(w, err)
		return
	}
	out, err := c.resolveReport(req.Context(), actor, req.PathValue("id"), in.Action)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// Keep unused time import guarded if refactored.
var _ = time.Time{}

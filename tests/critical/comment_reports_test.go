package critical_test

import (
	"testing"

	"github.com/open-rails/authkit/authtest"
	"github.com/open-rails/authkit/iam"
	ck "github.com/open-rails/contentkit"
	"github.com/open-rails/contentkit/content"
)

func TestCommentReports(t *testing.T) {
	w := newWorld(t, func(cfg *ck.Config) { cfg.Interactions.Limits.Disabled = true })
	a := w.apps[0]
	item := publishedArticle(t, a, "Comment reports target")

	author, authorToken := w.person(t, 0)
	reporter1, reporter1Token := w.person(t, 0)
	_, reporter2Token := w.person(t, 0)
	mod, modToken := w.person(t, 0)
	authtest.GrantRole(t, w.tenant[0], a.group, iam.UserSubject(mod.ID), w.commentManager)

	c1 := postComment(t, a.client(authorToken), item.ID, "First reportable comment")

	t.Run("report_validation_and_duplicate_conflict", func(t *testing.T) {
		ctx := t.Context()
		// Anonymous callers cannot report comments.
		_, err := a.client("").PostCommentReport(ctx, c1.ID, content.CommentReportInput{Reason: content.ReportReasonSpam})
		requireError(t, err, 401, content.CodeUnauthorized)

		// Authors cannot report their own comments.
		_, err = a.client(authorToken).PostCommentReport(ctx, c1.ID, content.CommentReportInput{Reason: content.ReportReasonSpam})
		requireError(t, err, 400, content.CodeInvalidRequest)

		// Invalid reasons are refused.
		_, err = a.client(reporter1Token).PostCommentReport(ctx, c1.ID, content.CommentReportInput{Reason: "nonsense"})
		requireError(t, err, 400, content.CodeInvalidRequest)

		// Valid report succeeds and returns an open report.
		rep, err := a.client(reporter1Token).PostCommentReport(ctx, c1.ID, content.CommentReportInput{
			Reason:  content.ReportReasonSpam,
			Details: "repeated promotional links",
		})
		must(t, err)
		if rep.ID == "" || rep.CommentID != c1.ID || rep.ReporterID != reporter1.ID || rep.Reason != content.ReportReasonSpam || rep.Status != content.ReportStatusOpen {
			t.Fatalf("unexpected report: %+v", rep)
		}

		// A duplicate open report by the same member answers 409 conflict.
		_, err = a.client(reporter1Token).PostCommentReport(ctx, c1.ID, content.CommentReportInput{Reason: content.ReportReasonHarassment})
		requireError(t, err, 409, content.CodeConflict)
	})

	t.Run("list_and_resolve_dismiss_hold_delete", func(t *testing.T) {
		ctx := t.Context()
		// Non-staff callers cannot read or resolve the report queue.
		_, err := a.client(reporter1Token).GetModerationCommentReports(ctx, ck.GetModerationCommentReportsQuery{})
		requireError(t, err, 403, content.CodeForbidden)

		openPage, err := a.client(modToken).GetModerationCommentReports(ctx, ck.GetModerationCommentReportsQuery{Status: content.ReportStatusOpen})
		must(t, err)
		if len(openPage.Items) != 1 || openPage.Items[0].CommentID != c1.ID || openPage.Items[0].CommentAuthorID != author.ID || openPage.Items[0].CommentBody != c1.Body {
			t.Fatalf("unexpected open reports queue: %+v", openPage.Items)
		}
		firstReportID := openPage.Items[0].ID

		_, err = a.client(reporter1Token).PostModerationCommentReportResolve(ctx, firstReportID, content.ResolveCommentReportInput{Action: content.ReportActionDismiss})
		requireError(t, err, 403, content.CodeForbidden)

		// Invalid resolve action is refused.
		_, err = a.client(modToken).PostModerationCommentReportResolve(ctx, firstReportID, content.ResolveCommentReportInput{Action: "invalid"})
		requireError(t, err, 400, content.CodeInvalidRequest)

		// Dismiss leaves the comment visible and marks the report dismissed.
		outcome, err := a.client(modToken).PostModerationCommentReportResolve(ctx, firstReportID, content.ResolveCommentReportInput{Action: content.ReportActionDismiss})
		must(t, err)
		if outcome.Action != content.ReportActionDismiss || outcome.ResolvedCount != 1 {
			t.Fatalf("unexpected dismiss outcome: %+v", outcome)
		}
		assertCommentVisibility(t, a.client(""), item.ID, c1.ID, true)
		dismissedPage, err := a.client(modToken).GetModerationCommentReports(ctx, ck.GetModerationCommentReportsQuery{Status: content.ReportStatusDismissed})
		must(t, err)
		if len(dismissedPage.Items) != 1 || dismissedPage.Items[0].ID != firstReportID || dismissedPage.Items[0].ResolvedBy != mod.ID {
			t.Fatalf("unexpected dismissed queue: %+v", dismissedPage.Items)
		}

		// Two open reports on the same comment both resolve when moderator holds it.
		rHold1, err := a.client(reporter1Token).PostCommentReport(ctx, c1.ID, content.CommentReportInput{Reason: content.ReportReasonHarassment})
		must(t, err)
		_, err = a.client(reporter2Token).PostCommentReport(ctx, c1.ID, content.CommentReportInput{Reason: content.ReportReasonOther})
		must(t, err)
		holdOutcome, err := a.client(modToken).PostModerationCommentReportResolve(ctx, rHold1.ID, content.ResolveCommentReportInput{Action: content.ReportActionHold})
		must(t, err)
		if holdOutcome.Action != content.ReportActionHold || holdOutcome.ResolvedCount != 2 {
			t.Fatalf("unexpected hold outcome: %+v", holdOutcome)
		}
		assertCommentVisibility(t, a.client(""), item.ID, c1.ID, false)

		// Delete hides the comment and resolves the open report.
		c2 := postComment(t, a.client(authorToken), item.ID, "Second reportable comment")
		rDel, err := a.client(reporter1Token).PostCommentReport(ctx, c2.ID, content.CommentReportInput{Reason: content.ReportReasonIllegal})
		must(t, err)
		delOutcome, err := a.client(modToken).PostModerationCommentReportResolve(ctx, rDel.ID, content.ResolveCommentReportInput{Action: content.ReportActionDelete})
		must(t, err)
		if delOutcome.Action != content.ReportActionDelete || delOutcome.ResolvedCount != 1 {
			t.Fatalf("unexpected delete outcome: %+v", delOutcome)
		}
		assertCommentVisibility(t, a.client(""), item.ID, c2.ID, false)

		// Resolving an already-resolved report returns 404.
		_, err = a.client(modToken).PostModerationCommentReportResolve(ctx, rDel.ID, content.ResolveCommentReportInput{Action: content.ReportActionDismiss})
		requireError(t, err, 404, content.CodeNotFound)
	})
}

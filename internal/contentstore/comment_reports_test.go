package contentstore

import (
	"context"
	"strings"
	"testing"

	"github.com/open-rails/authkit/auth"
	"github.com/open-rails/contentkit/access"
	content "github.com/open-rails/contentkit/content"
)

func TestCommentReportValidation(t *testing.T) {
	c := &comments{s: newStore(nil, nil, "contentkit", "t1")}
	actor := access.Actor{ID: "u1", AccountID: "u1", Kind: auth.SubjectUser}

	t.Run("rejects anonymous caller", func(t *testing.T) {
		_, err := c.report(context.Background(), access.Actor{Anonymous: true}, "01900000-0000-7000-8000-000000000001", content.CommentReportInput{Reason: content.ReportReasonSpam})
		if err != errUnauthorized {
			t.Fatalf("err = %v, want errUnauthorized", err)
		}
	})

	t.Run("rejects unknown reason", func(t *testing.T) {
		_, err := c.report(context.Background(), actor, "01900000-0000-7000-8000-000000000001", content.CommentReportInput{Reason: "nonsense"})
		if err == nil || !strings.Contains(err.Error(), "reason must be") {
			t.Fatalf("expected invalid reason error, got %v", err)
		}
	})

	t.Run("rejects overly long details", func(t *testing.T) {
		_, err := c.report(context.Background(), actor, "01900000-0000-7000-8000-000000000001", content.CommentReportInput{
			Reason:  content.ReportReasonSpam,
			Details: strings.Repeat("a", maxCommentReportDetails+1),
		})
		if err == nil || !strings.Contains(err.Error(), "details are at most") {
			t.Fatalf("expected max details error, got %v", err)
		}
	})

	t.Run("rejects invalid report status filter", func(t *testing.T) {
		_, err := c.listReports(context.Background(), "bogus", "", 20)
		if err == nil || !strings.Contains(err.Error(), "status must be") {
			t.Fatalf("expected invalid status error, got %v", err)
		}
	})

	t.Run("rejects invalid resolve action", func(t *testing.T) {
		_, err := c.resolveReport(context.Background(), actor, "01900000-0000-7000-8000-000000000001", "nuke")
		if err == nil || !strings.Contains(err.Error(), "action must be") {
			t.Fatalf("expected invalid action error, got %v", err)
		}
	})

	t.Run("validates adminList status and text filters", func(t *testing.T) {
		if _, err := c.adminList(context.Background(), adminCommentFilter{status: "unknown"}, 20, 0); err == nil {
			t.Fatalf("expected error for invalid admin status")
		}
		if _, err := c.adminList(context.Background(), adminCommentFilter{query: "bad\x00query"}, 20, 0); err == nil {
			t.Fatalf("expected error for NUL in admin query")
		}
		if _, err := c.adminList(context.Background(), adminCommentFilter{contentID: "bad\x00id"}, 20, 0); err == nil {
			t.Fatalf("expected error for NUL in admin content_id")
		}
	})
}

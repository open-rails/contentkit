package critical_test

import (
	"testing"
	"time"

	"github.com/open-rails/authkit/authtest"
	"github.com/open-rails/authkit/iam"
	ck "github.com/open-rails/contentkit"
	"github.com/open-rails/contentkit/content"
)

// A comment ban an import records keeps its start as its source recorded it,
// or none: a known past start is stored as given, an unknown one stays unknown
// and lists after dated bans, and either is enforced like any ban. Only a
// holder of root:import:write states a start, never a future one.
func TestImportedCommentBanStart(t *testing.T) {
	w := newWorld(t, func(cfg *ck.Config) { cfg.Interactions.Limits.Disabled = true })
	a := w.apps[0]
	host := a.engine.Client()
	item := publishedArticle(t, a, "Imported ban starts")
	staff, staffToken := w.person(t, 0)
	authtest.GrantRole(t, w.tenant[0], a.group, iam.UserSubject(staff.ID), w.commentManager)
	loader, loaderToken := w.person(t, 0)
	authtest.GrantRole(t, w.tenant[0], a.group, iam.UserSubject(loader.ID), w.commentManager)
	authtest.GrantRole(t, w.tenant[0], a.group, iam.UserSubject(loader.ID), w.importer)
	start := time.Now().Add(-72 * time.Hour).UTC().Truncate(time.Microsecond)
	until := time.Now().Add(24 * time.Hour)
	blocked := func(t *testing.T, token string) {
		t.Helper()
		_, err := a.client(token).PostContentComments(t.Context(), item.ID, content.CommentInput{Body: "Banned since " + start.String()}, ck.PostContentCommentsQuery{})
		requireError(t, err, 403, "comment_banned")
	}

	t.Run("CK-J27-S21_an_imported_ban_keeps_its_known_start", func(t *testing.T) {
		for _, by := range []struct {
			name   string
			client *ck.Client
		}{{"host", host}, {"importer", a.client(loaderToken)}} {
			t.Run(by.name, func(t *testing.T) {
				user, token := w.person(t, 0)
				ban, err := by.client.PutGlobalCommentBan(t.Context(), user.ID, content.BanInput{Reason: "Legacy ban", Until: &until, At: &start})
				must(t, err)
				got, err := by.client.GetGlobalCommentBan(t.Context(), user.ID)
				must(t, err)
				for _, b := range []content.CommentBan{ban, got} {
					if b.BannedAt == nil || !b.BannedAt.Equal(start) || b.Expired {
						t.Fatalf("imported ban began %v, want %v: %+v", b.BannedAt, start, b)
					}
				}
				blocked(t, token)
			})
		}
	})
	t.Run("CK-J27-S21_an_imported_ban_of_unknown_start_stays_unknown", func(t *testing.T) {
		user, token := w.person(t, 0)
		ban, err := host.PutGlobalCommentBan(t.Context(), user.ID, content.BanInput{Reason: "Legacy ban without a start", StartUnknown: true})
		must(t, err)
		got, err := host.GetGlobalCommentBan(t.Context(), user.ID)
		must(t, err)
		for _, b := range []content.CommentBan{ban, got} {
			if b.BannedAt != nil || b.Expired {
				t.Fatalf("a ban of unknown start shows %v: %+v", b.BannedAt, b)
			}
		}
		blocked(t, token)
		dated, _ := w.person(t, 0)
		_, err = host.PutGlobalCommentBan(t.Context(), dated.ID, content.BanInput{Reason: "Native ban"})
		must(t, err)
		bans, err := host.GetGlobalCommentBans(t.Context(), ck.GetGlobalCommentBansQuery{Limit: 100})
		must(t, err)
		if len(bans) == 0 || bans[len(bans)-1].UserID != user.ID || bans[len(bans)-1].BannedAt != nil {
			t.Fatalf("the ban of unknown start does not list after the dated ones: %+v", bans)
		}
		// A native re-ban begins when it is made.
		again, err := host.PutGlobalCommentBan(t.Context(), user.ID, content.BanInput{Reason: "Re-banned"})
		must(t, err)
		if again.BannedAt == nil || again.BannedAt.Before(time.Now().Add(-time.Hour)) {
			t.Fatalf("a native re-ban kept the imported start: %+v", again)
		}
	})
	t.Run("CK-J27-S21_only_an_importer_states_a_start_and_never_a_future_one", func(t *testing.T) {
		user, token := w.person(t, 0)
		moderator := a.client(staffToken)
		_, err := moderator.PutGlobalCommentBan(t.Context(), user.ID, content.BanInput{Reason: "Backdated", At: &start})
		requireError(t, err, 403, "forbidden")
		_, err = moderator.PutGlobalCommentBan(t.Context(), user.ID, content.BanInput{Reason: "Undated", StartUnknown: true})
		requireError(t, err, 403, "forbidden")
		future := time.Now().Add(time.Hour)
		_, err = host.PutGlobalCommentBan(t.Context(), user.ID, content.BanInput{At: &future})
		requireError(t, err, 400, "invalid_request")
		_, err = host.PutGlobalCommentBan(t.Context(), user.ID, content.BanInput{At: &start, StartUnknown: true})
		requireError(t, err, 400, "invalid_request")
		_, err = host.GetGlobalCommentBan(t.Context(), user.ID)
		requireError(t, err, 404, "not_found")
		postComment(t, a.client(token), item.ID, "Never banned")
	})
}

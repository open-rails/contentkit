package critical_test

import (
	"testing"

	"github.com/open-rails/authkit/authtest"
	"github.com/open-rails/authkit/iam"
	ck "github.com/open-rails/contentkit"
	"github.com/open-rails/contentkit/content"
	contentstore "github.com/open-rails/contentkit/internal/contentstore"
	"github.com/open-rails/contentkit/internal/gate"
)

// Global and channel comment bans are authorized by root:comments:ban, not by
// being a person: the in-process host client and an application holding it
// manage them and are recorded as the banner. Anyone without it is refused.
func TestCommentBansByPermission(t *testing.T) {
	w := newWorld(t, func(cfg *ck.Config) { cfg.Interactions.Limits.Disabled = true })
	a := w.apps[0]
	host := a.engine.Client()
	appKey := func(name string, role iam.Role) (*ck.Client, string) {
		key, err := w.tenant[0].CreateAPIKey(t.Context(), iam.SystemIdentity(), a.group, iam.NewAPIKey{Name: name, Role: role})
		must(t, err)
		return a.client(key.Secret), authtest.Identity(t, w.tenant[0], key.Secret).Subject
	}
	banService, banServiceID := appKey("Comment ban service", w.commentManager)
	moderationService, _ := appKey("Comment moderation service", w.moderator)
	_, memberToken := w.person(t, 0)
	moderator, moderatorToken := w.person(t, 0)
	authtest.GrantRole(t, w.tenant[0], a.group, iam.UserSubject(moderator.ID), w.moderator)
	staff, staffToken := w.person(t, 0)
	authtest.GrantRole(t, w.tenant[0], a.group, iam.UserSubject(staff.ID), w.commentManager)
	staffClient := a.client(staffToken)
	type actor struct {
		name   string
		client *ck.Client
		by     string
	}
	holders := []actor{{"host", host, gate.HostSubject}, {"application", banService, banServiceID}}
	refused := []actor{{name: "member", client: a.client(memberToken)}, {name: "moderator", client: a.client(moderatorToken)}, {name: "moderation_application", client: moderationService}}
	listed := func(bans []content.CommentBan, userID string) bool {
		for _, b := range bans {
			if b.UserID == userID {
				return true
			}
		}
		return false
	}

	t.Run("CK-J20-S11_host_and_application_manage_global_bans", func(t *testing.T) {
		item := publishedArticle(t, a, "Global bans by permission")
		for _, by := range holders {
			t.Run(by.name, func(t *testing.T) {
				writer, token := w.person(t, 0)
				_, err := by.client.GetGlobalCommentBan(t.Context(), writer.ID)
				requireError(t, err, 404, "not_found")
				ban, err := by.client.PutGlobalCommentBan(t.Context(), writer.ID, content.BanInput{Reason: "Converged ban"})
				must(t, err)
				if ban.Scope != content.ScopeGlobal || ban.UserID != writer.ID || ban.Reason != "Converged ban" || ban.BannedBy != by.by {
					t.Fatalf("wrong global ban by %s: %+v", by.name, ban)
				}
				_, err = a.client(token).PostContentComments(t.Context(), item.ID, content.CommentInput{Body: "blocked globally"}, ck.PostContentCommentsQuery{})
				requireError(t, err, 403, "comment_banned")
				got, err := by.client.GetGlobalCommentBan(t.Context(), writer.ID)
				must(t, err)
				if got.Reason != ban.Reason || got.BannedBy != by.by || got.Expired {
					t.Fatalf("global ban read back wrong: %+v", got)
				}
				bans, err := by.client.GetGlobalCommentBans(t.Context(), ck.GetGlobalCommentBansQuery{})
				must(t, err)
				if !listed(bans, writer.ID) {
					t.Fatalf("global ban list omits %s: %+v", writer.ID, bans)
				}
				must(t, by.client.DeleteGlobalCommentBan(t.Context(), writer.ID))
				_, err = by.client.GetGlobalCommentBan(t.Context(), writer.ID)
				requireError(t, err, 404, "not_found")
				postComment(t, a.client(token), item.ID, "Lifted by the "+by.name)
			})
		}
	})
	t.Run("CK-J20-S11_global_bans_refuse_actors_without_the_permission", func(t *testing.T) {
		writer, _ := w.person(t, 0)
		ban, err := staffClient.PutGlobalCommentBan(t.Context(), writer.ID, content.BanInput{Reason: "Staff ban"})
		must(t, err)
		for _, by := range refused {
			t.Run(by.name, func(t *testing.T) {
				_, err := by.client.GetGlobalCommentBan(t.Context(), writer.ID)
				requireError(t, err, 403, "forbidden")
				_, err = by.client.GetGlobalCommentBans(t.Context(), ck.GetGlobalCommentBansQuery{})
				requireError(t, err, 403, "forbidden")
				_, err = by.client.PutGlobalCommentBan(t.Context(), writer.ID, content.BanInput{Reason: "Replaced"})
				requireError(t, err, 403, "forbidden")
				requireError(t, by.client.DeleteGlobalCommentBan(t.Context(), writer.ID), 403, "forbidden")
			})
		}
		got, err := staffClient.GetGlobalCommentBan(t.Context(), writer.ID)
		must(t, err)
		if got.Reason != ban.Reason || got.BannedBy != staff.ID || got.BannedAt == nil || !got.BannedAt.Equal(*ban.BannedAt) {
			t.Fatalf("a refused actor changed the ban: %+v, was %+v", got, ban)
		}
		must(t, staffClient.DeleteGlobalCommentBan(t.Context(), writer.ID))
	})
	t.Run("CK-J20-S11_a_person_cannot_ban_themself", func(t *testing.T) {
		_, err := staffClient.PutGlobalCommentBan(t.Context(), staff.ID, content.BanInput{})
		requireError(t, err, 400, "invalid_request")
	})
	t.Run("CK-J20-S12_host_and_application_manage_channel_bans", func(t *testing.T) {
		_, _, channel := ownedChannel(t, w, a, "Channel bans by permission")
		id := string(channel.ID)
		item := authoredArticle(t, a, nil, id)
		for _, by := range holders {
			t.Run(by.name, func(t *testing.T) {
				writer, token := w.person(t, 0)
				ban, err := by.client.PutChannelCommentBan(t.Context(), id, writer.ID, content.BanInput{Reason: "Channel ban"})
				must(t, err)
				if ban.Scope != contentstore.ChannelScope(id) || ban.UserID != writer.ID || ban.BannedBy != by.by {
					t.Fatalf("wrong channel ban by %s: %+v", by.name, ban)
				}
				_, err = a.client(token).PostContentComments(t.Context(), item.ID, content.CommentInput{Body: "blocked in channel"}, ck.PostContentCommentsQuery{})
				requireError(t, err, 403, "comment_banned")
				bans, err := by.client.GetChannelCommentBans(t.Context(), id, ck.GetChannelCommentBansQuery{})
				must(t, err)
				if !listed(bans, writer.ID) {
					t.Fatalf("channel ban list omits %s: %+v", writer.ID, bans)
				}
				must(t, by.client.DeleteChannelCommentBan(t.Context(), id, writer.ID))
				postComment(t, a.client(token), item.ID, "Channel ban lifted by the "+by.name)
			})
		}
	})
	t.Run("CK-J20-S12_channel_bans_refuse_actors_without_the_permission", func(t *testing.T) {
		_, _, channel := ownedChannel(t, w, a, "Channel ban refusals")
		id := string(channel.ID)
		writer, _ := w.person(t, 0)
		ban, err := staffClient.PutChannelCommentBan(t.Context(), id, writer.ID, content.BanInput{Reason: "Staff channel ban"})
		must(t, err)
		for _, by := range refused {
			t.Run(by.name, func(t *testing.T) {
				_, err := by.client.GetChannelCommentBans(t.Context(), id, ck.GetChannelCommentBansQuery{})
				requireError(t, err, 403, "forbidden")
				_, err = by.client.PutChannelCommentBan(t.Context(), id, writer.ID, content.BanInput{Reason: "Replaced"})
				requireError(t, err, 403, "forbidden")
				requireError(t, by.client.DeleteChannelCommentBan(t.Context(), id, writer.ID), 403, "forbidden")
			})
		}
		bans, err := staffClient.GetChannelCommentBans(t.Context(), id, ck.GetChannelCommentBansQuery{})
		must(t, err)
		if len(bans) != 1 || bans[0].Reason != ban.Reason || bans[0].BannedBy != staff.ID || bans[0].BannedAt == nil || !bans[0].BannedAt.Equal(*ban.BannedAt) {
			t.Fatalf("a refused actor changed the channel ban: %+v, was %+v", bans, ban)
		}
	})
}

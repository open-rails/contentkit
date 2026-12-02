package critical_test

import (
	"testing"

	"github.com/open-rails/authkit/authtest"
	"github.com/open-rails/authkit/iam"
)

// A channel's owner moderates its comments but never releases their own
// comment that a site moderator held.
func TestModeratorsDoNotReleaseTheirOwnComments(t *testing.T) {
	w := newWorld(t)
	a := w.apps[0]
	_, ownerToken, channel := ownedChannel(t, w, a, "Self-moderated channel")
	site, siteToken := w.person(t, 0)
	authtest.GrantRole(t, w.tenant[0], a.group, iam.UserSubject(site.ID), w.moderator)
	owner, moderator := a.client(ownerToken), a.client(siteToken)
	post := authoredArticle(t, a, nil, string(channel.ID))
	t.Run("CK-J20-S14_owner_cannot_release_their_held_comment", func(t *testing.T) {
		own := postComment(t, owner, post.ID, "The owner's own comment")
		must(t, moderator.PostCommentHold(t.Context(), own.ID))
		requireError(t, owner.PostCommentRelease(t.Context(), own.ID), 403, "forbidden")
		assertCommentVisibility(t, a.client(""), post.ID, own.ID, false)
		// The owner still releases others' comments; the site moderator, theirs.
		_, readerToken := w.person(t, 0)
		other := postComment(t, a.client(readerToken), post.ID, "A reader's comment")
		must(t, moderator.PostCommentHold(t.Context(), other.ID))
		must(t, owner.PostCommentRelease(t.Context(), other.ID))
		must(t, moderator.PostCommentRelease(t.Context(), own.ID))
		assertCommentVisibility(t, a.client(""), post.ID, own.ID, true)
	})
}

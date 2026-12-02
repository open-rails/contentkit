package critical_test

import (
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/authkit/authtest"
	ck "github.com/open-rails/contentkit"
	"github.com/open-rails/contentkit/content"
	"github.com/open-rails/contentkit/contentref"
	"github.com/open-rails/contentkit/entities"
	"github.com/open-rails/contentkit/importer"
	"github.com/open-rails/contentkit/kinds"
)

// An import's missing interaction, poll, entity or channel time stays
// unknown: nothing is dated by the import's clock, and every list puts an
// unknown time after every known one; it falls in no window.
func TestImportUnknownInteractionTimes(t *testing.T) {
	w := newWorld(t, func(c *ck.Config) {
		c.Interactions.Limits.Disabled = true
		c.Content.EntityKinds["tag"] = kinds.EntityKind{Route: "tags"}
	})
	a := w.apps[0]
	admin, ctx := a.engine.Client(), t.Context()
	app := a.cfg.Scope.AppID.String()
	qs := pgx.Identifier{w.schema}.Sanitize()
	base := time.Now().UTC().Truncate(time.Second)
	active := true
	at := func(ago time.Duration) *time.Time { v := base.Add(-ago); return &v }
	imported := func(t *testing.T, b importer.Batch) importer.Result {
		t.Helper()
		res, err := admin.PostImport(ctx, b)
		must(t, err)
		if len(res.Failed) != 0 {
			t.Fatalf("import refused records: %+v", res)
		}
		return res
	}
	// Unknown times list after the dated ones, by id in the list's direction.
	ascending := func(ids ...string) []string { return slices.Sorted(slices.Values(ids)) }
	unknownLast := func(ids ...string) []string {
		out := ascending(ids...)
		slices.Reverse(out)
		return out
	}
	null := func(t *testing.T, sql string, args ...any) {
		t.Helper()
		var unknown bool
		must(t, w.pool.QueryRow(ctx, sql, args...).Scan(&unknown))
		if !unknown {
			t.Fatalf("an omitted import time was filled in: %s %v", sql, args)
		}
	}

	t.Run("CK-J27-S12_comments_of_unknown_time_list_after_dated_ones", func(t *testing.T) {
		item := publishedArticle(t, a, "Imported comment times")
		on := importer.TargetRef{Content: &importer.Ref{ID: item.ID}}
		old := &importer.Ref{ExternalID: "older"}
		res := imported(t, importer.Batch{Source: "unknown-comment-times", Comments: []importer.CommentRecord{
			{ExternalID: "older", Target: on, AnonName: "Guest", Body: "Older", CreatedAt: at(3 * time.Hour)},
			{ExternalID: "newer", Target: on, AnonName: "Guest", Body: "Newer", CreatedAt: at(2 * time.Hour)},
			{ExternalID: "unknown-a", Target: on, AnonName: "Guest", Body: "Unknown A"},
			{ExternalID: "unknown-b", Target: on, AnonName: "Guest", Body: "Unknown B"},
			{ExternalID: "reply-dated", Target: on, ReplyTo: old, AnonName: "Guest", Body: "Dated reply", CreatedAt: at(time.Hour)},
			{ExternalID: "reply-unknown", Target: on, ReplyTo: old, AnonName: "Guest", Body: "Unknown reply"},
		}})
		id := func(external string) string { return res.IDs[importer.RecordComment][external] }
		older, newer, ua, ub, replyDated, replyUnknown := id("older"), id("newer"), id("unknown-a"), id("unknown-b"), id("reply-dated"), id("reply-unknown")
		for _, c := range []string{ua, ub, replyUnknown} {
			null(t, `SELECT created_at IS NULL AND updated_at IS NULL FROM `+qs+`.content_comments WHERE tenant_id=$1 AND id=$2`, app, c)
		}
		var top []string
		for offset := 0; ; offset += 2 {
			page, err := a.client("").GetContentComments(ctx, item.ID, ck.GetContentCommentsQuery{Limit: 2, Offset: offset})
			must(t, err)
			for _, c := range page {
				if (c.ID == ua || c.ID == ub) != (c.CreatedAt == nil) || c.ID == ua && c.UpdatedAt != nil {
					t.Fatalf("comment %s shows a time it does not have, or hides one it has: %+v", c.ID, c)
				}
				top = append(top, c.ID)
			}
			if len(page) < 2 {
				break
			}
		}
		if want := append([]string{newer, older}, unknownLast(ua, ub)...); !reflect.DeepEqual(top, want) {
			t.Fatalf("thread order %v, want dated newest first then unknown %v", top, want)
		}
		replies, err := a.client("").GetCommentReplies(ctx, older, ck.GetCommentRepliesQuery{Limit: 10})
		must(t, err)
		if len(replies) != 2 || replies[0].ID != replyDated || replies[1].ID != replyUnknown {
			t.Fatalf("oldest-first replies must put the unknown time last: %+v", replies)
		}
		mine := func(ids []string) []string {
			return slices.DeleteFunc(ids, func(id string) bool {
				return !slices.Contains([]string{older, newer, ua, ub, replyDated, replyUnknown}, id)
			})
		}
		want := append([]string{replyDated, newer, older}, unknownLast(ua, ub, replyUnknown)...)
		// The feed pages by cursor across dated and unknown times.
		var got []string
		for cursor, pages := "", 0; ; pages++ {
			if pages > 20 {
				t.Fatal("latest feed never ended")
			}
			feed, err := a.client("").GetCommentsLatest(ctx, ck.GetCommentsLatestQuery{Limit: 2, Cursor: cursor})
			must(t, err)
			for _, c := range feed.Items {
				got = append(got, c.ID)
			}
			if cursor = feed.Next; cursor == "" {
				break
			}
		}
		if got = mine(got); !reflect.DeepEqual(got, want) {
			t.Fatalf("latest feed %v, want %v", got, want)
		}
		listed, err := admin.GetCommentsAdmin(ctx, ck.GetCommentsAdminQuery{Limit: 50})
		must(t, err)
		got = nil
		for _, c := range listed {
			got = append(got, c.ID)
		}
		if got = mine(got); !reflect.DeepEqual(got, want) {
			t.Fatalf("staff list %v, want %v", got, want)
		}

		// The review queue pages oldest first: unknown times last, none lost
		// between pages.
		_, err = w.pool.Exec(ctx, `UPDATE `+qs+`.content_comments SET moderation='held' WHERE tenant_id=$1 AND id::text = ANY($2::text[])`, app, []string{older, ua, ub})
		must(t, err)
		var held []string
		cursor := ""
		for range 10 {
			page, err := admin.GetModerationHeld(ctx, ck.GetModerationHeldQuery{Kind: content.KindComment, Cursor: cursor, Limit: 1})
			must(t, err)
			for _, it := range page.Items {
				if it.ID != older && it.CreatedAt != nil {
					t.Fatalf("held comment %s of unknown time shows one: %+v", it.ID, it)
				}
				held = append(held, it.ID)
			}
			if cursor = page.Next; cursor == "" {
				break
			}
		}
		if want := append([]string{older}, ascending(ua, ub)...); !reflect.DeepEqual(mine(held), want) {
			t.Fatalf("held queue %v, want %v", held, want)
		}
	})

	t.Run("CK-J27-S13_favorites_of_unknown_time_page_after_dated_ones", func(t *testing.T) {
		reader, token := w.person(t, 0)
		first, second, third := publishedArticle(t, a, "Favorite two hours ago"), publishedArticle(t, a, "Favorite an hour ago"), publishedArticle(t, a, "Favorite of unknown time")
		on := func(id string) importer.TargetRef { return importer.TargetRef{Content: &importer.Ref{ID: id}} }
		imported(t, importer.Batch{Source: "unknown-favorite-times", Favorites: []importer.FavoriteRecord{
			{Target: on(first.ID), UserID: reader.ID, CreatedAt: at(2 * time.Hour)},
			{Target: on(second.ID), UserID: reader.ID, CreatedAt: at(time.Hour)},
			{Target: on(third.ID), UserID: reader.ID},
		}})
		null(t, `SELECT created_at IS NULL AND updated_at IS NULL FROM `+qs+`.content_favorites WHERE app_id=$1 AND user_id=$2 AND content_id=$3`, app, reader.ID, third.ID)
		var got []string
		cursor := ""
		for range 5 {
			page, err := a.client(token).GetMeFavorites(ctx, ck.GetMeFavoritesQuery{Cursor: cursor, Limit: 1})
			must(t, err)
			for _, x := range page.Items {
				if x.Content == nil || (x.Content.ID == third.ID) != (x.At == nil) {
					t.Fatalf("favorite shows a time it does not have, or hides one it has: %+v", x)
				}
				got = append(got, x.Content.ID)
			}
			if cursor = page.NextCursor; cursor == "" {
				break
			}
		}
		if want := []string{second.ID, first.ID, third.ID}; !reflect.DeepEqual(got, want) {
			t.Fatalf("favorites %v, want most recent first and unknown last %v", got, want)
		}
	})

	t.Run("CK-J27-S14_a_poll_of_unknown_live_time_is_live_and_outside_every_window", func(t *testing.T) {
		_, token := w.person(t, 0)
		poll := func(external string, live *time.Time) importer.PollRecord {
			return importer.PollRecord{ExternalID: external, Question: "Question " + external, Language: "en", Active: &active, LiveAt: live,
				Options: []importer.PollOptionRecord{{ExternalID: external + "-1", Label: "First"}, {ExternalID: external + "-2", Label: "Second", Position: 1}}}
		}
		dated := at(time.Hour)
		res := imported(t, importer.Batch{Source: "unknown-poll-times", Polls: []importer.PollRecord{poll("dated", dated), poll("unknown", nil)}})
		datedID, unknownID := res.IDs[importer.RecordPoll]["dated"], res.IDs[importer.RecordPoll]["unknown"]
		null(t, `SELECT live_at IS NULL AND created_at IS NULL AND updated_at IS NULL FROM `+qs+`.content_poll_questions WHERE tenant_id=$1 AND id=$2`, app, unknownID)
		ids := func(polls []content.Poll) (out []string) {
			for _, p := range polls {
				if p.ID == unknownID && p.LiveAt != nil {
					t.Fatalf("poll of unknown live time shows one: %+v", p)
				}
				if p.ID == datedID || p.ID == unknownID {
					out = append(out, p.ID)
				}
			}
			return out
		}
		live, err := a.client("").GetPolls(ctx, ck.GetPollsQuery{Language: "en"})
		must(t, err)
		if got := ids(live); !reflect.DeepEqual(got, []string{datedID, unknownID}) {
			t.Fatalf("public polls %v, want the dated then the unknown one live", got)
		}
		day, err := a.client("").GetPolls(ctx, ck.GetPollsQuery{Language: "en", Date: dated.Format("2006-01-02")})
		must(t, err)
		if got := ids(day); !reflect.DeepEqual(got, []string{datedID}) {
			t.Fatalf("a day's archive %v must hold only the dated poll", got)
		}
		for state, want := range map[string][]string{"live": {datedID, unknownID}, "scheduled": nil} {
			staff, err := admin.GetPollsAdmin(ctx, ck.GetPollsAdminQuery{Language: "en", State: state})
			must(t, err)
			if got := ids(staff); !reflect.DeepEqual(got, want) {
				t.Fatalf("staff %s polls %v, want %v", state, got, want)
			}
		}
		voted, err := a.client(token).PostPollVote(ctx, unknownID, content.PollVote{OptionID: res.IDs[importer.RecordOption]["unknown-1"]})
		must(t, err)
		if !voted.Voted || voted.TotalVotes != 1 {
			t.Fatalf("a poll live since an unknown time refused a vote: %+v", voted)
		}
	})

	t.Run("CK-J27-S15_reactions_and_votes_keep_unknown_times", func(t *testing.T) {
		item := publishedArticle(t, a, "Imported reaction times")
		reader, _ := w.person(t, 0)
		res := imported(t, importer.Batch{Source: "unknown-reaction-times",
			Reactions: []importer.ReactionRecord{{Target: importer.TargetRef{Content: &importer.Ref{ID: item.ID}}, UserID: reader.ID, Value: 1}},
			Polls: []importer.PollRecord{{ExternalID: "voted", Question: "Voted", Language: "en", Active: &active,
				Options: []importer.PollOptionRecord{{ExternalID: "voted-1", Label: "Only"}}}},
			Votes: []importer.VoteRecord{{Poll: importer.Ref{ExternalID: "voted"}, Option: importer.Ref{ExternalID: "voted-1"}, IP: "203.0.113.70"}}})
		null(t, `SELECT created_at IS NULL AND updated_at IS NULL FROM `+qs+`.content_reactions WHERE tenant_id=$1 AND user_id=$2 AND content_id=$3`, app, reader.ID, item.ID)
		null(t, `SELECT created_at IS NULL FROM `+qs+`.content_poll_votes WHERE tenant_id=$1 AND question_id=$2`, app, res.IDs[importer.RecordPoll]["voted"])
	})

	t.Run("CK-J27-S16_entities_and_channels_of_unknown_time_list_after_dated_ones", func(t *testing.T) {
		tag := func(external string, created *time.Time) importer.EntityRecord {
			return importer.EntityRecord{ExternalID: external, Kind: "tag", Slug: "unknown-times-" + external, CreatedAt: created,
				Names: []entities.Name{{Language: "en", Kind: "name", Name: "Tag " + external}}}
		}
		gone := tag("gone", nil)
		gone.State = string(entities.StateDeleted)
		res := imported(t, importer.Batch{Source: "unknown-entity-times", Entities: []importer.EntityRecord{
			tag("older", at(2*time.Hour)), tag("newer", at(time.Hour)), tag("unknown-a", nil), tag("unknown-b", nil), gone}})
		id := func(external string) string { return res.IDs[importer.RecordEntity][external] }
		older, newer, ua, ub := id("older"), id("newer"), id("unknown-a"), id("unknown-b")
		null(t, `SELECT created_at IS NULL AND updated_at IS NULL FROM `+qs+`.content_entities WHERE tenant_id=$1 AND id=$2`, app, ua)
		// An imported deletion of unknown time is deleted, its time unknown.
		null(t, `SELECT state = 'deleted' AND deleted_at IS NULL FROM `+qs+`.content_entities WHERE tenant_id=$1 AND id=$2`, app, id("gone"))
		var got []string
		cursor := ""
		for range 10 {
			page, err := admin.GetEntities(ctx, ck.GetEntitiesQuery{Kind: "tag", Sort: string(entities.SortNewest), Cursor: cursor, Limit: 1})
			must(t, err)
			for _, e := range page.Entities {
				if (string(e.ID) == ua || string(e.ID) == ub) != (e.CreatedAt == nil) {
					t.Fatalf("entity %s shows a time it does not have, or hides one it has: %+v", e.ID, e)
				}
				got = append(got, string(e.ID))
			}
			if cursor = page.NextCursor; cursor == "" {
				break
			}
		}
		if want := append([]string{newer, older}, unknownLast(ua, ub)...); !reflect.DeepEqual(got, want) {
			t.Fatalf("newest entities %v, want dated newest first then unknown %v", got, want)
		}
		// A delete the import performs is ContentKit's own, dated by it.
		imported(t, importer.Batch{Source: "unknown-entity-times", Deletes: []importer.DeleteRecord{{Entity: importer.RecordEntity, ExternalID: "older"}}})
		null(t, `SELECT state = 'deleted' AND deleted_at IS NOT NULL FROM `+qs+`.content_entities WHERE tenant_id=$1 AND id=$2`, app, older)

		owner := authtest.NewUser(t, a.tenant)
		owner.TOTP = authtest.EnrollTOTP(t, a.tenant, owner)
		channel := contentref.NewID()
		imported(t, importer.Batch{Source: "unknown-channel-times", Channels: []importer.ChannelRecord{{ExternalID: "channel", ID: channel,
			Slug: "unknown-time-" + channel[len(channel)-12:], OwnerUserID: owner.ID, State: "active"}}})
		got2, err := admin.GetManageChannel(ctx, channel, ck.GetManageChannelQuery{})
		must(t, err)
		if got2.CreatedAt != nil {
			t.Fatalf("an imported channel of unknown creation is dated %s", got2.CreatedAt)
		}
	})
}

// A legacy reading without its last read time is refused, not dated by the
// import: reading state has no read of unknown time.
func TestImportLegacyReadingNeedsItsTime(t *testing.T) {
	x := newAnalyticsWorld(t)
	item := x.article(t, "Legacy reading without a time", 10)
	reader := uuid.New()
	target := importer.TargetRef{Content: &importer.Ref{ID: item.ID}}
	t.Run("CK-J27-S17_a_legacy_reading_without_its_time_is_refused", func(t *testing.T) {
		res, err := x.a.engine.Client().PostImport(t.Context(), importer.Batch{Source: "legacy-reading-time", LegacyReading: []importer.LegacyReadingRecord{
			{Target: target, UserID: reader.String(), Progress: 3, ProgressMax: 10},
			{Target: target, UserID: uuid.NewString(), LastReadAt: x.clock.now().Add(-time.Minute), Progress: 3, ProgressMax: 10},
		}})
		must(t, err)
		if got := importFailures(res); !reflect.DeepEqual(got, []importFailure{{importer.SectionLegacyReading, 0, importer.CodeInvalid}}) ||
			res.Written[importer.SectionLegacyReading] != 1 {
			t.Fatalf("a reading of unknown time was not refused alone: %+v", res)
		}
		if got, ok := x.state(t, reader, item.ID); ok {
			t.Fatalf("a reading of unknown time was stored: %+v", got)
		}
	})
}

// A legacy reading without its first read keeps its first day unknown, never
// its last read's, and a later read with a known first day leaves it so: the
// unknown one may be the earliest.
func TestImportLegacyReadingKeepsAnUnknownFirstRead(t *testing.T) {
	x := newAnalyticsWorld(t)
	item := x.article(t, "Legacy reading without its first read", 10)
	unknown, known := uuid.New(), uuid.New()
	target := importer.TargetRef{Content: &importer.Ref{ID: item.ID}}
	last := x.clock.now().Add(-48 * time.Hour)
	first := x.clock.now().Add(-96 * time.Hour)
	t.Run("CK-J27-S20_a_legacy_reading_without_its_first_read_keeps_an_unknown_first_day", func(t *testing.T) {
		res, err := x.a.engine.Client().PostImport(t.Context(), importer.Batch{Source: "legacy-first-read", LegacyReading: []importer.LegacyReadingRecord{
			{Target: target, UserID: unknown.String(), LastReadAt: last, Progress: 3, ProgressMax: 10},
			{Target: target, UserID: known.String(), FirstReadAt: &first, LastReadAt: last, Progress: 3, ProgressMax: 10},
		}})
		must(t, err)
		if len(res.Failed) != 0 {
			t.Fatalf("import failed: %+v", res.Failed)
		}
		if got, ok := x.state(t, unknown, item.ID); !ok || got.firstDay != nil || got.lastSeen == nil || !got.lastSeen.Equal(last.Truncate(time.Microsecond)) {
			t.Fatalf("a reading without its first read stored %+v", got)
		}
		day := first.UTC()
		if got, ok := x.state(t, known, item.ID); !ok || got.firstDay == nil || !got.firstDay.Equal(time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, time.UTC)) {
			t.Fatalf("a reading with its first read stored %+v", got)
		}
		earlier := x.clock.now().Add(-200 * time.Hour)
		_, err = x.a.engine.Client().PostImport(t.Context(), importer.Batch{Source: "legacy-first-read", LegacyReading: []importer.LegacyReadingRecord{
			{Target: target, UserID: unknown.String(), FirstReadAt: &earlier, LastReadAt: x.clock.now().Add(-24 * time.Hour), Progress: 4, ProgressMax: 10},
		}})
		must(t, err)
		if got, _ := x.state(t, unknown, item.ID); got.firstDay != nil || got.furthest != 4 {
			t.Fatalf("a later read dated the unknown first day: %+v", got)
		}
	})
}

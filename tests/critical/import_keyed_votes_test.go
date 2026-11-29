package critical_test

import (
	"strings"
	"testing"

	ck "github.com/open-rails/contentkit"
	"github.com/open-rails/contentkit/content"
	"github.com/open-rails/contentkit/importer"
)

// A source that counted every vote keeps its tally: a keyed vote is stored
// once per poll and key, keyed votes may share an address, and that address
// has already voted when it votes live. Unkeyed votes stay one per address.
func TestImportKeyedVotes(t *testing.T) {
	w := newWorld(t, func(c *ck.Config) {
		c.TrustedProxies = loopbackProxies
		c.Interactions.Anonymous.Votes = true
		c.Interactions.Limits.Disabled = true
	})
	a := w.apps[0]
	admin, ctx := a.engine.Client(), t.Context()
	app := a.cfg.Scope.AppID.String()
	person, _ := w.person(t, 0)
	created, err := admin.PostImport(ctx, importer.Batch{Source: "legacy-polls", Polls: []importer.PollRecord{{ExternalID: "keyed", Question: "Keyed", Language: "en",
		Options: []importer.PollOptionRecord{{ExternalID: "keyed-a", Label: "A"}, {ExternalID: "keyed-b", Label: "B", Position: 1}, {ExternalID: "keyed-c", Label: "C", Position: 2}}}}})
	must(t, err)
	poll := created.IDs[importer.RecordPoll]["keyed"]
	option := func(x string) string { return created.IDs[importer.RecordOption]["keyed-"+x] }
	vote := func(key, choice, ip string) importer.VoteRecord {
		return importer.VoteRecord{Poll: importer.Ref{ID: poll}, Option: importer.Ref{ID: option(choice)}, IP: ip, Key: key}
	}
	imported := func(t *testing.T, votes ...importer.VoteRecord) {
		t.Helper()
		res, err := admin.PostImport(ctx, importer.Batch{Source: "legacy-polls", Votes: votes})
		must(t, err)
		if len(res.Failed) != 0 || res.Written[importer.SectionVotes] != len(votes) {
			t.Fatalf("vote import: %+v", res)
		}
	}
	// tally checks the poll's counts as c sees them and, unless mine is "",
	// that c has voted for mine.
	tally := func(t *testing.T, c *ck.Client, a, b, cc int, mine string) {
		t.Helper()
		got, err := c.GetPoll(ctx, poll)
		must(t, err)
		counts := map[string]int{}
		for _, o := range got.Options {
			counts[o.ID] = o.VoteCount
		}
		if counts[option("a")] != a || counts[option("b")] != b || counts[option("c")] != cc || got.TotalVotes != a+b+cc {
			t.Fatalf("counts %+v, want A %d, B %d, C %d", got.Options, a, b, cc)
		}
		if mine != "" && (!got.Voted || got.MyOption != option(mine)) {
			t.Fatalf("voted %v on %q, want %q", got.Voted, got.MyOption, option(mine))
		}
	}
	rows := func(t *testing.T, want, keyed int) {
		t.Helper()
		var n, k int
		must(t, w.pool.QueryRow(ctx, `SELECT count(*), count(import_key) FROM `+w.schema+`.content_poll_votes WHERE tenant_id=$1 AND question_id=$2`, app, poll).Scan(&n, &k))
		if n != want || k != keyed {
			t.Fatalf("%d votes stored, %d keyed; want %d and %d", n, k, want, keyed)
		}
	}
	shared, other := "203.0.113.60", "198.51.100.60"
	ballots := []importer.VoteRecord{vote("pollvote:1", "a", shared), vote("pollvote:2", "a", shared), vote("pollvote:3", "a", shared),
		vote("pollvote:4", "b", other), vote("pollvote:5", "c", "")}

	t.Run("CK-J27-S19_keyed_votes_count_every_source_vote", func(t *testing.T) {
		imported(t, ballots...)
		tally(t, admin, 3, 1, 1, "")
		rows(t, 5, 5)
		imported(t, ballots...)
		tally(t, admin, 3, 1, 1, "")
		rows(t, 5, 5)
		// A key re-sent with another choice updates its own vote.
		imported(t, vote("pollvote:3", "c", shared))
		tally(t, admin, 2, 1, 2, "")
		rows(t, 5, 5)
		imported(t, ballots...)
		tally(t, admin, 3, 1, 1, "")
		res, err := admin.PostImport(ctx, importer.Batch{Source: "legacy-polls", Votes: []importer.VoteRecord{
			{Poll: importer.Ref{ID: poll}, Option: importer.Ref{ID: option("a")}, UserID: person.ID, Key: "pollvote:7"},
			vote(strings.Repeat("k", 257), "a", shared),
			vote("pollvote:6", "c", ""),
		}})
		must(t, err)
		if len(res.Failed) != 2 || res.Failed[0].Code != importer.CodeInvalid || res.Failed[1].Code != importer.CodeInvalid || res.Written[importer.SectionVotes] != 1 {
			t.Fatalf("a keyed vote naming an account or with an overlong key must be refused alone: %+v", res)
		}
		tally(t, admin, 3, 1, 2, "")
		rows(t, 6, 6)
	})

	t.Run("CK-J27-S19_an_address_with_keyed_votes_has_voted", func(t *testing.T) {
		voter := browserAt(a, "", shared)
		tally(t, voter, 3, 1, 2, "a")
		got, err := voter.PostPollVote(ctx, poll, content.PollVote{OptionID: option("b")})
		must(t, err)
		if !got.Voted || got.MyOption != option("a") {
			t.Fatalf("an address with keyed votes voted again: %+v", got)
		}
		tally(t, voter, 3, 1, 2, "a")
		rows(t, 6, 6)
		tally(t, browserAt(a, "", other), 3, 1, 2, "b")
		fresh := browserAt(a, "", "192.0.2.60")
		_, err = fresh.PostPollVote(ctx, poll, content.PollVote{OptionID: option("b")})
		must(t, err)
		tally(t, fresh, 3, 2, 2, "b")
		rows(t, 7, 6)
	})

	t.Run("CK-J27-S19_unkeyed_votes_stay_one_per_address", func(t *testing.T) {
		single := "192.0.2.61"
		imported(t, vote("", "a", single), vote("", "c", single))
		tally(t, browserAt(a, "", single), 3, 2, 3, "c")
		rows(t, 8, 6)
		imported(t, vote("", "b", single))
		tally(t, browserAt(a, "", single), 3, 3, 2, "b")
		rows(t, 8, 6)
	})
}

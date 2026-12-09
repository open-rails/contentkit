package critical_test

import (
	"io"
	"math"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/authkit/iam"
	ck "github.com/open-rails/contentkit"
	"github.com/open-rails/contentkit/content"
	"github.com/open-rails/contentkit/importer"
)

func TestChoicePolls(t *testing.T) {
	w := newWorld(t, func(c *ck.Config) { c.Interactions.Limits.Disabled = true })
	a := w.apps[0]
	admin := a.engine.Client()
	person, token := w.person(t, 0)
	_, otherToken := w.person(t, 0)
	voter, other := a.client(token), a.client(otherToken)
	input := content.PollInput{Question: "Choose a season", Language: "en", Options: []content.PollOptionInput{{Label: "Summer"}, {Label: "Winter", Position: 1}}}
	create := func(in content.PollInput) content.Poll {
		t.Helper()
		p, err := admin.PostPolls(t.Context(), in)
		must(t, err)
		return p
	}
	persona, err := w.auth.Persona("app")
	must(t, err)
	key, err := w.tenant[0].APIKeys().Create(t.Context(), iam.SystemIdentity(), a.group, iam.NewAPIKey{Name: "Poll contract staff", Role: persona.OwnerRole()})
	must(t, err)
	raw := func(path, body string, status int) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, a.server.URL+"/content/v1"+path, strings.NewReader(body))
		must(t, err)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+key.Secret)
		response, err := http.DefaultClient.Do(req)
		must(t, err)
		defer response.Body.Close()
		data, err := io.ReadAll(response.Body)
		must(t, err)
		if response.StatusCode != status {
			t.Fatalf("POST %s returned %d, want %d: %s", path, response.StatusCode, status, data)
		}
	}
	t.Run("CK-J30-S01_predefined_choices_validate_requests", func(t *testing.T) {
		raw("/polls", `{"kind":"unsupported","question":"Unsupported","language":"en"}`, 400)
		_, err := admin.PostPolls(t.Context(), content.PollInput{Question: "Too few", Language: "en", Options: input.Options[:1]})
		requireError(t, err, 400, "invalid_request")
		_, err = voter.PostPolls(t.Context(), input)
		requireError(t, err, 403, "forbidden")
		p := create(input)
		if p.Kind != content.PollMultipleChoice || len(p.Options) != 2 || p.TotalVotes != 0 {
			t.Fatalf("invalid choice-poll creation: %+v", p)
		}
	})
	t.Run("CK-J30-S01_duplicate_votes_scope_and_erasure_keep_counts", func(t *testing.T) {
		p, different := create(input), create(input)
		_, err := voter.PostPollVote(t.Context(), p.ID, content.PollVote{OptionID: different.Options[0].ID})
		requireError(t, err, 400, "invalid_request")
		_, err = w.apps[1].client(token).GetPoll(t.Context(), p.ID)
		requireError(t, err, 404, "not_found")
		_, err = w.apps[1].client(token).PostPollVote(t.Context(), p.ID, content.PollVote{OptionID: p.Options[0].ID})
		requireError(t, err, 404, "not_found")
		_, err = a.client("").PostPollVote(t.Context(), p.ID, content.PollVote{OptionID: p.Options[0].ID})
		requireError(t, err, 401, "unauthorized")
		var wg sync.WaitGroup
		errs := make(chan error, 8)
		for range 8 {
			wg.Go(func() {
				_, err := voter.PostPollVote(t.Context(), p.ID, content.PollVote{OptionID: p.Options[0].ID})
				errs <- err
			})
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			must(t, err)
		}
		got, err := voter.PostPollVote(t.Context(), p.ID, content.PollVote{OptionID: p.Options[1].ID})
		must(t, err)
		if got.TotalVotes != 1 || got.MyOption != p.Options[0].ID || got.Options[0].VoteCount != 1 || got.Options[1].VoteCount != 0 {
			t.Fatalf("duplicate/final vote changed counts: %+v", got)
		}
		var ip *string
		must(t, w.pool.QueryRow(t.Context(), `SELECT ip::text FROM `+w.schema+`.content_poll_votes WHERE tenant_id=$1 AND question_id=$2 AND user_id=$3`, a.cfg.Scope.AppID.String(), p.ID, person.ID).Scan(&ip))
		if ip != nil {
			t.Fatalf("signed-in vote stored an IP: %q", *ip)
		}
		_, err = other.PostPollVote(t.Context(), p.ID, content.PollVote{OptionID: p.Options[1].ID})
		must(t, err)
		for range 2 {
			must(t, a.engine.AnonymizeAccount(t.Context(), person.ID))
		}
		got, err = admin.GetPoll(t.Context(), p.ID)
		must(t, err)
		if got.TotalVotes != 2 || got.Options[0].VoteCount != 1 || got.Options[1].VoteCount != 1 {
			t.Fatalf("repeated account deletion lost or duplicated a vote: %+v", got)
		}
		label := "Changed after erasure"
		_, err = admin.PatchPollOption(t.Context(), p.ID, p.Options[0].ID, content.PollOptionPatch{Label: &label})
		requireError(t, err, http.StatusConflict, "conflict")
	})
	t.Run("CK-J30-S01_choices_lock_after_voting", func(t *testing.T) {
		label := "Autumn"
		position := 1
		p := create(input)
		added, err := admin.PostPollOptions(t.Context(), p.ID, content.PollOptionPatch{Label: &label})
		must(t, err)
		_, err = admin.PatchPollOption(t.Context(), p.ID, added.ID, content.PollOptionPatch{Label: &label, Position: &position})
		must(t, err)
		must(t, admin.DeletePollOption(t.Context(), p.ID, added.ID))
		_, token := w.person(t, 0)
		_, err = a.client(token).PostPollVote(t.Context(), p.ID, content.PollVote{OptionID: p.Options[0].ID})
		must(t, err)
		for _, action := range []struct {
			name   string
			change func() error
		}{
			{"add", func() error {
				_, err := admin.PostPollOptions(t.Context(), p.ID, content.PollOptionPatch{Label: &label})
				return err
			}},
			{"rename_unvoted", func() error {
				_, err := admin.PatchPollOption(t.Context(), p.ID, p.Options[1].ID, content.PollOptionPatch{Label: &label})
				return err
			}},
			{"reorder", func() error {
				_, err := admin.PatchPollOption(t.Context(), p.ID, p.Options[0].ID, content.PollOptionPatch{Position: &position})
				return err
			}},
			{"delete", func() error { return admin.DeletePollOption(t.Context(), p.ID, p.Options[0].ID) }},
			{"image", func() error {
				_, err := admin.PutPollOptionImage(t.Context(), p.ID, p.Options[1].ID, content.ImageInput{Image: new(string)})
				return err
			}},
		} {
			t.Run(action.name, func(t *testing.T) { requireError(t, action.change(), http.StatusConflict, "conflict") })
		}
		got, err := admin.GetPoll(t.Context(), p.ID)
		must(t, err)
		if got.TotalVotes != 1 || len(got.Options) != 2 || got.Options[0].ID != p.Options[0].ID || got.Options[1].Label != p.Options[1].Label {
			t.Fatalf("refused choice edits changed the poll: %+v", got)
		}
	})
	t.Run("CK-J30-S01_closed_and_scheduled_polls_stay_inert", func(t *testing.T) {
		future := time.Now().Add(time.Hour)
		scheduled := input
		scheduled.LiveAt = &future
		p := create(scheduled)
		_, err := other.GetPoll(t.Context(), p.ID)
		requireError(t, err, 404, "not_found")
		_, err = other.PostPollVote(t.Context(), p.ID, content.PollVote{OptionID: p.Options[0].ID})
		requireError(t, err, 404, "not_found")
		p = create(input)
		inactive := false
		_, err = admin.PatchPoll(t.Context(), p.ID, content.PollUpdate{IsActive: &inactive})
		must(t, err)
		got, err := a.client("").GetPoll(t.Context(), p.ID)
		must(t, err)
		if !got.Closed {
			t.Fatalf("inactive poll is not closed: %+v", got)
		}
		_, err = other.PostPollVote(t.Context(), p.ID, content.PollVote{OptionID: p.Options[0].ID})
		requireError(t, err, 400, "invalid_request")
		past := time.Now().Add(-time.Minute)
		live := past.Add(-time.Hour)
		closed := input
		closed.LiveAt = &live
		closed.ClosesAt = &past
		p = create(closed)
		_, err = other.PostPollVote(t.Context(), p.ID, content.PollVote{OptionID: p.Options[0].ID})
		requireError(t, err, 400, "invalid_request")
	})
	t.Run("CK-J30-S01_close_must_follow_resulting_live_time", func(t *testing.T) {
		live := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
		closes := live.Add(time.Hour)
		scheduled := input
		scheduled.LiveAt, scheduled.ClosesAt = &live, &closes
		p := create(scheduled)
		later, earlier := closes.Add(time.Hour), live.Add(-time.Hour)
		for _, update := range []content.PollUpdate{
			{LiveAt: &later},
			{ClosesAt: content.Nullable[time.Time]{Set: true, Value: &earlier}},
			{LiveAt: &closes},
			{ClosesAt: content.Nullable[time.Time]{Set: true, Value: &live}},
		} {
			_, err := admin.PatchPoll(t.Context(), p.ID, update)
			requireError(t, err, 400, "invalid_request")
			if !strings.Contains(err.Error(), "closes_at must be after live_at") {
				t.Fatal(err)
			}
		}
		got, err := admin.GetPoll(t.Context(), p.ID)
		must(t, err)
		if !got.LiveAt.Equal(live) || got.ClosesAt == nil || !got.ClosesAt.Equal(closes) {
			t.Fatalf("invalid patch changed poll dates: %+v", got)
		}
		got, err = admin.PatchPoll(t.Context(), p.ID, content.PollUpdate{ClosesAt: content.Nullable[time.Time]{Set: true, Value: &later}})
		must(t, err)
		if got.ClosesAt == nil || !got.ClosesAt.Equal(later) {
			t.Fatalf("valid patch did not change closes_at: %+v", got)
		}
		got, err = admin.PatchPoll(t.Context(), p.ID, content.PollUpdate{LiveAt: &later, ClosesAt: content.Nullable[time.Time]{Set: true}})
		must(t, err)
		if !got.LiveAt.Equal(later) || got.ClosesAt != nil {
			t.Fatalf("clearing closes_at did not allow later live_at: %+v", got)
		}
		_, err = admin.PatchPoll(t.Context(), uuid.NewString(), content.PollUpdate{LiveAt: &later})
		requireError(t, err, 404, "not_found")
		past := time.Now().Add(-time.Minute)
		closed := input
		closed.ClosesAt = &past
		_, err = admin.PostPolls(t.Context(), closed)
		requireError(t, err, 400, "invalid_request")
	})
	t.Run("CK-J30-S01_poll_editor_limits", func(t *testing.T) {
		options := make([]content.PollOptionInput, 11)
		for i := range options {
			options[i] = content.PollOptionInput{Label: "Choice", Position: i}
		}
		for _, in := range []content.PollInput{
			{Question: input.Question, Language: "en", Options: options},
			{Question: strings.Repeat("界", 301), Language: "en", Options: input.Options},
			{Question: input.Question, Language: "unknown", Options: input.Options},
			{Question: input.Question, Options: input.Options},
			{Question: input.Question, Language: "en", Options: []content.PollOptionInput{{Label: strings.Repeat("界", 201)}, {Label: "No"}}},
			{Question: input.Question, Language: "en", Options: []content.PollOptionInput{{Label: "Yes"}, {Label: "No", Position: 99999999999}}},
		} {
			_, err := admin.PostPolls(t.Context(), in)
			requireError(t, err, 400, "invalid_request")
		}
		question, label := strings.Repeat("界", 300), strings.Repeat("界", 200)
		options[0].Label = " " + label + " "
		p := create(content.PollInput{Question: " " + question + " ", Language: "en", Options: options[:9]})
		if p.Question != question || p.Options[0].Label != label {
			t.Fatalf("poll text was not trimmed: %+v", p)
		}
		long := label + "界"
		_, err := admin.PostPollOptions(t.Context(), p.ID, content.PollOptionPatch{Label: &long})
		requireError(t, err, 400, "invalid_request")
		_, err = admin.PatchPollOption(t.Context(), p.ID, p.Options[0].ID, content.PollOptionPatch{Label: &long})
		requireError(t, err, 400, "invalid_request")
		_, err = admin.PostPollOptions(t.Context(), p.ID, content.PollOptionPatch{Label: &label})
		must(t, err)
		_, err = admin.PostPollOptions(t.Context(), p.ID, content.PollOptionPatch{Label: &label})
		requireError(t, err, 400, "invalid_request")
		question += "界"
		_, err = admin.PatchPoll(t.Context(), p.ID, content.PollUpdate{Question: &question})
		requireError(t, err, 400, "invalid_request")

		q := create(content.PollInput{Question: input.Question, Language: "en", Options: []content.PollOptionInput{{Label: "Yes"}, {Label: "No", Position: math.MaxInt32}}})
		big := math.MaxInt32 + 1
		_, err = admin.PatchPollOption(t.Context(), q.ID, q.Options[0].ID, content.PollOptionPatch{Position: &big})
		requireError(t, err, 400, "invalid_request")
		extra := "Extra"
		_, err = admin.PostPollOptions(t.Context(), q.ID, content.PollOptionPatch{Label: &extra, Position: &big})
		requireError(t, err, 400, "invalid_request")
		_, err = admin.PostPollOptions(t.Context(), q.ID, content.PollOptionPatch{Label: &extra})
		requireError(t, err, 400, "invalid_request")
		position := 1
		_, err = admin.PostPollOptions(t.Context(), q.ID, content.PollOptionPatch{Label: &extra, Position: &position})
		must(t, err)
	})
	t.Run("CK-J30-S01_vote_and_option_delete_serialize", func(t *testing.T) {
		three := input
		three.Options = append(slices.Clone(input.Options), content.PollOptionInput{Label: "Spring", Position: 2})
		tenant := a.cfg.Scope.AppID.String()
		racer, racerToken := w.person(t, 0)
		racing := a.client(racerToken)
		blocked := func(t *testing.T, holder pgx.Tx) {
			t.Helper()
			waitForWithin(t, 10*time.Second, func() bool {
				var waiting bool
				must(t, w.pool.QueryRow(t.Context(), `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE $1=ANY(pg_blocking_pids(pid)))`, holder.Conn().PgConn().PID()).Scan(&waiting))
				return waiting
			})
		}

		// Delete first: a vote waiting on it finds the option gone.
		p := create(three)
		holder, err := w.pool.Begin(t.Context())
		must(t, err)
		defer holder.Rollback(t.Context())
		_, err = holder.Exec(t.Context(), `SELECT 1 FROM `+w.schema+`.content_poll_questions WHERE tenant_id=$1 AND id=$2 FOR NO KEY UPDATE`, tenant, p.ID)
		must(t, err)
		_, err = holder.Exec(t.Context(), `DELETE FROM `+w.schema+`.content_poll_options WHERE tenant_id=$1 AND id=$2`, tenant, p.Options[2].ID)
		must(t, err)
		voted := make(chan error, 1)
		go func() {
			_, err := racing.PostPollVote(t.Context(), p.ID, content.PollVote{OptionID: p.Options[2].ID})
			voted <- err
		}()
		blocked(t, holder)
		must(t, holder.Commit(t.Context()))
		requireError(t, <-voted, 400, "invalid_request")

		// Vote first: every choice mutation waits, then sees the committed vote.
		label, position := "Changed", 1
		for _, action := range []struct {
			name   string
			change func(content.Poll) error
		}{
			{"delete", func(p content.Poll) error { return admin.DeletePollOption(t.Context(), p.ID, p.Options[2].ID) }},
			{"add", func(p content.Poll) error {
				_, err := admin.PostPollOptions(t.Context(), p.ID, content.PollOptionPatch{Label: &label})
				return err
			}},
			{"rename", func(p content.Poll) error {
				_, err := admin.PatchPollOption(t.Context(), p.ID, p.Options[2].ID, content.PollOptionPatch{Label: &label})
				return err
			}},
			{"reorder", func(p content.Poll) error {
				_, err := admin.PatchPollOption(t.Context(), p.ID, p.Options[2].ID, content.PollOptionPatch{Position: &position})
				return err
			}},
			{"image", func(p content.Poll) error {
				_, err := admin.PutPollOptionImage(t.Context(), p.ID, p.Options[2].ID, content.ImageInput{Image: new(string)})
				return err
			}},
		} {
			t.Run(action.name, func(t *testing.T) {
				p := create(three)
				holder, err := w.pool.Begin(t.Context())
				must(t, err)
				defer holder.Rollback(t.Context())
				_, err = holder.Exec(t.Context(), `SELECT 1 FROM `+w.schema+`.content_poll_questions WHERE tenant_id=$1 AND id=$2 FOR SHARE`, tenant, p.ID)
				must(t, err)
				changed := make(chan error, 1)
				go func() { changed <- action.change(p) }()
				blocked(t, holder)
				_, err = holder.Exec(t.Context(), `INSERT INTO `+w.schema+`.content_poll_votes(tenant_id, question_id, option_id, user_id) VALUES ($1, $2, $3, $4)`, tenant, p.ID, p.Options[2].ID, racer.ID)
				must(t, err)
				_, err = holder.Exec(t.Context(), `UPDATE `+w.schema+`.content_poll_options SET vote_count=vote_count+1 WHERE tenant_id=$1 AND id=$2`, tenant, p.Options[2].ID)
				must(t, err)
				must(t, holder.Commit(t.Context()))
				requireError(t, <-changed, http.StatusConflict, "conflict")
				got, err := admin.GetPoll(t.Context(), p.ID)
				must(t, err)
				if len(got.Options) != 3 || got.TotalVotes != 1 || got.Options[2].Label != "Spring" || got.Options[2].VoteCount != 1 {
					t.Fatalf("choice edit changed a voted poll: %+v", got)
				}
			})
		}
	})
}

func TestAnonymousChoicePolls(t *testing.T) {
	w := newWorld(t, func(c *ck.Config) { c.Interactions.Anonymous.Votes = true; c.Interactions.Limits.Disabled = true })
	a := w.apps[0]
	poll, err := a.engine.Client().PostPolls(t.Context(), content.PollInput{Question: "Anonymous choice", Language: "en", Options: []content.PollOptionInput{{Label: "Yes"}, {Label: "No", Position: 1}}})
	must(t, err)
	for range 2 {
		got, err := a.client("").PostPollVote(t.Context(), poll.ID, content.PollVote{OptionID: poll.Options[0].ID})
		must(t, err)
		if !got.Voted || got.TotalVotes != 1 || got.Options[0].VoteCount != 1 {
			t.Fatalf("anonymous vote replay changed tally: %+v", got)
		}
		label := "Changed"
		_, err = a.engine.Client().PatchPollOption(t.Context(), poll.ID, poll.Options[1].ID, content.PollOptionPatch{Label: &label})
		requireError(t, err, http.StatusConflict, "conflict")
	}
}

func TestDeletedPollKeepsNoVotes(t *testing.T) {
	w := newWorld(t, func(c *ck.Config) { c.Interactions.Anonymous.Votes = true; c.Interactions.Limits.Disabled = true })
	a := w.apps[0]
	admin := a.engine.Client()
	_, token := w.person(t, 0)
	person, _ := w.person(t, 0)
	votes := func(t *testing.T, poll string, wantRows, wantIPs int) {
		t.Helper()
		var rows, ips int
		must(t, w.pool.QueryRow(t.Context(), `SELECT count(*), count(ip) FROM `+w.schema+`.content_poll_votes WHERE tenant_id=$1 AND question_id=$2`, a.cfg.Scope.AppID.String(), poll).Scan(&rows, &ips))
		if rows != wantRows || ips != wantIPs {
			t.Fatalf("poll %s has %d votes and %d IPs, want %d and %d", poll, rows, ips, wantRows, wantIPs)
		}
	}
	t.Run("CK-J30-S01_staff_delete_removes_votes", func(t *testing.T) {
		input := content.PollInput{Question: "Delete me", Language: "en", Options: []content.PollOptionInput{{Label: "Yes"}, {Label: "No", Position: 1}}}
		var polls [2]content.Poll
		for i := range polls {
			p, err := admin.PostPolls(t.Context(), input)
			must(t, err)
			_, err = a.client(token).PostPollVote(t.Context(), p.ID, content.PollVote{OptionID: p.Options[0].ID})
			must(t, err)
			_, err = a.client("").PostPollVote(t.Context(), p.ID, content.PollVote{OptionID: p.Options[1].ID})
			must(t, err)
			votes(t, p.ID, 2, 1)
			polls[i] = p
		}
		must(t, admin.DeletePoll(t.Context(), polls[0].ID))
		votes(t, polls[0].ID, 0, 0)
		votes(t, polls[1].ID, 2, 1)
	})
	t.Run("CK-J30-S01_imported_deletes_remove_votes", func(t *testing.T) {
		record := func(ext string) importer.PollRecord {
			return importer.PollRecord{ExternalID: ext, Question: "Imported", Language: "en",
				Options: []importer.PollOptionRecord{{ExternalID: ext + "-yes", Label: "Yes"}, {ExternalID: ext + "-no", Label: "No", Position: 1}}}
		}
		write := func(batch importer.Batch) {
			t.Helper()
			batch.Source = "legacy-polls"
			result, err := admin.PostImport(t.Context(), batch)
			must(t, err)
			if len(result.Failed) != 0 {
				t.Fatalf("import: %+v", result)
			}
		}
		created, err := admin.PostImport(t.Context(), importer.Batch{Source: "legacy-polls", Polls: []importer.PollRecord{record("removed"), record("dated")}})
		must(t, err)
		ids := created.IDs
		ballots := func(ext string) []importer.VoteRecord {
			poll := importer.Ref{ID: ids[importer.RecordPoll][ext]}
			return []importer.VoteRecord{
				{Poll: poll, Option: importer.Ref{ID: ids[importer.RecordOption][ext+"-yes"]}, UserID: person.ID},
				{Poll: poll, Option: importer.Ref{ID: ids[importer.RecordOption][ext+"-no"]}, IP: "203.0.113.41"},
			}
		}
		write(importer.Batch{Votes: append(ballots("removed"), ballots("dated")...)})
		removed, dated := ids[importer.RecordPoll]["removed"], ids[importer.RecordPoll]["dated"]
		votes(t, removed, 2, 1)
		votes(t, dated, 2, 1)
		write(importer.Batch{Deletes: []importer.DeleteRecord{{Entity: importer.RecordPoll, ExternalID: "removed"}}})
		votes(t, removed, 0, 0)
		votes(t, dated, 2, 1)
		deleted, now := record("dated"), time.Now()
		deleted.DeletedAt = &now
		write(importer.Batch{Polls: []importer.PollRecord{deleted}})
		votes(t, dated, 0, 0)
		write(importer.Batch{Votes: append(ballots("removed"), ballots("dated")...)})
		votes(t, removed, 0, 0)
		votes(t, dated, 0, 0)
	})
	t.Run("CK-J30-S01_votes_left_on_deleted_polls_are_removed", func(t *testing.T) {
		tenant := a.cfg.Scope.AppID.String()
		input := content.PollInput{Question: "Deleted before the fix", Language: "en", Options: []content.PollOptionInput{{Label: "Yes"}, {Label: "No", Position: 1}}}
		result, err := admin.PostImport(t.Context(), importer.Batch{Source: "legacy-polls", Polls: []importer.PollRecord{
			{ExternalID: "resent", Question: input.Question, Language: "en", Options: []importer.PollOptionRecord{{ExternalID: "resent-yes", Label: "Yes"}, {ExternalID: "resent-no", Label: "No", Position: 1}}},
		}})
		must(t, err)
		resent := result.IDs[importer.RecordPoll]["resent"]
		kept, err := admin.PostPolls(t.Context(), input)
		must(t, err)
		polls := map[string][2]string{resent: {result.IDs[importer.RecordOption]["resent-yes"], result.IDs[importer.RecordOption]["resent-no"]},
			kept.ID: {kept.Options[0].ID, kept.Options[1].ID}}
		for id, options := range polls {
			_, err := a.client(token).PostPollVote(t.Context(), id, content.PollVote{OptionID: options[0]})
			must(t, err)
			_, err = a.client("").PostPollVote(t.Context(), id, content.PollVote{OptionID: options[1]})
			must(t, err)
		}
		// Deleted as before the fix: the votes stay.
		_, err = w.pool.Exec(t.Context(), `UPDATE `+w.schema+`.content_poll_questions SET deleted_at=now() WHERE tenant_id=$1 AND id=$2`, tenant, resent)
		must(t, err)
		votes(t, resent, 2, 1)
		write := func(batch importer.Batch) {
			t.Helper()
			result, err := admin.PostImport(t.Context(), batch)
			must(t, err)
			if len(result.Failed) != 0 {
				t.Fatalf("import: %+v", result)
			}
		}
		write(importer.Batch{Source: "legacy-polls", Deletes: []importer.DeleteRecord{{Entity: importer.RecordPoll, ExternalID: "resent"}}})
		votes(t, resent, 0, 0)
		votes(t, kept.ID, 2, 1)
	})
}

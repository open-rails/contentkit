package critical_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/goccy/go-yaml"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/authkit/iam"
	ck "github.com/open-rails/contentkit"
	"github.com/open-rails/contentkit/access"
	"github.com/open-rails/contentkit/catalog"
	"github.com/open-rails/contentkit/entities"
	"github.com/open-rails/contentkit/importer"
	"github.com/open-rails/contentkit/kinds"
)

func TestImportMergedEntityMemberships(t *testing.T) {
	w := newWorld(t, func(cfg *ck.Config) {
		cfg.Content.EntityKinds["collection"] = kinds.EntityKind{Route: "collections"}
		article := cfg.Content.Kinds["article"]
		article.Entities = []string{"collection"}
		cfg.Content.Kinds["article"] = article
	})
	a := w.apps[0]
	admin, ctx := a.engine.Client(), t.Context()
	batch := importer.Batch{Source: "merged-memberships", Entities: []importer.EntityRecord{
		{ExternalID: "a", Kind: "collection", Slug: "legacy-a", Names: []entities.Name{{Language: "en", Kind: "name", Name: "Legacy A"}}},
		{ExternalID: "b", Kind: "collection", Slug: "survivor-b", Names: []entities.Name{{Language: "en", Kind: "name", Name: "Survivor B"}}},
		{ExternalID: "c", Kind: "collection", Slug: "unrelated-c", Names: []entities.Name{{Language: "en", Kind: "name", Name: "Unrelated C"}}},
	}, Contents: []importer.ContentRecord{{ExternalID: "content", Kind: "article", State: "draft", Access: &access.Rule{Level: access.Public}}},
		Aliases: []importer.AliasRecord{
			{Kind: "collection", Key: "a", Target: importer.TargetRef{Entity: &importer.Ref{ExternalID: "a"}}},
			{Kind: "collection", Key: "c", Target: importer.TargetRef{Entity: &importer.Ref{ExternalID: "c"}}},
		},
		Memberships: []importer.MembershipSet{{Content: importer.Ref{ExternalID: "content"}, Kinds: []string{"collection"},
			Memberships: []importer.MembershipRecord{{Entity: importer.Ref{ExternalID: "a"}}}}},
	}
	initial, err := admin.PostImport(ctx, batch)
	must(t, err)
	if len(initial.Failed) != 0 || len(initial.Skipped) != 0 || len(initial.Merged) != 0 || initial.Written[importer.SectionEntities] != 3 || initial.Written[importer.SectionContents] != 1 || initial.Written[importer.SectionMemberships] != 1 || initial.Written[importer.SectionAliases] != 2 {
		t.Fatalf("initial import: %+v", initial)
	}
	from, into := initial.IDs[importer.RecordEntity]["a"], initial.IDs[importer.RecordEntity]["b"]
	contentID := initial.IDs[importer.RecordContent]["content"]
	aliasesSQL := `SELECT jsonb_agg(to_jsonb(a) ORDER BY legacy_key)::text FROM ` + pgx.Identifier{w.schema, "content_code_aliases"}.Sanitize() +
		` a WHERE tenant_id=$1 AND source=$2`
	var aliasesBefore string
	must(t, w.pool.QueryRow(ctx, aliasesSQL, a.cfg.Scope.AppID.String(), batch.Source).Scan(&aliasesBefore))
	_, err = admin.PostEntityMerge(ctx, from, entities.MergeInput{Into: entities.EntityID(into)})
	must(t, err)
	before, err := admin.GetEntity(ctx, into, ck.GetEntityQuery{})
	must(t, err)
	tombstoneSQL := `SELECT to_jsonb(e)::text FROM ` + pgx.Identifier{w.schema, "content_entities"}.Sanitize() +
		` e WHERE tenant_id=$1 AND id=$2`
	var tombstoneBefore string
	must(t, w.pool.QueryRow(ctx, tombstoneSQL, a.cfg.Scope.AppID.String(), from).Scan(&tombstoneBefore))
	batch.Entities = batch.Entities[:1]
	batch.Contents = nil
	batch.Aliases = batch.Aliases[:1]
	// Direct and external references to either identity collapse onto B.
	batch.Memberships[0].Memberships = append(batch.Memberships[0].Memberships,
		importer.MembershipRecord{Entity: importer.Ref{ID: from}},
		importer.MembershipRecord{Entity: importer.Ref{ExternalID: "b"}})
	result, err := admin.PostImport(ctx, batch)
	must(t, err)
	if len(result.Failed) != 0 || len(result.Skipped) != 0 || !reflect.DeepEqual(result.Merged, map[string]int{importer.SectionEntities: 1}) || result.Written[importer.SectionEntities] != 0 || result.Written[importer.SectionMemberships] != 1 || result.Written[importer.SectionAliases] != 1 {
		t.Fatalf("replayed import: %+v", result)
	}
	if len(result.IDs[importer.RecordEntity]) != 0 {
		t.Fatalf("unwritten merged entity reported an id: %+v", result.IDs)
	}
	memberships, err := admin.GetContentEntities(ctx, contentID, ck.GetContentEntitiesQuery{})
	must(t, err)
	if len(memberships.Memberships) != 1 || memberships.Memberships[0].EntityID != entities.EntityID(into) {
		t.Fatalf("replayed memberships: %+v", memberships)
	}
	after, err := admin.GetEntity(ctx, into, ck.GetEntityQuery{})
	must(t, err)
	if after.Slug != before.Slug || !reflect.DeepEqual(after.Names, before.Names) || after.Revision != before.Revision {
		t.Fatalf("replay changed survivor: before %+v; after %+v", before, after)
	}
	var state, mergedInto string
	must(t, w.pool.QueryRow(ctx, `SELECT state, merged_into FROM `+pgx.Identifier{w.schema, "content_entities"}.Sanitize()+
		` WHERE tenant_id=$1 AND id=$2`, a.cfg.Scope.AppID.String(), from).Scan(&state, &mergedInto))
	if state != string(entities.StateMerged) || mergedInto != into {
		t.Fatalf("replay changed merged entity: state=%s merged_into=%s", state, mergedInto)
	}
	var tombstoneAfter string
	must(t, w.pool.QueryRow(ctx, tombstoneSQL, a.cfg.Scope.AppID.String(), from).Scan(&tombstoneAfter))
	if tombstoneAfter != tombstoneBefore {
		t.Fatalf("replay changed tombstone: before %s; after %s", tombstoneBefore, tombstoneAfter)
	}
	// Replaying A's alias also works after a second merge: code
	// redirects are flattened, while aliases keep their original codes.
	_, err = admin.PostEntityMerge(ctx, into, entities.MergeInput{Into: entities.EntityID(initial.IDs[importer.RecordEntity]["c"])})
	must(t, err)
	replay := importer.Batch{Source: batch.Source, Aliases: batch.Aliases}
	result, err = admin.PostImport(ctx, replay)
	must(t, err)
	if len(result.Failed) != 0 || len(result.Skipped) != 0 || len(result.Merged) != 0 || result.Written[importer.SectionAliases] != 1 {
		t.Fatalf("alias replay after second merge: %+v", result)
	}
	// The content is unrelated to the entity merge chain, so the existing
	// alias must still conflict, without moving it or rejecting its neighbor.
	replay.Aliases = []importer.AliasRecord{
		{Kind: "collection", Key: "c", Target: importer.TargetRef{Entity: &importer.Ref{ExternalID: "c"}}},
		{Kind: "collection", Key: "a", Target: importer.TargetRef{Content: &importer.Ref{ExternalID: "content"}}},
	}
	result, err = admin.PostImport(ctx, replay)
	must(t, err)
	if len(result.Failed) != 1 || len(result.Skipped) != 0 || len(result.Merged) != 0 || result.Written[importer.SectionAliases] != 1 {
		t.Fatalf("unrelated alias target: %+v", result)
	}
	failure := result.Failed[0]
	if failure.Section != importer.SectionAliases || failure.Index != 1 || failure.ExternalID != "a" || failure.Code != "conflict" || !strings.Contains(failure.Error, "1 aliases already name other records") {
		t.Fatalf("unrelated alias conflict: %+v", failure)
	}
	var aliasesAfter string
	must(t, w.pool.QueryRow(ctx, aliasesSQL, a.cfg.Scope.AppID.String(), batch.Source).Scan(&aliasesAfter))
	if aliasesAfter != aliasesBefore {
		t.Fatalf("merge or replay changed aliases: before %s; after %s", aliasesBefore, aliasesAfter)
	}
}

// Ordinary associations remain immediate, ordered and scoped after removing
// scheduled collection membership. No background engine is started here.
func TestEntityMembershipsWithoutTimers(t *testing.T) {
	w := newWorld(t, func(cfg *ck.Config) {
		cfg.Content.EntityKinds["collection"] = kinds.EntityKind{Route: "collections", Ordered: true, Parent: "collection"}
		article := cfg.Content.Kinds["article"]
		article.Entities = []string{"collection"}
		cfg.Content.Kinds["article"] = article
	})
	a := w.apps[0]
	persona, err := w.auth.Persona("app")
	must(t, err)
	key, err := w.tenant[0].APIKeys().Create(t.Context(), iam.SystemIdentity(), a.group, iam.NewAPIKey{Name: "Collection editor", Role: persona.OwnerRole()})
	must(t, err)
	staff, public := a.client(key.Secret), a.client("")
	create := func(slug string, parent entities.EntityID) entities.Entity {
		rows, err := staff.PostEntities(t.Context(), []entities.EntityInput{{Kind: "collection", Slug: slug, ParentID: parent,
			Names: []entities.Name{{Language: "en", Kind: "name", Name: slug}}}})
		must(t, err)
		if len(rows) != 1 {
			t.Fatalf("created %d entities; want one", len(rows))
		}
		return rows[0]
	}
	parent := create("parent-collection", "")
	child := create("child-collection", parent.ID)
	one := publishedArticle(t, a, "First collection member")
	two := publishedArticle(t, a, "Second collection member")
	proposed := publishedArticle(t, a, "Proposed collection member")
	_, err = staff.PostEntityMembers(t.Context(), string(child.ID), []entities.Membership{
		{ContentID: one.ID}, {ContentID: two.ID}, {ContentID: proposed.ID, State: entities.MembershipProposed},
	})
	must(t, err)
	_, err = staff.PutEntityMembersOrder(t.Context(), string(child.ID), entities.Order{Members: []entities.MemberRef{{ContentID: two.ID}, {ContentID: one.ID}}})
	must(t, err)
	check := func() {
		page, err := public.GetContents(t.Context(), ck.GetContentsQuery{Kind: "article", Entities: []string{string(child.ID)}, Sort: "position"})
		must(t, err)
		var ids []string
		for _, card := range page.Contents {
			ids = append(ids, card.ID)
		}
		if !reflect.DeepEqual(ids, []string{two.ID, one.ID}) {
			t.Fatalf("ordered active members = %v; want [%s %s]", ids, two.ID, one.ID)
		}
		ancestors, err := public.GetContents(t.Context(), ck.GetContentsQuery{Kind: "article", Entities: []string{string(parent.ID)}})
		must(t, err)
		assertCards(t, ancestors, one.ID, two.ID)
	}
	check()

	t.Run("ordered_merge_appends_in_source_order", func(t *testing.T) {
		ctx := t.Context()
		src, dst := create("merge-source", parent.ID), create("merge-target", parent.ID)
		p1, p2, p4 := 1, 2, 4
		_, err := staff.PostEntityMembers(ctx, string(dst.ID), []entities.Membership{{ContentID: proposed.ID, Position: &p1}})
		must(t, err)
		_, err = staff.PostEntityMembers(ctx, string(src.ID), []entities.Membership{
			{ContentID: one.ID, Position: &p4}, {ContentID: two.ID, Position: &p1}, {ContentID: proposed.ID, Position: &p2},
		})
		must(t, err)
		_, err = staff.PostEntityMerge(ctx, string(src.ID), entities.MergeInput{Into: dst.ID})
		must(t, err)
		page, err := staff.GetEntityMembers(ctx, string(dst.ID), ck.GetEntityMembersQuery{})
		must(t, err)
		want := []string{proposed.ID, two.ID, one.ID}
		if len(page.Members) != len(want) {
			t.Fatalf("merged membership count = %d, want %d", len(page.Members), len(want))
		}
		for i, row := range page.Members {
			if row.Position == nil {
				t.Errorf("merged member %s has no position", row.ContentID)
			} else if row.ContentID != want[i] || *row.Position != i+1 {
				t.Errorf("merged member %d = %s at %d, want %s at %d", i, row.ContentID, *row.Position, want[i], i+1)
			}
		}
	})

	t.Run("CK-J16-S17_concurrent_appends_get_distinct_positions", func(t *testing.T) {
		ctx := t.Context()
		for round := range 8 {
			collection := create(fmt.Sprintf("concurrent-collection-%d", round), parent.ID)
			start := make(chan struct{})
			errs := make(chan error, 2)
			for _, id := range []string{one.ID, two.ID} {
				go func() {
					<-start
					_, err := staff.PostEntityMembers(ctx, string(collection.ID), []entities.Membership{{ContentID: id}})
					errs <- err
				}()
			}
			close(start)
			must(t, errors.Join(<-errs, <-errs))
			page, err := staff.GetEntityMembers(ctx, string(collection.ID), ck.GetEntityMembersQuery{})
			must(t, err)
			if len(page.Members) != 2 {
				t.Fatalf("round %d: got %d members; want two", round+1, len(page.Members))
			}
			first, second := page.Members[0].Position, page.Members[1].Position
			if first == nil || second == nil {
				t.Fatalf("round %d: missing a position", round+1)
			}
			if *first != 1 || *second != 2 {
				t.Errorf("round %d: positions = %d, %d; want 1, 2", round+1, *first, *second)
			}
		}
	})
}

// A kind with free_text_roles credits a member in any one-line role as
// written, such as a voice actor as the character voiced; a kind with declared
// roles keeps its list.
func TestFreeTextMembershipRoles(t *testing.T) {
	w := newWorld(t, func(cfg *ck.Config) {
		cfg.Content.EntityKinds["voice_actor"] = kinds.EntityKind{Route: "voice-actors", MembershipScopes: []kinds.MembershipScope{kinds.VersionScope}, FreeTextRoles: true}
		cfg.Content.EntityKinds["artist"] = kinds.EntityKind{Route: "artists", Roles: []string{"publisher"}}
		cfg.Content.EntityKinds["performer"] = kinds.EntityKind{Route: "performers", FreeTextRoles: true}
		gallery := cfg.Content.Kinds["gallery"]
		gallery.Entities = []string{"voice_actor", "artist"}
		cfg.Content.Kinds["gallery"] = gallery
		article := cfg.Content.Kinds["article"]
		article.Entities = []string{"performer", "artist"}
		cfg.Content.Kinds["article"] = article
	})
	a := w.apps[0]
	ctx, admin := t.Context(), a.engine.Client()
	persona, err := w.auth.Persona("app")
	must(t, err)
	key, err := w.tenant[0].APIKeys().Create(ctx, iam.SystemIdentity(), a.group, iam.NewAPIKey{Name: "Credits editor", Role: persona.OwnerRole()})
	must(t, err)
	staff := a.client(key.Secret)
	created, err := staff.PostEntities(ctx, []entities.EntityInput{
		{Kind: "voice_actor", Slug: "voice-one", Names: []entities.Name{{Language: "en", Kind: "name", Name: "Voice One"}}},
		{Kind: "artist", Slug: "artist-one", Names: []entities.Name{{Language: "en", Kind: "name", Name: "Artist One"}}},
	})
	must(t, err)
	byKind := map[string]entities.EntityID{}
	for _, e := range created {
		byKind[e.Kind] = e.ID
	}
	voice, artist := byKind["voice_actor"], byKind["artist"]
	gallery, err := admin.PostContents(ctx, catalog.ContentInput{Kind: "gallery", Versions: []catalog.VersionInput{{Languages: []string{"en"}, Text: map[string]catalog.VersionText{"en": {Title: "Credited gallery"}}}}})
	must(t, err)
	version := gallery.Versions[0].ID
	// roles are the roles of version's credits, as read back.
	roles := func(t *testing.T, content, version string) []string {
		t.Helper()
		got, err := staff.GetContentEntities(ctx, content, ck.GetContentEntitiesQuery{})
		must(t, err)
		out := []string{}
		for _, m := range got.Memberships {
			if m.VersionID == version {
				out = append(out, m.Role)
			}
		}
		slices.Sort(out)
		return out
	}
	refused := func(t *testing.T, err error, rule string) {
		t.Helper()
		var got *ck.Error
		if !errors.As(err, &got) || got.Status != http.StatusBadRequest || got.Code != "invalid_request" || !strings.Contains(got.Message, rule) {
			t.Fatalf("got %v; want HTTP 400 invalid_request: %s", err, rule)
		}
	}
	const sister = "Little Sister"
	longest := strings.Repeat("声", 100)
	written := []string{longest, sister, "レゼ"}
	slices.Sort(written)

	t.Run("CK-J16-S14_a_free_text_role_round_trips_as_written", func(t *testing.T) {
		model, err := staff.GetKinds(ctx)
		must(t, err)
		if !model.EntityKinds["voice_actor"].FreeTextRoles || model.EntityKinds["artist"].FreeTextRoles {
			t.Fatalf("content model entity kinds: %+v", model.EntityKinds)
		}
		_, err = staff.PutVersionEntities(ctx, version, entities.ContentEntities{Memberships: []entities.Membership{
			{EntityID: voice, Role: " " + sister + "　"}, {EntityID: voice, Role: "レゼ"}, {EntityID: voice, Role: longest},
		}}, ck.PutVersionEntitiesQuery{})
		must(t, err)
		if got := roles(t, gallery.ID, version); !reflect.DeepEqual(got, written) {
			t.Fatalf("version credits = %q; want %q", got, written)
		}
		// One member per page: the cursor carries a free-text role.
		members := []string{}
		cursor := ""
		for range len(written) + 1 {
			page, err := staff.GetEntityMembers(ctx, string(voice), ck.GetEntityMembersQuery{Cursor: cursor, Limit: 1})
			must(t, err)
			for _, m := range page.Members {
				members = append(members, m.Role)
			}
			if cursor = page.NextCursor; cursor == "" {
				break
			}
		}
		slices.Sort(members)
		if !reflect.DeepEqual(members, written) {
			t.Fatalf("entity members = %q; want %q", members, written)
		}
	})

	t.Run("CK-J16-S14_an_imported_free_text_role_round_trips_and_replays_unchanged", func(t *testing.T) {
		credit := func(role string) importer.MembershipRecord {
			return importer.MembershipRecord{Entity: importer.Ref{ExternalID: "voice"}, Version: &importer.Ref{ExternalID: "gallery/en"}, Role: role}
		}
		batch := importer.Batch{Source: "free-text-roles",
			Entities: []importer.EntityRecord{{ExternalID: "voice", Kind: "voice_actor", Slug: "voice-imported", Names: []entities.Name{{Language: "en", Kind: "name", Name: "Voice Imported"}}}},
			Contents: []importer.ContentRecord{{ExternalID: "gallery", Kind: "gallery", State: catalog.StateDraft, Access: &access.Rule{Level: access.Public},
				Versions: []importer.VersionRecord{{ExternalID: "gallery/en", Languages: []string{"en"}, State: catalog.StateDraft, Text: map[string]catalog.VersionText{"en": {Title: "Imported credits"}}}}}},
			Memberships: []importer.MembershipSet{{Content: importer.Ref{ExternalID: "gallery"}, Kinds: []string{"voice_actor"},
				Memberships: []importer.MembershipRecord{credit(sister), credit("Reze")}}},
		}
		res, err := admin.PostImport(ctx, batch)
		must(t, err)
		if len(res.Failed) != 0 || res.Written[importer.SectionMemberships] != 1 {
			t.Fatalf("import: %+v", res)
		}
		content, imported := res.IDs[importer.RecordContent]["gallery"], res.IDs[importer.RecordVersion]["gallery/en"]
		want := []string{sister, "Reze"}
		if got := roles(t, content, imported); !reflect.DeepEqual(got, want) {
			t.Fatalf("imported credits = %q; want %q", got, want)
		}
		// Written counts accepted records; a replay equal to what is stored,
		// padding trimmed, leaves the rows untouched (their xmin).
		rowVersions := func(t *testing.T) string {
			t.Helper()
			var v string
			must(t, w.pool.QueryRow(ctx, `SELECT coalesce(string_agg(xmin::text, ',' ORDER BY role), '') FROM `+
				pgx.Identifier{w.schema, "content_memberships"}.Sanitize()+` WHERE version_id = $1`, imported).Scan(&v))
			return v
		}
		before := rowVersions(t)
		replay := importer.Batch{Source: batch.Source, Memberships: []importer.MembershipSet{{Content: importer.Ref{ExternalID: "gallery"}, Kinds: []string{"voice_actor"},
			Memberships: []importer.MembershipRecord{credit("Reze"), credit(" " + sister + " ")}}}}
		res, err = admin.PostImport(ctx, replay)
		must(t, err)
		if len(res.Failed) != 0 || res.Written[importer.SectionMemberships] != 1 {
			t.Fatalf("replay: %+v", res)
		}
		if after := rowVersions(t); strings.Count(before, ",") != 1 || after != before {
			t.Fatalf("replaying unchanged credits rewrote them: row versions %q, then %q", before, after)
		}
		replay.Memberships = []importer.MembershipSet{{Content: importer.Ref{ExternalID: "gallery"}, Kinds: []string{"voice_actor"},
			Memberships: []importer.MembershipRecord{credit(sister), credit(longest + "声")}}}
		res, err = admin.PostImport(ctx, replay)
		must(t, err)
		if got := importFailures(res); !reflect.DeepEqual(got, []importFailure{{importer.SectionMemberships, 0, importer.CodeInvalid}}) || !strings.Contains(res.Failed[0].Error, "at most 100 characters") {
			t.Fatalf("over-long imported role: %+v", res)
		}
		if got := roles(t, content, imported); !reflect.DeepEqual(got, want) {
			t.Fatalf("a refused import changed credits to %q", got)
		}
	})

	t.Run("CK-J16-S15_a_declared_kind_still_refuses_an_undeclared_role", func(t *testing.T) {
		_, err := staff.PostEntityMembers(ctx, string(artist), []entities.Membership{{ContentID: gallery.ID, Role: sister}})
		refused(t, err, `artist groups have no role "Little Sister"`)
		_, err = staff.PostEntityMembers(ctx, string(artist), []entities.Membership{{ContentID: gallery.ID, Role: "publisher"}})
		must(t, err)
		got, err := staff.GetContentEntities(ctx, gallery.ID, ck.GetContentEntitiesQuery{})
		must(t, err)
		var artistRoles []string
		for _, m := range got.Memberships {
			if m.EntityID == artist {
				artistRoles = append(artistRoles, m.Role)
			}
		}
		if !reflect.DeepEqual(artistRoles, []string{"publisher"}) {
			t.Fatalf("artist roles = %q; want [publisher]", artistRoles)
		}
	})

	t.Run("CK-J16-S15_over_long_and_control_character_roles_are_refused", func(t *testing.T) {
		for role, rule := range map[string]string{
			longest + "声":        "at most 100 characters",
			"Little\nSister":     "without control characters",
			"Little\tSister":     "without control characters",
			"Little\x00Sister":   "without control characters",
			"Little\u0085Sister": "without control characters",
			"Little Sister":      "without control characters",
			"Little Sister\x7f!": "without control characters",
		} {
			_, err := staff.PutVersionEntities(ctx, version, entities.ContentEntities{Memberships: []entities.Membership{{EntityID: voice, Role: sister}, {EntityID: voice, Role: role}}}, ck.PutVersionEntitiesQuery{})
			refused(t, err, rule)
			_, err = staff.PostEntityMembers(ctx, string(voice), []entities.Membership{{VersionID: version, Role: role}})
			refused(t, err, rule)
		}
		if got := roles(t, gallery.ID, version); !reflect.DeepEqual(got, written) {
			t.Fatalf("refused writes changed credits to %q", got)
		}
	})

	t.Run("CK-J16-S16_a_public_read_returns_each_memberships_role", func(t *testing.T) {
		made, err := staff.PostEntities(ctx, []entities.EntityInput{
			{Kind: "performer", Slug: "performer-one", Names: []entities.Name{{Language: "en", Kind: "name", Name: "Performer One"}}},
			{Kind: "performer", Slug: "performer-two", Names: []entities.Name{{Language: "en", Kind: "name", Name: "Performer Two"}}},
		})
		must(t, err)
		ids := map[string]entities.EntityID{}
		for _, e := range made {
			ids[e.Slug] = e.ID
		}
		item := publishedArticle(t, a, "Publicly credited")
		_, err = admin.PutContentEntitiesShared(ctx, item.ID, entities.ContentEntities{Memberships: []entities.Membership{
			{EntityID: ids["performer-one"], Role: "レゼ"}, {EntityID: ids["performer-one"], Role: sister},
			{EntityID: ids["performer-two"]}, {EntityID: artist, Role: "publisher"},
		}}, ck.PutContentEntitiesSharedQuery{})
		must(t, err)
		// Anonymous, raw: a membership without a role has no role field.
		res, err := http.Get(a.server.URL + "/content/v1/contents/" + item.ID)
		must(t, err)
		defer res.Body.Close()
		body, err := io.ReadAll(res.Body)
		must(t, err)
		var read struct {
			Entities []map[string]any `json:"entities"`
		}
		if res.StatusCode != http.StatusOK {
			t.Fatalf("public read: %d %s", res.StatusCode, body)
		}
		must(t, json.Unmarshal(body, &read))
		got := []string{}
		for _, e := range read.Entities {
			role, has := e["role"]
			got = append(got, fmt.Sprintf("%v %v %v", e["slug"], has, role))
		}
		want := []string{"artist-one true publisher", "performer-one true Little Sister", "performer-one true レゼ", "performer-two false <nil>"}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("public entities = %q; want %q", got, want)
		}
	})

	t.Run("CK-J16-S15_a_kind_declares_roles_or_free_text_roles_not_both", func(t *testing.T) {
		var decoded kinds.Config
		must(t, yaml.Unmarshal([]byte("entity_kinds:\n  voice_actor: {route: voice-actors, membership_scopes: [version], free_text_roles: true}\n"), &decoded))
		if !decoded.EntityKinds["voice_actor"].FreeTextRoles {
			t.Fatalf("free_text_roles did not decode: %+v", decoded.EntityKinds)
		}
		both := a.cfg.Content
		both.EntityKinds = maps.Clone(both.EntityKinds)
		va := both.EntityKinds["voice_actor"]
		va.Roles = []string{"lead"}
		both.EntityKinds["voice_actor"] = va
		if err := both.Validate(); !errors.Is(err, kinds.ErrInvalid) || !strings.Contains(err.Error(), "voice_actor declares roles and free_text_roles") {
			t.Fatalf("roles with free_text_roles: %v", err)
		}
	})
}

func TestImportSplitMembershipPositionLockOrder(t *testing.T) {
	w := newWorld(t, func(cfg *ck.Config) {
		cfg.Content.EntityKinds["collection"] = kinds.EntityKind{Route: "collections", Ordered: true}
		article := cfg.Content.Kinds["article"]
		article.Entities = []string{"collection"}
		cfg.Content.Kinds["article"] = article
	})
	a := w.apps[0]
	admin := a.engine.Client()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	groups, err := admin.PostEntities(ctx, []entities.EntityInput{
		{Kind: "collection", Slug: "low", Names: []entities.Name{{Language: "en", Name: "Low"}}},
		{Kind: "collection", Slug: "high", Names: []entities.Name{{Language: "en", Name: "High"}}},
	})
	must(t, err)
	low, high := string(groups[0].ID), string(groups[1].ID)
	if low > high {
		low, high = high, low
	}
	first := publishedArticle(t, a, "First subset")
	second := publishedArticle(t, a, "Second subset")
	bad := publishedArticle(t, a, "Refused membership")
	other := publishedArticle(t, a, "Concurrent import")
	set := func(contentID string, ids ...string) importer.MembershipSet {
		out := importer.MembershipSet{Content: importer.Ref{ID: contentID}, Kinds: []string{"collection"}}
		for _, id := range ids {
			out.Memberships = append(out.Memberships, importer.MembershipRecord{Entity: importer.Ref{ID: id}})
		}
		return out
	}
	refused := set(bad.ID, low)
	refused.Memberships[0].Role = "undeclared"
	batch := importer.Batch{Source: "split-position", Memberships: []importer.MembershipSet{
		set(first.ID, high), set(second.ID, low), refused,
	}}
	concurrent := importer.Batch{Source: "concurrent-position", Memberships: []importer.MembershipSet{set(other.ID, low, high)}}

	gate := w.schema + ":split-position"
	holder, err := w.pool.Acquire(ctx)
	must(t, err)
	defer holder.Release()
	_, err = holder.Exec(ctx, "SELECT pg_advisory_lock(hashtextextended($1,0))", gate)
	must(t, err)
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = holder.Exec(cleanup, "SELECT pg_advisory_unlock(hashtextextended($1,0))", gate)
	}()
	qs := pgx.Identifier{w.schema}.Sanitize()
	_, err = w.pool.Exec(ctx, fmt.Sprintf(`CREATE FUNCTION %[1]s.critical_split_position() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN PERFORM pg_advisory_xact_lock(hashtextextended(TG_ARGV[0],0)); RETURN NEW; END$$;
CREATE TRIGGER critical_split_position AFTER INSERT ON %[1]s.content_memberships FOR EACH ROW
 WHEN (NEW.content_id = '%[2]s') EXECUTE FUNCTION %[1]s.critical_split_position('%[3]s')`, qs, first.ID, gate))
	must(t, err)
	blockedBy := func(pid uint32) uint32 {
		t.Helper()
		var waiter uint32
		waitForWithin(t, 10*time.Second, func() bool {
			must(t, w.pool.QueryRow(ctx, `SELECT coalesce(min(pid),0) FROM pg_stat_activity WHERE $1=ANY(pg_blocking_pids(pid))`, pid).Scan(&waiter))
			return waiter != 0
		})
		return waiter
	}
	type outcome struct {
		result importer.Result
		err    error
	}
	run := func(batch importer.Batch) <-chan outcome {
		done := make(chan outcome, 1)
		go func() {
			result, err := admin.PostImport(ctx, batch)
			done <- outcome{result, err}
		}()
		return done
	}
	split := run(batch)
	splitPID := blockedBy(holder.Conn().PgConn().PID())
	parallel := run(concurrent)
	parallelPID := blockedBy(splitPID)
	var positionHeld bool
	must(t, w.pool.QueryRow(ctx, `SELECT EXISTS (
SELECT 1 FROM pg_locks WHERE pid=$1 AND locktype='advisory' AND granted
 AND classid::bigint=(hashtextextended($2,0)>>32 & 4294967295)
 AND objid::bigint=(hashtextextended($2,0) & 4294967295) AND objsubid=1)`,
		parallelPID, "contentkit:groups:positions:"+a.cfg.Scope.AppID.String()+":"+low).Scan(&positionHeld))
	_, err = holder.Exec(ctx, "SELECT pg_advisory_unlock(hashtextextended($1,0))", gate)
	must(t, err)
	x, y := <-split, <-parallel
	t.Logf("concurrent import held lower position lock while waiting: %t; split: %+v; concurrent: %+v", positionHeld, x, y)
	must(t, x.err)
	must(t, y.err)
	if positionHeld || x.result.Written[importer.SectionMemberships] != 2 || len(x.result.Failed) != 1 ||
		x.result.Failed[0].Index != 2 || x.result.Failed[0].Code != importer.CodeInvalid ||
		y.result.Written[importer.SectionMemberships] != 1 || len(y.result.Failed) != 0 {
		t.Fatal("expected ordered lock acquisition and only the undeclared role to fail")
	}
}

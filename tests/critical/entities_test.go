package critical_test

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/authkit/authtest"
	"github.com/open-rails/authkit/iam"
	ck "github.com/open-rails/contentkit"
	ckauth "github.com/open-rails/contentkit/adapters/authkit"
	"github.com/open-rails/contentkit/catalog"
	"github.com/open-rails/contentkit/channels"
	"github.com/open-rails/contentkit/entities"
	"github.com/open-rails/contentkit/importer"
	"github.com/open-rails/contentkit/kinds"
)

func ownedChannel(t *testing.T, w *world, a *application, title string) (authtest.User, string, channels.Channel) {
	t.Helper()
	user := authtest.NewUser(t, a.tenant)
	user.TOTP = authtest.EnrollTOTP(t, a.tenant, user)
	token := authtest.SignIn(t, a.tenant, user).AccessToken
	created, err := a.client(token).PostChannels(t.Context(), channels.Input{Slug: "channel-" + user.ID, Names: []entities.Name{{Language: "en", Kind: "name", Name: title}}})
	must(t, err)
	if created.OwnerUserID != user.ID || created.AuthScope == "" {
		t.Fatalf("owned channel fixture has wrong authority: %+v", created)
	}
	return user, token, created
}

func TestEntityConcurrentOwnershipAndStaleScopes(t *testing.T) {
	w := newWorld(t)
	a := w.apps[0]
	t.Run("CK-J16-S02_concurrent_creation_commits_one_owner_slot", func(t *testing.T) {
		owner := authtest.NewUser(t, a.tenant)
		owner.TOTP = authtest.EnrollTOTP(t, a.tenant, owner)
		token := authtest.SignIn(t, a.tenant, owner).AccessToken
		client := a.client(token)
		type result struct {
			channel channels.Channel
			err     error
		}
		results, start := make(chan result, 4), make(chan struct{})
		for i := range 4 {
			go func() {
				<-start
				rows, err := client.PostChannels(t.Context(), channels.Input{Slug: fmt.Sprintf("raced-%s-%d", owner.ID, i), Names: []entities.Name{{Language: "en", Kind: "name", Name: "Concurrent owner slot"}}})
				results <- result{rows, err}
			}()
		}
		close(start)
		var winner channels.Channel
		successes := 0
		for range 4 {
			r := <-results
			if r.err != nil {
				requireError(t, r.err, 409, "limit_reached")
				continue
			}
			if r.channel.ID == "" {
				t.Fatalf("unexpected race result: %+v", r.channel)
			}
			successes++
			winner = r.channel
		}
		if successes != 1 {
			t.Fatalf("concurrent max-per-owner admitted %d entities", successes)
		}
		mine, err := client.GetMeChannels(t.Context(), ck.GetMeChannelsQuery{})
		must(t, err)
		if len(mine.Channels) != 1 || mine.Channels[0].ID != winner.ID {
			t.Fatalf("race left more than the winner: %+v", mine)
		}
		groupID, err := ckauth.ChannelScopeID(*a.cfg.Scope, winner.AuthScope)
		must(t, err)
		memberships, err := w.auth.Groups().Memberships(t.Context(), iam.UserSubject(owner.ID), iam.PageRequest{Limit: 100})
		must(t, err)
		channelCount := 0
		for _, membership := range memberships.Items {
			if membership.Group.Persona.String() == "channel" {
				channelCount++
				if membership.Group.ID != groupID {
					t.Fatalf("rejected creation provisioned an extra group: %+v", membership.Group)
				}
			}
		}
		if channelCount != 1 {
			t.Fatalf("race provisioned %d channel memberships", channelCount)
		}
	})
	t.Run("CK-J03-S06_CK-J16-S03_deleted_and_rebound_scope_refuses_existing_editor", func(t *testing.T) {
		_, _, entity := ownedChannel(t, w, a, "Stale authority")
		writer, token := w.person(t, 0)
		id, err := ckauth.ChannelScopeID(*a.cfg.Scope, entity.AuthScope)
		must(t, err)
		group := iam.GroupByID(id)
		authtest.GrantRole(t, w.tenant[0], group, iam.UserSubject(writer.ID), w.channelWriter)
		client := a.client(token)
		input := catalog.ContentInput{Kind: "article", ChannelID: string(entity.ID), Versions: []catalog.VersionInput{{Languages: []string{"en"}, Text: map[string]catalog.VersionText{"en": {Title: "Before scope retirement"}}}}}
		created, err := client.PostContents(t.Context(), input)
		must(t, err)
		must(t, w.auth.Groups().Delete(t.Context(), group))
		_, err = client.PostContents(t.Context(), input)
		// Current catalog contract reports an unresolved bound scope as
		// unavailable, while ordinary insufficient permissions are forbidden.
		requireError(t, err, 503, "unavailable")
		must(t, w.auth.Groups().Purge(t.Context(), group))
		foreignOwner, _ := w.person(t, 1)
		persona, err := w.auth.Persona("channel")
		must(t, err)
		foreign := iam.UserSubject(foreignOwner.ID)
		foreignTenant, err := iam.ParseTenantID(w.apps[2].cfg.Scope.TenantID.String())
		must(t, err)
		_, err = w.auth.Groups().Create(t.Context(), iam.NewGroup{ID: id, Persona: persona, TenantID: foreignTenant, Owner: &foreign})
		must(t, err)
		_, err = client.PostContents(t.Context(), input)
		requireError(t, err, 503, "unavailable")
		// Even a real grant in the recreated foreign group is not authority
		// over the app's content scope.
		foreignToken := authtest.SignIn(t, w.tenant[1], foreignOwner).AccessToken
		permission, err := w.auth.Permission("channel:content:write")
		must(t, err)
		allowed, err := w.auth.Can(t.Context(), authtest.Identity(t, w.tenant[1], foreignToken), group, permission)
		must(t, err)
		if !allowed {
			t.Fatal("foreign group owner lacked the positive-control permission")
		}
		_, err = a.client(foreignToken).PostContents(t.Context(), input)
		// This actor is not a tenant member, so creation is denied before the
		// unresolved local channel binding is consulted. Its foreign owner grant
		// above is a positive control, never authority in this app.
		requireError(t, err, 403, "forbidden")
		current, err := a.engine.Client().GetContent(t.Context(), created.ID, ck.GetContentQuery{})
		must(t, err)
		if current.ChannelID != string(entity.ID) || current.Title != "Before scope retirement" {
			t.Fatalf("refused stale writes changed content: %+v", current)
		}
		unchanged, err := a.engine.Client().GetManage(t.Context(), ck.GetManageQuery{Q: "Before scope retirement"})
		must(t, err)
		if len(unchanged) != 1 || unchanged[0].ID != created.ID {
			t.Fatalf("refused stale writes created extra content: %+v", unchanged)
		}
	})
}

func TestStaffEntityEditing(t *testing.T) {
	w := newWorld(t, func(cfg *ck.Config) {
		cfg.Content.Languages = append(cfg.Content.Languages, "fr")
		cfg.Content.EntityKinds["series"] = kinds.EntityKind{}
		cfg.Content.EntityKinds["character"] = kinds.EntityKind{Parent: "series", ScopedBy: "series"}
		cfg.Content.EntityKinds["tag"] = kinds.EntityKind{Creatable: true}
		article := cfg.Content.Kinds["article"]
		article.Entities = []string{"tag"}
		cfg.Content.Kinds["article"] = article
	})
	admin := w.apps[0].engine.Client()
	create := func(t *testing.T, in ...entities.EntityInput) []entities.Entity {
		t.Helper()
		got, err := admin.PostEntities(t.Context(), in)
		must(t, err)
		return got
	}
	t.Run("CK-J03-S77_merge_explains_scoped_slug_collision", func(t *testing.T) {
		series := create(t, entities.EntityInput{Kind: "series", Slug: "source-series"}, entities.EntityInput{Kind: "series", Slug: "survivor-series"})
		create(t, entities.EntityInput{Kind: "character", Slug: "shared-character", ScopeID: series[0].ID},
			entities.EntityInput{Kind: "character", Slug: "shared-character", ScopeID: series[1].ID})
		_, err := admin.PostEntityMerge(t.Context(), string(series[0].ID), entities.MergeInput{Into: series[1].ID})
		requireError(t, err, 409, "conflict")
		if !strings.Contains(err.Error(), "two entities share a slug") {
			t.Fatalf("merge did not explain the slug collision: %v", err)
		}
	})
	t.Run("CK-J03-S78_edit_and_delete_children_of_deleted_series", func(t *testing.T) {
		series := create(t, entities.EntityInput{Kind: "series", Slug: "old-series"}, entities.EntityInput{Kind: "series", Slug: "new-series"})
		children := create(t, entities.EntityInput{Kind: "character", Slug: "edit-child", ScopeID: series[0].ID, ParentID: series[0].ID},
			entities.EntityInput{Kind: "character", Slug: "delete-child", ScopeID: series[0].ID, ParentID: series[0].ID})
		_, err := admin.DeleteEntity(t.Context(), string(series[0].ID))
		must(t, err)
		slug := "edited-child"
		edited, err := admin.PatchEntity(t.Context(), string(children[0].ID), entities.EntityUpdate{Slug: &slug})
		if err != nil || edited.Slug != slug || edited.ParentID != series[0].ID || edited.ScopeID != series[0].ID {
			t.Errorf("edit with stale links: %+v, %v", edited, err)
		}
		deleted, err := admin.DeleteEntity(t.Context(), string(children[1].ID))
		if err != nil || deleted.State != entities.StateDeleted {
			t.Errorf("delete with stale links: %+v, %v", deleted, err)
		}
		active := entities.StateActive
		_, err = admin.PatchEntity(t.Context(), string(children[1].ID), entities.EntityUpdate{State: &active})
		requireError(t, err, 400, "invalid_request")
		_, err = admin.PatchEntity(t.Context(), string(children[0].ID), entities.EntityUpdate{ParentID: &series[1].ID})
		if err != nil {
			t.Errorf("move parent with stale scope: %v", err)
		}
		_, err = admin.PatchEntity(t.Context(), string(children[0].ID), entities.EntityUpdate{ParentID: &series[0].ID})
		requireError(t, err, 400, "invalid_request")
		_, err = admin.PostEntities(t.Context(), []entities.EntityInput{{Kind: "character", Slug: "new-child", ScopeID: series[0].ID}})
		requireError(t, err, 400, "invalid_request")
	})
	t.Run("CK-J03-S79_merge_moves_text_canonical_names_and_memberships", func(t *testing.T) {
		sourceText := entities.Text{Language: "de", Description: "Alter Text", SortKey: "Alt"}
		keptText := entities.Text{Language: "en", Description: "Surviving text"}
		tags := create(t, entities.EntityInput{Kind: "tag", Slug: "merge-source", Names: []entities.Name{
			{Language: "en", Kind: "name", Name: "Source"}, {Language: "de", Kind: "name", Name: "Quelle"}, {Language: "fr", Kind: "name", Name: "Origine"},
		}, Text: []entities.Text{{Language: "en", Description: "Old text"}, sourceText}},
			entities.EntityInput{Kind: "tag", Slug: "merge-survivor", Names: []entities.Name{
				{Language: "en", Kind: "name", Name: "Survivor"}, {Language: "de", Kind: "alias", Name: "quelle"},
			}, Text: []entities.Text{keptText}})
		item, err := admin.PostContents(t.Context(), catalog.ContentInput{Kind: "article"})
		must(t, err)
		for _, tag := range tags {
			_, err := admin.PostEntityMembers(t.Context(), string(tag.ID), []entities.Membership{{ContentID: item.ID}})
			must(t, err)
		}
		report, err := admin.PostEntityMerge(t.Context(), string(tags[0].ID), entities.MergeInput{Into: tags[1].ID})
		must(t, err)
		if report.MembershipsMoved != 1 {
			t.Errorf("memberships moved = %d, want 1 including the duplicate", report.MembershipsMoved)
		}
		if report.NamesMoved != 2 {
			t.Errorf("names moved = %d, want 2 newly inserted names", report.NamesMoved)
		}
		got, err := admin.GetManageEntity(t.Context(), string(tags[1].ID), ck.GetManageEntityQuery{})
		must(t, err)
		for _, name := range []entities.Name{
			{Language: "en", Kind: "name", Name: "Survivor"}, {Language: "en", Kind: "alias", Name: "Source"},
			{Language: "de", Kind: "name", Name: "Quelle"}, {Language: "fr", Kind: "name", Name: "Origine"},
		} {
			if !slices.Contains(got.Names, name) {
				t.Errorf("missing name %+v after merge: %+v", name, got.Names)
			}
		}
		if len(got.Text) != 2 || !slices.Contains(got.Text, sourceText) || !slices.Contains(got.Text, keptText) {
			t.Errorf("survivor text after merge: %+v", got.Text)
		}
		var remaining int
		must(t, w.pool.QueryRow(t.Context(), `SELECT count(*) FROM `+pgx.Identifier{w.schema, "content_entity_text"}.Sanitize()+
			` WHERE tenant_id=$1 AND entity_id=$2`, w.apps[0].cfg.Scope.AppID.String(), tags[0].ID).Scan(&remaining))
		if remaining != 0 {
			t.Errorf("source still has %d text rows after merge", remaining)
		}
	})
	t.Run("CK-J03-S80_names_need_text_after_normalization", func(t *testing.T) {
		tag := create(t, entities.EntityInput{Kind: "tag", Slug: "names"})[0]
		item, err := admin.PostContents(t.Context(), catalog.ContentInput{Kind: "article"})
		must(t, err)
		for i, value := range []string{"\u200b", "\u0301"} {
			refused := func(path string, err error) {
				var got *ck.Error
				if !errors.As(err, &got) || got.Status != 400 || got.Code != "invalid_request" {
					t.Errorf("%s with name %q: got %v, want 400 invalid_request", path, value, err)
				}
			}
			names := []entities.Name{{Language: "en", Kind: "name", Name: value}}
			_, err := admin.PutContentEntitiesShared(t.Context(), item.ID, entities.ContentEntities{
				Create: []entities.NewEntity{{Kind: "tag", Name: value}},
			}, ck.PutContentEntitiesSharedQuery{})
			refused("name-linked create", err)
			_, err = admin.PostEntities(t.Context(), []entities.EntityInput{{Kind: "tag", Slug: fmt.Sprintf("invalid-%d", i), Names: names}})
			refused("entity create", err)
			_, err = admin.PatchEntity(t.Context(), string(tag.ID), entities.EntityUpdate{Names: names})
			refused("entity patch", err)
			_, err = admin.PutEntityNames(t.Context(), string(tag.ID), names)
			refused("replace names", err)
			_, err = admin.PostEntityNames(t.Context(), string(tag.ID), names)
			refused("add names", err)
		}
	})
}

func TestOwnedEntityAuthority(t *testing.T) {
	w := newWorld(t)
	a := w.apps[0]
	t.Run("CK-J16-S01_created_scope_belongs_to_exact_tenant_and_app", func(t *testing.T) {
		owner, token, entity := ownedChannel(t, w, a, "one channel")
		id, err := ckauth.ChannelScopeID(*a.cfg.Scope, entity.AuthScope)
		must(t, err)
		group, err := w.auth.Groups().Get(t.Context(), iam.GroupByID(id))
		must(t, err)
		if group.TenantID.String() != a.cfg.Scope.TenantID.String() || group.Persona.String() != "channel" {
			t.Fatalf("provisioned scope has wrong ownership: %+v", group)
		}
		managed, err := a.engine.Client().GetManageChannels(t.Context(), ck.GetManageChannelsQuery{})
		must(t, err)
		if len(managed.Channels) != 1 || managed.Channels[0].ID != entity.ID {
			t.Fatalf("management list lost its actual entity: %+v", managed)
		}
		_, err = a.client(token).GetManageChannels(t.Context(), ck.GetManageChannelsQuery{})
		requireError(t, err, 403, "forbidden")
		foreign, err := w.apps[1].engine.Client().GetManageChannels(t.Context(), ck.GetManageChannelsQuery{})
		must(t, err)
		if len(foreign.Channels) != 0 {
			t.Fatal("management entity listing crossed app boundary")
		}
		_, err = w.apps[1].client(token).PatchChannel(t.Context(), string(entity.ID), channels.Update{Text: []entities.Text{{Language: "en", Description: "cross-app edit"}}})
		requireError(t, err, 404, "not_found")
		current, err := a.client(token).GetChannel(t.Context(), string(entity.ID), ck.GetChannelQuery{})
		must(t, err)
		if current.OwnerUserID != owner.ID {
			t.Fatal("cross-app request changed the entity")
		}
		for _, text := range current.Text {
			if text.Description == "cross-app edit" {
				t.Fatal("cross-app request changed entity description")
			}
		}
	})
	t.Run("CK-J16-S02_creation_limit_is_enforced_without_extra_entity", func(t *testing.T) {
		_, token, entity := ownedChannel(t, w, a, "limited channel")
		_, err := a.client(token).PostChannels(t.Context(), channels.Input{Slug: "extra-" + entity.OwnerUserID, Names: []entities.Name{{Language: "en", Kind: "name", Name: "second must fail"}}})
		requireError(t, err, 409, "limit_reached")
		mine, err := a.client(token).GetMeChannels(t.Context(), ck.GetMeChannelsQuery{})
		must(t, err)
		if len(mine.Channels) != 1 || mine.Channels[0].ID != entity.ID {
			t.Fatalf("failed second creation changed ownership listing: %+v", mine)
		}
	})
	t.Run("CK-J03-S02_entity_writer_does_not_write_another_entity", func(t *testing.T) {
		_, _, first := ownedChannel(t, w, a, "writer target")
		_, _, other := ownedChannel(t, w, a, "other target")
		writer, token := w.person(t, 0)
		group, err := ckauth.ChannelScopeID(*a.cfg.Scope, first.AuthScope)
		must(t, err)
		authtest.GrantRole(t, w.tenant[0], iam.GroupByID(group), iam.UserSubject(writer.ID), w.channelWriter)
		input := catalog.ContentInput{Kind: "article", ChannelID: string(first.ID), Versions: []catalog.VersionInput{{Languages: []string{"en"}, Text: map[string]catalog.VersionText{"en": {Title: "Scoped work"}}}}}
		created, err := a.client(token).PostContents(t.Context(), input)
		must(t, err)
		if created.ChannelID != string(first.ID) {
			t.Fatal("scoped write changed its owner")
		}
		input.ChannelID = string(other.ID)
		_, err = a.client(token).PostContents(t.Context(), input)
		requireError(t, err, 403, "forbidden")
		rows, err := a.engine.Client().GetManage(t.Context(), ck.GetManageQuery{Q: "Scoped work"})
		must(t, err)
		if len(rows) != 1 || rows[0].ID != created.ID || rows[0].ChannelID != string(first.ID) {
			t.Fatalf("refused cross-entity write changed content: %+v", rows)
		}
	})
	t.Run("CK-J16-S04_deletion_retires_scope_and_owned_content", func(t *testing.T) {
		startPublicationRuntime(t, a)
		_, token, entity := ownedChannel(t, w, a, "retirement")
		item, err := a.client(token).PostContents(t.Context(), catalog.ContentInput{Kind: "article", ChannelID: string(entity.ID), Versions: []catalog.VersionInput{{Languages: []string{"en"}, Text: map[string]catalog.VersionText{"en": {Title: "Channel article"}}}}})
		must(t, err)
		_, err = a.client(token).PostContentPublish(t.Context(), item.ID, catalog.PublishInput{})
		must(t, err)
		awaitEditionPublication(t, a, a.engine.Client(), item.ID, item.Versions[0].ID)
		_, err = a.client("").GetContent(t.Context(), item.ID, ck.GetContentQuery{})
		must(t, err) // deletion must hide content that was actually published
		err = a.client(token).DeleteChannel(t.Context(), string(entity.ID))
		must(t, err)
		_, err = a.client("").GetContent(t.Context(), item.ID, ck.GetContentQuery{})
		requireError(t, err, 404, "not_found")
		id, err := ckauth.ChannelScopeID(*a.cfg.Scope, entity.AuthScope)
		must(t, err)
		group, err := w.auth.Groups().Get(t.Context(), iam.GroupByID(id))
		must(t, err)
		if group.DeletedAt == nil {
			t.Fatal("deleted entity kept its authorization scope live")
		}
	})
	t.Run("CK-J16-S05_restore_does_not_widen_scope_or_change_owner", func(t *testing.T) {
		owner, token, entity := ownedChannel(t, w, a, "restoration authority")
		id, err := ckauth.ChannelScopeID(*a.cfg.Scope, entity.AuthScope)
		must(t, err)
		groupRef := iam.GroupByID(id)
		editor, editorToken := w.person(t, 0)
		authtest.GrantRole(t, w.tenant[0], groupRef, iam.UserSubject(editor.ID), w.channelWriter)
		write, err := w.auth.Permission("channel:content:write")
		must(t, err)
		canWrite := func(credential string) bool {
			t.Helper()
			allowed, err := w.auth.Can(t.Context(), authtest.Identity(t, w.tenant[0], credential), groupRef, write)
			must(t, err)
			return allowed
		}
		if !canWrite(editorToken) {
			t.Fatal("old editor lacks positive-control grant before retirement")
		}
		err = a.client(token).DeleteChannel(t.Context(), string(entity.ID))
		must(t, err)
		retired, err := w.auth.Groups().Get(t.Context(), groupRef)
		must(t, err)
		if retired.DeletedAt == nil || canWrite(token) || canWrite(editorToken) {
			t.Fatal("deletion did not retire channel authority")
		}
		active := entities.State("active")
		_, err = a.client(token).PatchChannel(t.Context(), string(entity.ID), channels.Update{State: &active})
		requireError(t, err, 403, "forbidden")
		// owner_user_id is attribution, not a grant to resurrect a retired scope.
		var state, storedOwner, scope string
		err = w.pool.QueryRow(t.Context(), `SELECT state,coalesce(owner_user_id,''),coalesce(auth_scope,'') FROM `+
			pgx.Identifier{w.schema, "content_entities"}.Sanitize()+` WHERE tenant_id=$1 AND id=$2`, a.cfg.Scope.AppID.String(), string(entity.ID)).Scan(&state, &storedOwner, &scope)
		must(t, err)
		if state != "deleted" || storedOwner != owner.ID || scope != "" {
			t.Fatalf("refused self-restore changed channel state: state=%s owner=%s scope=%s", state, storedOwner, scope)
		}
		stillRetired, err := w.auth.Groups().Get(t.Context(), groupRef)
		must(t, err)
		if stillRetired.DeletedAt == nil || !stillRetired.DeletedAt.Equal(*retired.DeletedAt) {
			t.Fatal("refused self-restore changed the retired authorization group")
		}
		// A still-authorized host explicitly restores the entity and provisions
		// a fresh owner role; old team grants must not return with it.
		restored, err := a.engine.Client().PatchChannel(t.Context(), string(entity.ID), channels.Update{State: &active})
		must(t, err)
		if restored.OwnerUserID != owner.ID || restored.AuthScope != entity.AuthScope {
			t.Fatalf("restore changed authority: %+v", restored)
		}
		id, err = ckauth.ChannelScopeID(*a.cfg.Scope, restored.AuthScope)
		must(t, err)
		group, err := w.auth.Groups().Get(t.Context(), iam.GroupByID(id))
		must(t, err)
		if group.DeletedAt != nil || group.TenantID.String() != a.cfg.Scope.TenantID.String() {
			t.Fatalf("restored scope not active in original tenant: %+v", group)
		}
		if !canWrite(token) || canWrite(editorToken) {
			t.Fatal("explicit restore failed to grant the owner or resurrected retired team authority")
		}
		item, err := a.client(token).PostContents(t.Context(), catalog.ContentInput{Kind: "article", ChannelID: string(entity.ID), Versions: []catalog.VersionInput{{Languages: []string{"en"}, Text: map[string]catalog.VersionText{"en": {Title: "Restored owner's work"}}}}})
		must(t, err)
		if item.ChannelID != string(entity.ID) {
			t.Fatal("restored owner lost authoring capability")
		}
		_, outsider := w.person(t, 0)
		_, err = a.client(outsider).PatchChannel(t.Context(), string(entity.ID), channels.Update{Text: []entities.Text{{Language: "en", Description: "unauthorized"}}})
		requireError(t, err, 403, "forbidden")
	})
}

func TestEntityNameLanguages(t *testing.T) {
	w := newWorld(t, func(cfg *ck.Config) {
		cfg.Content.EntityKinds["collection"] = kinds.EntityKind{Route: "collections"}
	})
	admin, ctx := w.apps[0].engine.Client(), t.Context()
	in := entities.EntityInput{Kind: "collection", Slug: "accepted-language",
		Names: []entities.Name{{Language: " DE ", Kind: entities.NameCanonical, Name: "Sammlung"}}}
	created, err := admin.PostEntities(ctx, []entities.EntityInput{in})
	must(t, err)
	t.Run("create", func(t *testing.T) {
		in.Slug = "unconfigured-language"
		in.Names = []entities.Name{{Language: "fr", Kind: entities.NameCanonical, Name: "Collection"}}
		_, err := admin.PostEntities(ctx, []entities.EntityInput{in})
		requireError(t, err, 400, ck.CodeInvalidRequest)
	})
	t.Run("update", func(t *testing.T) {
		names := []entities.Name{{Language: "en", Kind: entities.NameAlias, Name: "Collection"}}
		_, err := admin.PatchEntity(ctx, string(created[0].ID), entities.EntityUpdate{Names: names})
		must(t, err)
		names[0].Language = "fr"
		_, err = admin.PatchEntity(ctx, string(created[0].ID), entities.EntityUpdate{Names: names})
		requireError(t, err, 400, ck.CodeInvalidRequest)
		if !strings.Contains(err.Error(), "names[0].language") {
			t.Fatalf("expected the rejected language field, got %v", err)
		}
	})
	t.Run("keep a name", func(t *testing.T) {
		id := string(created[0].ID)
		old := entities.Name{Language: "en", Name: "Collection"}
		checkName := func(t *testing.T) {
			t.Helper()
			got, err := admin.GetEntity(ctx, id, ck.GetEntityQuery{})
			must(t, err)
			if !slices.Equal(got.Names, []entities.Name{{Language: "en", Name: old.Name, Kind: entities.NameAlias}}) {
				t.Fatalf("names after refused edit: %+v", got.Names)
			}
		}
		for _, tc := range []struct {
			name string
			edit func() ([]entities.Name, error)
		}{
			{"remove", func() ([]entities.Name, error) { return admin.DeleteEntityNames(ctx, id, []entities.Name{old}) }},
			{"replace", func() ([]entities.Name, error) { return admin.PutEntityNames(ctx, id, []entities.Name{}) }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				_, err := admin.PutEntityNames(ctx, id, []entities.Name{old})
				must(t, err)
				_, err = tc.edit()
				requireError(t, err, 400, ck.CodeInvalidRequest)
				checkName(t)
			})
		}
		t.Run("patch", func(t *testing.T) {
			_, err := admin.PutEntityNames(ctx, id, []entities.Name{old})
			must(t, err)
			a := w.apps[0]
			editor, token := w.person(t, 0)
			authtest.GrantRole(t, w.tenant[0], a.group, iam.UserSubject(editor.ID), w.editor)
			r, err := http.NewRequestWithContext(ctx, http.MethodPatch, a.server.URL+"/content/v1/entities/"+id, strings.NewReader(`{"names":[]}`))
			must(t, err)
			r.Header.Set("Content-Type", "application/json")
			presentToken(t, a.tenant, r, token)
			res, err := http.DefaultClient.Do(r)
			must(t, err)
			defer res.Body.Close()
			if res.StatusCode != http.StatusBadRequest {
				t.Fatalf("empty names patch returned %d, want 400", res.StatusCode)
			}
			checkName(t)
		})
		replacement := entities.Name{Language: "en", Name: "New collection", Kind: entities.NameCanonical}
		_, err := admin.PostEntityNames(ctx, id, []entities.Name{replacement})
		must(t, err)
		names, err := admin.DeleteEntityNames(ctx, id, []entities.Name{old})
		must(t, err)
		if len(names) != 1 || names[0] != replacement {
			t.Fatalf("names after rename: %+v", names)
		}
	})
	t.Run("import", func(t *testing.T) {
		result, err := admin.PostImport(ctx, importer.Batch{Source: "entity-languages", Entities: []importer.EntityRecord{
			{ExternalID: "bad", Kind: "collection", Slug: "import-fr", Names: []entities.Name{{Language: "fr", Name: "French alias"}}},
			{ExternalID: "good", Kind: "collection", Slug: "import-de", Names: []entities.Name{{Language: "de", Name: "German alias"}}},
		}})
		must(t, err)
		if result.Written[importer.SectionEntities] != 1 || len(result.Failed) != 1 ||
			result.Failed[0].Index != 0 || result.Failed[0].Code != importer.CodeInvalid {
			t.Fatalf("import wrote %v and failed %+v", result.Written, result.Failed)
		}
	})
}

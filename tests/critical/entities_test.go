package critical_test

import (
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/authkit/authtest"
	"github.com/open-rails/authkit/iam"
	ck "github.com/open-rails/contentkit"
	ckauth "github.com/open-rails/contentkit/adapters/authkit"
	"github.com/open-rails/contentkit/catalog"
	"github.com/open-rails/contentkit/channels"
	"github.com/open-rails/contentkit/entities"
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

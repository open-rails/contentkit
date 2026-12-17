package contentstore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/open-rails/authkit/auth"
	"github.com/open-rails/contentkit/access"
	content "github.com/open-rails/contentkit/content"
	"github.com/open-rails/contentkit/contentref"
	"github.com/open-rails/contentkit/internal/gate"
	"github.com/open-rails/contentkit/internal/migrations"
	"github.com/open-rails/contentkit/internal/resolve"
	"github.com/open-rails/contentkit/kinds"
)

type stubOpenResolver struct{}

func (stubOpenResolver) Resolve(_ context.Context, refs []contentref.ContentRef, _ access.Actor) (map[contentref.ContentKey]resolve.Resolution, error) {
	out := make(map[contentref.ContentKey]resolve.Resolution, len(refs))
	for _, ref := range refs {
		out[ref.Key()] = resolve.Resolution{
			Ref:        ref,
			Visible:    true,
			Accessible: true,
			Comments:   content.CommentsOpen,
		}
	}
	return out, nil
}

func TestCommentDeletedAuthorSentinelRejected(t *testing.T) {
	rt := &Runtime{
		tenant:   "t1",
		resolver: stubOpenResolver{},
		cfg: kinds.Config{
			Kinds: map[string]kinds.Kind{
				"video": {},
			},
		},
	}
	rt.store = newStore(nil, nil, "contentkit", "t1")
	c := newComments(rt)
	ref := contentref.New("t1", "video", contentref.NewID())

	t.Run("guest comment creation rejects reserved <Deleted> spellings", func(t *testing.T) {
		guest := access.Actor{Anonymous: true}
		for _, name := range []string{"<Deleted>", "<deleted>", "<DELETED>", "  <Deleted>  "} {
			_, err := c.create(context.Background(), guest, ref, content.CommentInput{
				Body:     "hello",
				AnonName: name,
			})
			var he httpError
			if !errors.As(err, &he) || he.status != http.StatusBadRequest || !strings.Contains(he.msg, "reserved") {
				t.Fatalf("anon_name=%q: got err=%v, want 400 reserved error", name, err)
			}
		}
	})

	t.Run("adminList rejects <Deleted> anon_name filter", func(t *testing.T) {
		for _, name := range []string{"<Deleted>", "<deleted>", "  <DELETED>  "} {
			_, err := c.adminList(context.Background(), adminCommentFilter{anonName: name}, 20, 0)
			var he httpError
			if !errors.As(err, &he) || he.status != http.StatusBadRequest {
				t.Fatalf("filter anon_name=%q: got err=%v, want 400 error", name, err)
			}
		}
	})
}

func TestErrAuthorDeletedClassificationAndValidation(t *testing.T) {
	status, code, msg := classifyErr(ErrAuthorDeleted)
	if status != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", status)
	}
	if code != content.CodeCommentAuthorDeleted {
		t.Fatalf("code = %q, want %q", code, content.CodeCommentAuthorDeleted)
	}
	if !strings.Contains(strings.ToLower(msg), "author") {
		t.Fatalf("unexpected error message: %q", msg)
	}

	c := &comments{s: newStore(nil, nil, "contentkit", "t1")}
	mod := access.Actor{ID: "mod-1", AccountID: "mod-1", Kind: auth.SubjectUser}
	if err := c.restore(context.Background(), mod, "not-a-uuid"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("restore(malformed): err = %v, want ErrNotFound", err)
	}
}

type stubStaffAuth struct {
	auth.Authenticator
	staff map[string]bool
}

func (a stubStaffAuth) ResolveScopedActor(_ context.Context, v auth.Verified) (gate.ScopedActor, error) {
	sub := v.Identity().Subject
	return gate.ScopedActor{ActorID: sub, AccountID: sub}, nil
}

func (a stubStaffAuth) Authorize(_ context.Context, v auth.Verified, _ string, _ string) (bool, error) {
	return a.staff[v.Identity().Subject], nil
}

type stubVerified string

func (s stubVerified) Identity() auth.Identity {
	return auth.Identity{Subject: string(s), SubjectKind: auth.SubjectUser, Issuer: "test"}
}

func TestCommentDeleteRestoreAuditFromPostgres(t *testing.T) {
	dsn := os.Getenv("CONTENTKIT_TEST_URL")
	if dsn == "" {
		t.Skip("CONTENTKIT_TEST_URL is required for the database comment delete/restore audit test")
	}
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	schema := fmt.Sprintf("ck_comment_audit_%d", time.Now().UnixNano())
	qs := pgx.Identifier{schema}.Sanitize()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_, _ = pool.Exec(ctx, "DROP SCHEMA IF EXISTS "+qs+" CASCADE")
		_, _ = pool.Exec(ctx, "DELETE FROM public.migrations WHERE schema = $1", schema)
	})

	db := stdlib.OpenDBFromPool(pool)
	defer db.Close()
	if err := migrations.ApplyPostgres(t.Context(), db, schema, nil); err != nil {
		t.Fatal(err)
	}

	tenant := uuid.NewString()
	var logBuf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	authz := stubStaffAuth{staff: map[string]bool{"mod-1": true}}
	rt := &Runtime{
		store:      newStore(pool, nil, schema, tenant),
		schema:     schema,
		tenant:     tenant,
		resolver:   stubOpenResolver{},
		processor:  trimProcessor{},
		commentMax: content.DefaultCommentMaxLength,
		log:        log,
		cfg: kinds.Config{
			Kinds: map[string]kinds.Kind{
				"video": {},
			},
		},
	}
	rt.guard = &gate.Gate{Auth: authz, Log: log}
	rt.rules = newRules(rt)
	rt.reactions = newReactions(rt)
	rt.comments = newComments(rt)
	rt.favorites = newFavorites(rt)

	ref := contentref.New(tenant, "video", contentref.NewID())
	author := access.Actor{ID: "author-1", AccountID: "author-1", Kind: auth.SubjectUser, Verified: stubVerified("author-1")}
	mod := access.Actor{ID: "mod-1", AccountID: "mod-1", Kind: auth.SubjectUser, Verified: stubVerified("mod-1")}
	reader := access.Actor{Anonymous: true}

	// 1. Author creates a comment + reply so the tombstone stays visible in thread list.
	authorDeleted, err := rt.comments.create(t.Context(), author, ref, content.CommentInput{Body: "self delete me"})
	if err != nil {
		t.Fatalf("create authorDeleted: %v", err)
	}
	if _, err := rt.comments.create(t.Context(), mod, ref, content.CommentInput{Body: "reply keeping tombstone visible", ReplyToID: authorDeleted.ID}); err != nil {
		t.Fatalf("create reply: %v", err)
	}
	if err := rt.comments.softDelete(t.Context(), author, authorDeleted.ID); err != nil {
		t.Fatalf("author softDelete: %v", err)
	}
	if err := rt.comments.restore(t.Context(), mod, authorDeleted.ID); !errors.Is(err, ErrAuthorDeleted) {
		t.Fatalf("restore author-deleted comment = %v, want ErrAuthorDeleted", err)
	}

	// 2. Author creates a second comment; moderator deletes and restores it.
	modDeleted, err := rt.comments.create(t.Context(), author, ref, content.CommentInput{Body: "mod delete me"})
	if err != nil {
		t.Fatalf("create modDeleted: %v", err)
	}
	if _, err := rt.comments.create(t.Context(), author, ref, content.CommentInput{Body: "reply 2", ReplyToID: modDeleted.ID}); err != nil {
		t.Fatalf("create reply 2: %v", err)
	}
	if err := rt.comments.softDelete(t.Context(), mod, modDeleted.ID); err != nil {
		t.Fatalf("mod softDelete: %v", err)
	}

	adminItems, err := rt.comments.adminList(t.Context(), adminCommentFilter{author: author.AccountID}, 20, 0)
	if err != nil {
		t.Fatalf("adminList: %v", err)
	}
	byID := map[string]content.AdminComment{}
	for _, item := range adminItems {
		byID[item.ID] = item
	}
	if got := byID[authorDeleted.ID]; !got.Deleted || !got.DeletedByAuthor || got.Restorable || got.DeletedBy != author.ID {
		t.Fatalf("author-deleted admin view = %+v", got)
	}
	if got := byID[modDeleted.ID]; !got.Deleted || got.DeletedByAuthor || !got.Restorable || got.DeletedBy != mod.ID {
		t.Fatalf("mod-deleted admin view = %+v", got)
	}

	// Public thread view exposes restorable/deleted_by_author accurately without leaking moderator ID.
	publicItems, err := rt.comments.list(t.Context(), reader, ref, "", "newest", 20, 0)
	if err != nil {
		t.Fatalf("public list: %v", err)
	}
	pubByID := map[string]content.Comment{}
	for _, item := range publicItems {
		pubByID[item.ID] = item
	}
	if got := pubByID[authorDeleted.ID]; !got.Deleted || !got.DeletedByAuthor || got.Restorable {
		t.Fatalf("public author-deleted = %+v", got)
	}
	if got := pubByID[modDeleted.ID]; !got.Deleted || got.DeletedByAuthor || !got.Restorable {
		t.Fatalf("public mod-deleted = %+v", got)
	}

	// Restore moderator-deleted comment records restored_by / restored_at and clears deleted_by.
	if err := rt.comments.restore(t.Context(), mod, modDeleted.ID); err != nil {
		t.Fatalf("mod restore: %v", err)
	}
	adminAfter, err := rt.comments.adminList(t.Context(), adminCommentFilter{author: author.AccountID}, 20, 0)
	if err != nil {
		t.Fatalf("adminList after restore: %v", err)
	}
	for _, item := range adminAfter {
		if item.ID == modDeleted.ID {
			if item.Deleted || item.DeletedBy != "" || item.DeletedByAuthor || item.Restorable || item.RestoredBy != mod.ID || item.RestoredAt == nil {
				t.Fatalf("restored admin view = %+v", item)
			}
		}
	}

	// liftCommentBan emits structured audit log with actor when lifting an existing ban.
	if _, err := rt.banCommenter(t.Context(), mod, content.ScopeGlobal, author.AccountID, content.BanInput{Reason: "spam"}); err != nil {
		t.Fatalf("banCommenter: %v", err)
	}
	if err := rt.liftCommentBan(t.Context(), mod, content.ScopeGlobal, author.AccountID); err != nil {
		t.Fatalf("liftCommentBan: %v", err)
	}
	if !strings.Contains(logBuf.String(), `"comment ban lifted"`) || !strings.Contains(logBuf.String(), `"actor":"mod-1"`) {
		t.Fatalf("expected liftCommentBan audit log with actor, got %s", logBuf.String())
	}

	// Create a third comment deleted by mod so we verify AnonymizeAccount clears
	// both deleted_by (on deleted comment) and restored_by (on restored comment).
	modDeletedKept, err := rt.comments.create(t.Context(), author, ref, content.CommentInput{Body: "mod delete kept"})
	if err != nil {
		t.Fatalf("create modDeletedKept: %v", err)
	}
	if err := rt.comments.softDelete(t.Context(), mod, modDeletedKept.ID); err != nil {
		t.Fatalf("mod softDelete kept: %v", err)
	}

	// AnonymizeAccount clears deleted_by and restored_by for the purged moderator.
	if err := rt.AnonymizeAccount(t.Context(), mod.ID, uuid.NewString()); err != nil {
		t.Fatalf("AnonymizeAccount: %v", err)
	}
	adminAnon, err := rt.comments.adminList(t.Context(), adminCommentFilter{author: author.AccountID}, 20, 0)
	if err != nil {
		t.Fatalf("adminList after anonymize: %v", err)
	}
	for _, item := range adminAnon {
		if item.ID == modDeleted.ID && item.RestoredBy != "" {
			t.Fatalf("AnonymizeAccount did not clear restored_by: %+v", item)
		}
		if item.ID == modDeletedKept.ID && item.DeletedBy != "" {
			t.Fatalf("AnonymizeAccount did not clear deleted_by: %+v", item)
		}
	}
}

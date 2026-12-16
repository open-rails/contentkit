package contentstore

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	content "github.com/open-rails/contentkit/content"
	"github.com/open-rails/contentkit/contentref"
	"github.com/open-rails/contentkit/internal/subjectfence"
	"github.com/open-rails/contentkit/internal/versionid"
)

var (
	ErrInvalid = errors.New("content: invalid import")
)

var (
	ErrConflict = errors.New("content: import conflict")
)

func invalidImport(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, a...))
}

type keyRow struct {
	Kind    string `json:"kind"`
	ID      string `json:"id"`
	Version string `json:"version,omitempty"`
}

func (rt *Runtime) importRef(r contentref.ContentRef) (keyRow, error) {
	if err := rt.checkRef(r); err != nil {
		return keyRow{}, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	return keyRow{r.ContentKind, r.ContentID, r.Version()}, nil
}

// fenceSubjects locks the users' erasure fences and refuses an erased one.
func (rt *Runtime) fenceSubjects(ctx context.Context, tx pgx.Tx, users []string) error {
	return subjectfence.Guard(ctx, tx, rt.schema, rt.tenant, users...)
}

// screen refuses each record check refuses, then each by an erased user,
// holding the others' erasure fences; check also returns the record's user.
func screen[T any](ctx context.Context, tx pgx.Tx, rt *Runtime, in []T, check func(T) (string, error)) ([]error, error) {
	errs, users := make([]error, len(in)), make([]string, len(in))
	for i, x := range in {
		var user string
		if user, errs[i] = check(x); errs[i] == nil {
			users[i] = strings.TrimSpace(user)
		}
	}
	locked, err := subjectfence.Lock(ctx, tx, rt.schema, rt.tenant, users...)
	if err != nil || len(locked) == 0 {
		return errs, err
	}
	rows, err := tx.Query(ctx, `SELECT actor_id FROM `+rt.erasedSubjectsTable()+` WHERE tenant_id = $1 AND actor_id = ANY($2)`, rt.tenant, locked)
	if err != nil {
		return nil, err
	}
	erased, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	for i, user := range users {
		if user != "" && slices.Contains(erased, user) {
			errs[i] = fmt.Errorf("%w: %s", ErrSubjectErased, user)
		}
	}
	return errs, nil
}

// ScreenComments returns, per comment, why ImportComments would refuse it
// alone or for its erased author, holding the others' erasure fences.
func (rt *Runtime) ScreenComments(ctx context.Context, tx pgx.Tx, in []content.ImportComment) ([]error, error) {
	return screen(ctx, tx, rt, in, func(c content.ImportComment) (string, error) {
		_, err := rt.checkComment(c)
		return c.UserID, err
	})
}

// ScreenReactions is ScreenComments for ImportReactions.
func (rt *Runtime) ScreenReactions(ctx context.Context, tx pgx.Tx, in []content.ImportReaction) ([]error, error) {
	return screen(ctx, tx, rt, in, func(r content.ImportReaction) (string, error) {
		_, err := rt.checkReaction(r)
		return r.UserID, err
	})
}

// ScreenFavorites is ScreenComments for ImportFavorites.
func (rt *Runtime) ScreenFavorites(ctx context.Context, tx pgx.Tx, in []content.ImportFavorite) ([]error, error) {
	return screen(ctx, tx, rt, in, func(f content.ImportFavorite) (string, error) {
		_, err := rt.checkFavorite(f)
		return f.UserID, err
	})
}

// checkComment refuses a comment for what it holds alone.
func (rt *Runtime) checkComment(c content.ImportComment) (keyRow, error) {
	if err := contentref.ValidateID(c.ID); err != nil {
		return keyRow{}, invalidImport("comment id: %v", err)
	}
	k, err := rt.importRef(c.Ref)
	if err != nil {
		return k, err
	}
	if k.Kind == content.KindComment {
		return k, invalidImport("a comment is on content, not on a comment")
	}
	if language := strings.TrimSpace(c.Language); len(language) > 16 {
		return k, invalidImport("language %q", language)
	}
	if strings.TrimSpace(c.UserID) == "" && strings.TrimSpace(c.AnonName) == "" {
		return k, invalidImport("comment %s needs a user_id or an anon_name", c.ID)
	}
	if strings.TrimSpace(c.Body) == "" {
		return k, invalidImport("comment %s has no body", c.ID)
	}
	if c.ReplyToID != "" {
		if err := contentref.ValidateID(c.ReplyToID); err != nil {
			return k, invalidImport("reply_to: %v", err)
		}
		if c.ReplyToID == c.ID {
			return k, invalidImport("comment %s replies to itself", c.ID)
		}
	}
	return k, nil
}

// checkReaction refuses a reaction for what it holds alone.
func (rt *Runtime) checkReaction(r content.ImportReaction) (keyRow, error) {
	k, err := rt.importRef(r.Ref)
	if err != nil {
		return k, err
	}
	if r.Value < -1 || r.Value > 1 {
		return k, invalidImport("reaction value %d is -1, 0 or 1", r.Value)
	}
	if strings.TrimSpace(r.UserID) == "" && strings.TrimSpace(r.AnonymousKey) == "" {
		return k, invalidImport("a reaction needs a user_id or an anonymous_key")
	}
	return k, nil
}

// checkFavorite refuses a favorite for what it holds alone.
func (rt *Runtime) checkFavorite(f content.ImportFavorite) (keyRow, error) {
	k, err := rt.importRef(f.Ref)
	if err != nil {
		return k, err
	}
	if k.Kind == content.KindComment {
		return k, invalidImport("comments are not favorited")
	}
	if strings.TrimSpace(f.UserID) == "" {
		return k, invalidImport("a favorite needs a user_id")
	}
	if !isUUID(strings.TrimSpace(f.UserID)) {
		return k, invalidImport("a favorite's user_id must be a UUID")
	}
	if _, ok := favoriteArgs(contentref.ContentKey{ContentID: k.ID, ContentVersionID: k.Version}, strings.TrimSpace(f.UserID)); !ok {
		return k, invalidImport("a favorite's target must be a UUID")
	}
	return k, nil
}

// replyHops bounds the walk from a reply up to its thread root.
const replyHops = 16

// ImportComments writes comments in tx, inserting new ones and updating
// stored ones whose import changed (a moderator's decision stays), then
// recounts their references' comment counts and their threads' replies, or
// leaves that to later.
type importCommentRow struct {
	ID        string     `json:"id"`
	Kind      string     `json:"kind"`
	ContentID string     `json:"content_id"`
	Version   string     `json:"version,omitempty"`
	Language  string     `json:"language"`
	ReplyTo   *string    `json:"reply_to"`
	UserID    *string    `json:"user_id"`
	AnonName  *string    `json:"anon_name"`
	Body      string     `json:"body"`
	DeletedAt *time.Time `json:"deleted_at"`
	CreatedAt *time.Time `json:"created_at"`
	UpdatedAt *time.Time `json:"updated_at"`
}

type storedImportComment struct {
	tenant, replyTo string
	key             keyRow
}

// ImportComments writes comments in tx, flattening nested replies onto their
// thread root (a parent imported earlier or in the same call), then
// recounts their references' comment counts and their threads' replies, or
// leaves that to later.
func (rt *Runtime) ImportComments(ctx context.Context, tx pgx.Tx, in []content.ImportComment, later *Recounts) error {
	if len(in) == 0 {
		return nil
	}
	rows, byID, users, parents, err := rt.prepareImportComments(ctx, in)
	if err != nil {
		return err
	}
	if err := rt.fenceSubjects(ctx, tx, users); err != nil {
		return err
	}
	ids := make([]string, len(rows))
	for i, r := range rows {
		ids[i] = r.ID
	}
	selectStored := `SELECT id::text, tenant_id, coalesce(reply_to_id::text, ''), content_kind, content_id, content_version_id FROM ` + rt.store.t.comments + `
 WHERE id = ANY($1::uuid[])`
	known, observedIDs, err := loadImportCommentAncestors(ctx, tx, selectStored, ids, parents, byID)
	if err != nil {
		return err
	}
	keys, threads, err := rt.resolveImportThreads(rows, byID, known)
	if err != nil {
		return err
	}
	data, err := json.Marshal(rows)
	if err != nil {
		return err
	}
	for id := range threads {
		ids = append(ids, id)
	}
	if err := rt.comments.lockThread(ctx, tx, ids...); err != nil {
		return err
	}
	if err := verifyImportCommentSnapshot(ctx, tx, selectStored, observedIDs, known); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO `+rt.store.t.comments+` AS c (id, tenant_id, content_kind, content_id, content_version_id, language, reply_to_id,
 user_id, anon_name, body, deleted_at, created_at, updated_at, author_hidden)
 SELECT r.id::uuid, $1, r.kind, r.content_id, r.version, r.language, r.reply_to::uuid, r.user_id, r.anon_name, r.body, r.deleted_at,
  r.created_at, r.updated_at, EXISTS (SELECT 1 FROM `+rt.hiddenAuthorsTable()+` h WHERE h.tenant_id=$1 AND h.actor_id=r.user_id)
 FROM jsonb_to_recordset($2::jsonb) AS r(id text, kind text, content_id text, version text, language text, reply_to text, user_id text,
  anon_name text, body text, deleted_at timestamptz, created_at timestamptz, updated_at timestamptz)
 ON CONFLICT (tenant_id, id) DO UPDATE SET content_kind = EXCLUDED.content_kind, content_id = EXCLUDED.content_id, content_version_id = EXCLUDED.content_version_id,
  author_hidden = EXCLUDED.author_hidden, language = EXCLUDED.language, reply_to_id = EXCLUDED.reply_to_id, user_id = EXCLUDED.user_id, anon_name = EXCLUDED.anon_name, body = EXCLUDED.body,
  deleted_at = EXCLUDED.deleted_at, created_at = EXCLUDED.created_at, updated_at = EXCLUDED.updated_at
 WHERE c.tenant_id = $1 AND (c.content_kind, c.content_id, c.content_version_id, c.language, c.reply_to_id, c.user_id, c.anon_name, c.body, c.deleted_at, c.created_at, c.author_hidden)
  IS DISTINCT FROM (EXCLUDED.content_kind, EXCLUDED.content_id, EXCLUDED.content_version_id, EXCLUDED.language, EXCLUDED.reply_to_id, EXCLUDED.user_id,
  EXCLUDED.anon_name, EXCLUDED.body, EXCLUDED.deleted_at, EXCLUDED.created_at, EXCLUDED.author_hidden)`, rt.tenant, string(data)); err != nil {
		return err
	}
	return rt.settle(ctx, tx, later, Recounts{keys: keys, threads: threads})
}

func (rt *Runtime) prepareImportComments(ctx context.Context, in []content.ImportComment) ([]importCommentRow, map[string]int, []string, []string, error) {
	rows := make([]importCommentRow, 0, len(in))
	byID := make(map[string]int, len(in))
	var users, parents []string
	for _, c := range in {
		k, err := rt.checkComment(c)
		if err != nil {
			return nil, nil, nil, nil, err
		}
		if _, dup := byID[c.ID]; dup {
			return nil, nil, nil, nil, invalidImport("comment %s is imported twice", c.ID)
		}
		r := importCommentRow{
			ID: c.ID, Kind: k.Kind, ContentID: k.ID, Version: k.Version,
			Language: strings.TrimSpace(c.Language), DeletedAt: c.DeletedAt,
			CreatedAt: c.CreatedAt, UpdatedAt: c.UpdatedAt,
		}
		if user := strings.TrimSpace(c.UserID); user != "" {
			r.UserID = &user
			users = append(users, user)
		} else {
			anon, err := rt.rules.maskOnly(ctx, strings.TrimSpace(c.AnonName))
			if err != nil {
				return nil, nil, nil, nil, err
			}
			r.AnonName = &anon
		}
		if r.Body, err = rt.processor.ProcessText(ctx, strings.TrimSpace(c.Body)); err != nil {
			return nil, nil, nil, nil, err
		}
		if r.Body = strings.TrimSpace(r.Body); r.Body == "" {
			r.Body = commentTombstone
		} else if r.Body, err = rt.rules.maskOnly(ctx, r.Body); err != nil {
			return nil, nil, nil, nil, err
		}
		if c.ReplyToID != "" {
			parent := c.ReplyToID
			r.ReplyTo = &parent
			parents = append(parents, parent)
		}
		byID[c.ID] = len(rows)
		rows = append(rows, r)
	}
	return rows, byID, users, parents, nil
}

// loadImportCommentAncestors loads the stored comments themselves, their
// parents, and those parents' ancestors up to the thread root (another
// tenant's id is a conflict; a moved comment recounts its old reference too).
func loadImportCommentAncestors(ctx context.Context, tx pgx.Tx, selectStored string, ids, parents []string, byID map[string]int) (map[string]storedImportComment, []string, error) {
	known := map[string]storedImportComment{}
	var observedIDs []string
	load := func(want []string) error {
		observedIDs = append(observedIDs, want...)
		res, err := tx.Query(ctx, selectStored, want)
		if err != nil {
			return err
		}
		defer res.Close()
		for res.Next() {
			var id string
			var c storedImportComment
			if err := res.Scan(&id, &c.tenant, &c.replyTo, &c.key.Kind, &c.key.ID, versionid.Into(&c.key.Version)); err != nil {
				return err
			}
			known[id] = c
		}
		return res.Err()
	}
	if err := load(append(slices.Clone(ids), parents...)); err != nil {
		return nil, nil, err
	}
	// An earlier write may have stored a parent whose thread root is in
	// neither this write nor the rows loaded so far.
	visited := map[string]bool{}
	next := parents
	for depth := 0; depth <= replyHops && len(next) > 0; depth++ {
		var up, want []string
		for _, id := range next {
			if _, ok := byID[id]; ok {
				continue
			}
			c, ok := known[id]
			if !ok || c.replyTo == "" || visited[c.replyTo] {
				continue
			}
			visited[c.replyTo] = true
			up = append(up, c.replyTo)
			if _, ok := known[c.replyTo]; !ok {
				want = append(want, c.replyTo)
			}
		}
		if len(want) > 0 {
			if err := load(want); err != nil {
				return nil, nil, err
			}
		}
		next = up
	}
	return known, observedIDs, nil
}

func (rt *Runtime) resolveImportThreads(rows []importCommentRow, byID map[string]int, known map[string]storedImportComment) (map[keyRow]bool, map[string]bool, error) {
	keys := map[keyRow]bool{}
	threads := map[string]bool{}
	for i := range rows {
		r := &rows[i]
		if c, ok := known[r.ID]; ok {
			if c.tenant != rt.tenant {
				return nil, nil, fmt.Errorf("%w: comment %s belongs to another tenant", ErrConflict, r.ID)
			}
			keys[c.key] = true
			if c.replyTo != "" {
				threads[c.replyTo] = true
			}
		}
		key := keyRow{r.Kind, r.ContentID, r.Version}
		if r.ReplyTo == nil {
			keys[key] = true
			continue
		}
		root, err := rt.findImportThreadRoot(r.ID, *r.ReplyTo, key, rows, byID, known)
		if err != nil {
			return nil, nil, err
		}
		r.ReplyTo = &root
		threads[root] = true
	}
	return keys, threads, nil
}

func (rt *Runtime) findImportThreadRoot(id, root string, key keyRow, rows []importCommentRow, byID map[string]int, known map[string]storedImportComment) (string, error) {
	var parent keyRow
	for hops := 0; ; hops++ {
		var up string
		if j, ok := byID[root]; ok {
			parent = keyRow{rows[j].Kind, rows[j].ContentID, rows[j].Version}
			if rows[j].ReplyTo != nil {
				up = *rows[j].ReplyTo
			}
		} else if c, ok := known[root]; ok && c.tenant == rt.tenant {
			parent, up = c.key, c.replyTo
		} else {
			return "", fmt.Errorf("%w: comment %s replies to %s, which is not imported", ErrNotFound, id, root)
		}
		if up == "" {
			break
		}
		if hops > replyHops || up == id {
			return "", invalidImport("comment %s replies in a loop", id)
		}
		root = up
	}
	if parent != key {
		return "", invalidImport("comment %s replies to a comment on another reference", id)
	}
	return root, nil
}

// verifyImportCommentSnapshot confirms no concurrent import moved a reply
// while the thread locks waited; a mismatch retries through the importer's
// savepoint fallback instead of missing a recount.
func verifyImportCommentSnapshot(ctx context.Context, tx pgx.Tx, selectStored string, observedIDs []string, known map[string]storedImportComment) error {
	res, err := tx.Query(ctx, selectStored, observedIDs)
	if err != nil {
		return err
	}
	defer res.Close()
	seen := 0
	for res.Next() {
		var id string
		var c storedImportComment
		if err := res.Scan(&id, &c.tenant, &c.replyTo, &c.key.Kind, &c.key.ID, versionid.Into(&c.key.Version)); err != nil {
			return err
		}
		if before, ok := known[id]; !ok || before != c {
			return fmt.Errorf("%w: comment %s moved during import; retry", ErrConflict, id)
		}
		seen++
	}
	if err := res.Err(); err != nil {
		return err
	}
	if seen != len(known) {
		return fmt.Errorf("%w: comment dependencies changed during import; retry", ErrConflict)
	}
	return nil
}

// ImportReactions writes reactions in tx. Counts follow, or later recounts
// them.
func (rt *Runtime) ImportReactions(ctx context.Context, tx pgx.Tx, in []content.ImportReaction, later *Recounts) error {
	if len(in) == 0 {
		return nil
	}
	type row struct {
		keyRow
		UserID    *string    `json:"user_id"`
		Actor     *uuid.UUID `json:"anonymous_actor_id"`
		Value     int16      `json:"value"`
		Source    string     `json:"source"`
		CreatedAt *time.Time `json:"created_at"`
		UpdatedAt *time.Time `json:"updated_at"`
	}
	index := map[string]int{}
	var byUser, byKey []row
	var users []string
	keys := map[keyRow]bool{}
	for _, r := range in {
		k, err := rt.checkReaction(r)
		if err != nil {
			return err
		}
		x := row{keyRow: k, Value: r.Value, Source: r.Source, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt}
		user := strings.TrimSpace(r.UserID)
		var id string
		if user != "" {
			x.UserID, id = &user, "u\x00"+user
			users = append(users, user)
		} else {
			actor := importedReactor(rt.app, strings.TrimSpace(r.AnonymousKey))
			x.Actor, id = &actor, "a\x00"+actor.String()
		}
		keys[k] = true
		// The last of a repeated reaction wins.
		id += "\x00" + k.Kind + "\x00" + k.ID + "\x00" + k.Version
		list := &byKey
		if x.UserID != nil {
			list = &byUser
		}
		if i, ok := index[id]; ok {
			(*list)[i] = x
			continue
		}
		index[id] = len(*list)
		*list = append(*list, x)
	}
	if err := rt.fenceSubjects(ctx, tx, users); err != nil {
		return err
	}
	// Reacted-to comments lock before their reactions, as live reactions and
	// author hiding lock them.
	if _, err := rt.lockComments(ctx, tx, slices.Collect(maps.Keys(keys))); err != nil {
		return err
	}
	s := rt.store
	for _, part := range []struct {
		rows   []row
		target string
	}{{byUser, `(tenant_id, content_kind, content_id, content_version_id, user_id) WHERE user_id IS NOT NULL`},
		{byKey, `(tenant_id, content_kind, content_id, content_version_id, anonymous_actor_id) WHERE anonymous_actor_id IS NOT NULL`}} {
		if len(part.rows) == 0 {
			continue
		}
		data, err := json.Marshal(part.rows)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO `+s.t.reactions+` AS x (tenant_id, content_kind, content_id, content_version_id, user_id, anonymous_actor_id, value,
 created_at, updated_at, author_hidden, import_source)
 SELECT $1, r.kind, r.id, r.version, r.user_id, r.anonymous_actor_id, r.value, r.created_at, r.updated_at,
 EXISTS (SELECT 1 FROM `+rt.hiddenAuthorsTable()+` h WHERE h.tenant_id=$1 AND h.actor_id=r.user_id), NULLIF(r.source, '')
 FROM jsonb_to_recordset($2::jsonb) AS r(kind text, id text, version text, user_id text, anonymous_actor_id uuid, value smallint, created_at timestamptz, updated_at timestamptz, source text)
 ON CONFLICT `+part.target+` DO UPDATE SET value = EXCLUDED.value, updated_at = EXCLUDED.updated_at, import_source = EXCLUDED.import_source
 WHERE (x.import_source = EXCLUDED.import_source OR
  (x.import_source IS NULL AND EXCLUDED.import_source IS NOT NULL AND EXCLUDED.user_id IS NOT NULL AND EXCLUDED.value = 0))
 AND x.value <> EXCLUDED.value`, rt.tenant, string(data)); err != nil {
			return err
		}
	}
	return rt.settle(ctx, tx, later, Recounts{keys: keys})
}

// importedReactor is the anonymous_actor_id of the signed-out reactor a
// source names by key: a UUIDv8 of its hash in app, so a re-sent record finds
// its row and the key itself is never stored.
func importedReactor(app uuid.UUID, key string) uuid.UUID {
	return uuid.NewHash(sha256.New(), app, []byte("contentkit imported reactor\x00"+key), 8)
}

// ImportFavorites writes bookmarks in tx. Counts follow, or later recounts
// them.
func (rt *Runtime) ImportFavorites(ctx context.Context, tx pgx.Tx, in []content.ImportFavorite, later *Recounts) error {
	if len(in) == 0 {
		return nil
	}
	type row struct {
		keyRow
		UserID    string     `json:"user_id"`
		Source    string     `json:"source"`
		Value     int16      `json:"value"`
		CreatedAt *time.Time `json:"created_at"`
	}
	index := map[string]int{}
	var rows []row
	var users []string
	keys := map[keyRow]bool{}
	for _, f := range in {
		k, err := rt.checkFavorite(f)
		if err != nil {
			return err
		}
		user := strings.TrimSpace(f.UserID)
		users, keys[k] = append(users, user), true
		id := user + "\x00" + k.Kind + "\x00" + k.ID + "\x00" + k.Version
		x := row{keyRow: k, UserID: user, Source: f.Source, Value: 1, CreatedAt: f.CreatedAt}
		if f.Removed {
			x.Value = 0
		}
		if i, ok := index[id]; ok {
			rows[i] = x
			continue
		}
		index[id] = len(rows)
		rows = append(rows, x)
	}
	if err := rt.fenceSubjects(ctx, tx, users); err != nil {
		return err
	}
	data, err := json.Marshal(rows)
	if err != nil {
		return err
	}
	s := rt.store
	if _, err := tx.Exec(ctx, `INSERT INTO `+s.t.favorites+` AS f (app_id, user_id, content_kind, content_id, content_version_id, value,
 created_at, updated_at, import_source)
 SELECT $1::uuid, r.user_id, r.kind, r.id, r.version, r.value, r.created_at, NULL, NULLIF(r.source, '')
 FROM jsonb_to_recordset($2::jsonb) AS r(user_id uuid, kind text, id uuid, version uuid, value smallint, source text, created_at timestamptz)
 ON CONFLICT (app_id, user_id, content_kind, content_id, content_version_id) WHERE user_id IS NOT NULL DO UPDATE SET value = EXCLUDED.value,
  created_at = EXCLUDED.created_at, updated_at = NULL, import_source = EXCLUDED.import_source
 WHERE (f.import_source = EXCLUDED.import_source OR
  (f.import_source IS NULL AND EXCLUDED.import_source IS NOT NULL AND EXCLUDED.value = 0))
 AND f.value <> EXCLUDED.value`, rt.tenant, string(data)); err != nil {
		return err
	}
	return rt.settle(ctx, tx, later, Recounts{keys: keys})
}

// Recounts are the counts imports leave to recount once, after records are
// written in parts: a busy reference's recount can take seconds.
type Recounts struct {
	keys    map[keyRow]bool
	threads map[string]bool
}

// Merge adds o's recounts to r.
func (r *Recounts) Merge(o *Recounts) {
	r.keys, r.threads = union(r.keys, o.keys), union(r.threads, o.threads)
}

func union[K comparable](a, b map[K]bool) map[K]bool {
	if a == nil {
		a = make(map[K]bool, len(b))
	}
	maps.Copy(a, b)
	return a
}

// Recount sets what r names to what its rows hold. Run after the writes that
// left r, in their tx, it newly locks only rollups: those writes hold r's
// comments and threads.
func (rt *Runtime) Recount(ctx context.Context, tx pgx.Tx, r *Recounts) error {
	if err := rt.recount(ctx, tx, r.keys); err != nil {
		return err
	}
	return rt.recountReplies(ctx, tx, r.threads)
}

// settle recounts r now, or leaves it to later.
func (rt *Runtime) settle(ctx context.Context, tx pgx.Tx, later *Recounts, r Recounts) error {
	if later != nil {
		later.Merge(&r)
		return nil
	}
	return rt.Recount(ctx, tx, &r)
}

// queued is one target a bulk import left to recount.
type queued struct {
	Target   string    `json:"target"` // counts or replies
	Kind     string    `json:"kind"`
	ID       string    `json:"id"`
	Version  string    `json:"version,omitempty"`
	Mark     int64     `json:"mark,omitempty"`
	MarkedAt time.Time `json:"-"`
}

// QueueRecounts queues r's targets for RecountQueued instead of recounting
// them, in tx after the writes that left r: queue rows lock last, in key
// order. Each queuing takes a new mark from a sequence, so a recount that
// read an older mark leaves the target queued.
func (rt *Runtime) QueueRecounts(ctx context.Context, tx pgx.Tx, r *Recounts) error {
	var rows []queued
	for k := range r.keys {
		rows = append(rows, queued{Target: "counts", Kind: k.Kind, ID: k.ID, Version: k.Version})
	}
	for id := range r.threads {
		rows = append(rows, queued{Target: "replies", Kind: content.KindComment, ID: id})
	}
	if len(rows) == 0 {
		return nil
	}
	data, err := json.Marshal(rows)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO `+rt.store.t.recounts+` AS q (tenant_id, target, content_kind, content_id, content_version_id)
 SELECT $1, r.target, r.kind, r.id, r.version FROM jsonb_to_recordset($2::jsonb) AS r(target text, kind text, id text, version text)
 ORDER BY r.target, r.kind, r.id, r.version
 ON CONFLICT (tenant_id, target, content_kind, content_id, content_version_id) DO UPDATE SET mark = EXCLUDED.mark, marked_at = now()`, rt.tenant, string(data))
	return err
}

// recountBatch is the most queued targets one transaction recounts.
const recountBatch = 50

// RecountQueued recounts up to limit queued targets, oldest first, a batch
// per transaction, and returns how many it dequeued and how many failed. A
// batch that fails is recounted one target at a time, so a target that fails
// alone stays queued, is logged, and the call moves on past it. A target an
// import holds or queues again meanwhile stays queued too.
func (rt *Runtime) RecountQueued(ctx context.Context, limit int) (done, failed int, err error) {
	read := 0
	var after *queued
	for read < limit {
		taken, err := rt.queuedTargets(ctx, min(recountBatch, limit-read), after)
		if err != nil || len(taken) == 0 {
			return done, failed, err
		}
		n, err := rt.recountQueued(ctx, taken)
		if err != nil {
			n = 0
			for _, q := range taken {
				m, err := rt.recountQueued(ctx, []queued{q})
				if ctx.Err() != nil {
					return done + n + m, failed, ctx.Err()
				}
				if err != nil {
					failed++
					rt.log.WarnContext(ctx, "contentkit: queued recount failed; the target stays queued",
						"target", q.Target, "kind", q.Kind, "id", q.ID, "version", q.Version, "err", err)
				}
				n += m
			}
		}
		read, done, after = read+len(taken), done+n, &taken[len(taken)-1]
	}
	return done, failed, nil
}

// queuedTargets reads the n oldest queued targets past after.
func (rt *Runtime) queuedTargets(ctx context.Context, n int, after *queued) ([]queued, error) {
	s := rt.store
	var (
		rows pgx.Rows
		err  error
	)
	if after == nil {
		rows, err = s.pool.Query(ctx, `SELECT target, content_kind, content_id, coalesce(content_version_id, ''), mark, marked_at FROM `+s.t.recounts+`
 WHERE tenant_id = $1
 ORDER BY marked_at, target, content_kind, content_id, coalesce(content_version_id, '') LIMIT $2`,
			rt.tenant, n)
	} else {
		rows, err = s.pool.Query(ctx, `SELECT target, content_kind, content_id, coalesce(content_version_id, ''), mark, marked_at FROM `+s.t.recounts+`
 WHERE tenant_id = $1
  AND (marked_at, target, content_kind, content_id, coalesce(content_version_id, '')) > ($3::timestamptz, $4::text, $5::text, $6::text, $7::text)
 ORDER BY marked_at, target, content_kind, content_id, coalesce(content_version_id, '') LIMIT $2`,
			rt.tenant, n, after.MarkedAt, after.Target, after.Kind, after.ID, after.Version)
	}
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (queued, error) {
		var q queued
		err := row.Scan(&q.Target, &q.Kind, &q.ID, &q.Version, &q.Mark, &q.MarkedAt)
		return q, err
	})
}

// recountQueued recounts taken in one transaction and returns how many it
// dequeued. It locks as an import's recount does (comments, then rollups),
// then dequeues without waiting the targets whose mark it read.
func (rt *Runtime) recountQueued(ctx context.Context, taken []queued) (int, error) {
	s := rt.store
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	r := Recounts{keys: map[keyRow]bool{}, threads: map[string]bool{}}
	var comments []keyRow
	for _, q := range taken {
		switch q.Target {
		case "counts":
			r.keys[keyRow{q.Kind, q.ID, q.Version}] = true
			comments = append(comments, keyRow{q.Kind, q.ID, q.Version})
		case "replies":
			r.threads[q.ID] = true
			comments = append(comments, keyRow{Kind: content.KindComment, ID: q.ID})
		}
	}
	// The threads lock with the recounted comments, before rollups.
	if _, err := rt.lockComments(ctx, tx, comments); err != nil {
		return 0, err
	}
	if err := rt.Recount(ctx, tx, &r); err != nil {
		return 0, err
	}
	data, err := json.Marshal(taken)
	if err != nil {
		return 0, err
	}
	tag, err := tx.Exec(ctx, `WITH done AS (SELECT q.ctid FROM `+s.t.recounts+` q
 JOIN jsonb_to_recordset($2::jsonb) AS d(target text, kind text, id text, version text, mark bigint)
  ON q.target = d.target AND q.content_kind = d.kind AND q.content_id = d.id AND q.content_version_id IS NOT DISTINCT FROM d.version AND q.mark = d.mark
 WHERE q.tenant_id = $1 FOR UPDATE OF q SKIP LOCKED)
DELETE FROM `+s.t.recounts+` q USING done WHERE q.ctid = done.ctid`, rt.tenant, string(data))
	if err != nil {
		return 0, err
	}
	return int(tag.RowsAffected()), tx.Commit(ctx)
}

// QueuedRecounts is how many targets wait for RecountQueued.
func (rt *Runtime) QueuedRecounts(ctx context.Context) (int, error) {
	var n int
	err := rt.store.pool.QueryRow(ctx, `SELECT count(*) FROM `+rt.store.t.recounts+` WHERE tenant_id = $1`, rt.tenant).Scan(&n)
	return n, err
}

// recount sets the references' counts to what their rows hold: likes and
// dislikes, favorites, published top-level comments, and a comment's own
// like and dislike counters.
func (rt *Runtime) recount(ctx context.Context, tx pgx.Tx, keys map[keyRow]bool) error {
	if len(keys) == 0 {
		return nil
	}
	list := make([]keyRow, 0, len(keys))
	for k := range keys {
		list = append(list, k)
	}
	slices.SortFunc(list, func(a, b keyRow) int {
		return strings.Compare(a.Kind+"\x00"+a.ID+"\x00"+a.Version, b.Kind+"\x00"+b.ID+"\x00"+b.Version)
	})
	data, err := json.Marshal(list)
	if err != nil {
		return err
	}
	// Each count below is its own statement: under READ COMMITTED it reads
	// a snapshot taken after the locks are held, so it includes the live
	// writes it waited for. Comments lock before rollups, comments in id order
	// and rollups in list order, as erasure and live reactions lock them.
	s := rt.store
	comments, err := rt.lockComments(ctx, tx, list)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO `+s.t.counts+` (tenant_id, content_kind, content_id, content_version_id)
SELECT $1, k.kind, k.id, k.version FROM ROWS FROM (jsonb_to_recordset($2::jsonb) AS (kind text, id text, version text)) WITH ORDINALITY AS k(kind, id, version, n) ORDER BY k.n
ON CONFLICT (tenant_id, content_kind, content_id, content_version_id) DO NOTHING`, rt.tenant, string(data)); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM `+s.t.counts+` x JOIN ROWS FROM (jsonb_to_recordset($2::jsonb) AS (kind text, id text, version text)) WITH ORDINALITY AS k(kind, id, version, n)
 ON x.content_kind = k.kind AND x.content_id = k.id AND x.content_version_id IS NOT DISTINCT FROM k.version
 WHERE x.tenant_id = $1 ORDER BY k.n FOR UPDATE OF x`, rt.tenant, string(data)); err != nil {
		return err
	}
	// Favorites are keyed by uuids: uid and uversion, where favorable.
	if _, err := tx.Exec(ctx, `WITH k AS (SELECT k.*,
 pg_input_is_valid(k.id, 'uuid') AND (k.version IS NULL OR pg_input_is_valid(k.version, 'uuid')) AS favorable,
 CASE WHEN pg_input_is_valid(k.id, 'uuid') THEN k.id::uuid END AS uid,
 CASE WHEN pg_input_is_valid(k.version, 'uuid') THEN k.version::uuid END AS uversion
 FROM jsonb_to_recordset($2::jsonb) AS k(kind text, id text, version text)),
n AS (SELECT k.kind, k.id, k.version,
 (SELECT count(*) FROM `+s.t.reactions+` r WHERE r.tenant_id = $1 AND r.content_kind = k.kind AND r.content_id = k.id AND r.content_version_id IS NOT DISTINCT FROM k.version AND r.value = 1 AND NOT r.author_hidden)::int AS likes,
 (SELECT count(*) FROM `+s.t.reactions+` r WHERE r.tenant_id = $1 AND r.content_kind = k.kind AND r.content_id = k.id AND r.content_version_id IS NOT DISTINCT FROM k.version AND r.value = -1 AND NOT r.author_hidden)::int AS dislikes,
 (SELECT count(*) FROM `+s.t.favorites+` f WHERE f.app_id = $1::text::uuid AND f.content_kind = k.kind AND f.content_id = k.uid
   AND f.content_version_id IS NOT DISTINCT FROM k.uversion AND f.value = 1 AND k.favorable)::int AS favorites,
 (SELECT count(*) FROM `+s.t.comments+` c WHERE c.tenant_id = $1 AND c.content_kind = k.kind AND c.content_id = k.id AND c.content_version_id IS NOT DISTINCT FROM k.version
   AND c.reply_to_id IS NULL AND c.deleted_at IS NULL AND c.moderation = 'approved' AND NOT c.author_hidden)::int AS comments
 FROM k)
UPDATE `+s.t.counts+` x SET likes = n.likes, dislikes = n.dislikes, favorites = n.favorites, comment_count = n.comments, updated_at = now()
FROM n WHERE x.tenant_id = $1 AND x.content_kind = n.kind AND x.content_id = n.id AND x.content_version_id IS NOT DISTINCT FROM n.version
 AND (x.likes, x.dislikes, x.favorites, x.comment_count) IS DISTINCT FROM (n.likes, n.dislikes, n.favorites, n.comments)`,
		rt.tenant, string(data)); err != nil {
		return err
	}
	if len(comments) == 0 {
		return nil
	}
	_, err = tx.Exec(ctx, `UPDATE `+s.t.comments+` c SET likes = n.likes, dislikes = n.dislikes FROM (SELECT x.id,
 (SELECT count(*) FROM `+s.t.reactions+` r WHERE r.tenant_id = $1 AND r.content_kind = $3 AND r.content_id = x.id AND r.content_version_id IS NULL AND r.value = 1 AND NOT r.author_hidden)::int AS likes,
 (SELECT count(*) FROM `+s.t.reactions+` r WHERE r.tenant_id = $1 AND r.content_kind = $3 AND r.content_id = x.id AND r.content_version_id IS NULL AND r.value = -1 AND NOT r.author_hidden)::int AS dislikes
 FROM unnest($2::text[]) AS x(id)) n
 WHERE c.tenant_id = $1 AND c.id = n.id::uuid AND (c.likes, c.dislikes) IS DISTINCT FROM (n.likes, n.dislikes)`, rt.tenant, comments, content.KindComment)
	return err
}

// lockComments locks the comments among keys in id order and returns their
// ids.
func (rt *Runtime) lockComments(ctx context.Context, tx pgx.Tx, keys []keyRow) ([]string, error) {
	var ids []string
	for _, k := range keys {
		if k.Kind == content.KindComment && k.Version == "" {
			ids = append(ids, k.ID)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	_, err := tx.Exec(ctx, `SELECT 1 FROM `+rt.store.t.comments+` WHERE tenant_id = $1 AND id = ANY($2::uuid[]) ORDER BY id FOR UPDATE`, rt.tenant, ids)
	return ids, err
}

// recountReplies sets top-level comments' reply counts to their published
// replies.
func (rt *Runtime) recountReplies(ctx context.Context, tx pgx.Tx, threads map[string]bool) error {
	if len(threads) == 0 {
		return nil
	}
	ids := make([]string, 0, len(threads))
	for id := range threads {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	s := rt.store
	_, err := tx.Exec(ctx, `UPDATE `+s.t.comments+` p SET reply_count = n.replies FROM (SELECT x.id,
 (SELECT count(*) FROM `+s.t.comments+` r WHERE r.tenant_id = $1 AND r.reply_to_id = x.id AND r.deleted_at IS NULL AND r.moderation = 'approved' AND NOT r.author_hidden)::int AS replies
 FROM unnest($2::uuid[]) AS x(id)) n
 WHERE p.tenant_id = $1 AND p.id = n.id AND p.reply_count <> n.replies`, rt.tenant, ids)
	return err
}

// ImportDeletes deletes comments in tx as their delete route does:
// a comment is tombstoned and its reference's and thread's counts follow (or
// later recounts them).
func (rt *Runtime) ImportDeletes(ctx context.Context, tx pgx.Tx, comments []string, later *Recounts) error {
	if len(comments) == 0 {
		return nil
	}
	s := rt.store
	threadsQuery := `SELECT array_agg(id::text ORDER BY id), array_agg(coalesce(reply_to_id::text, '') ORDER BY id)
 FROM ` + s.t.comments + ` WHERE tenant_id = $1 AND id = ANY($2::uuid[])`
	var ids, parents, lockedIDs, lockedParents []string
	if err := tx.QueryRow(ctx, threadsQuery, rt.tenant, comments).Scan(&ids, &parents); err != nil {
		return err
	}
	if err := rt.comments.lockThread(ctx, tx, comments...); err != nil {
		return err
	}
	if err := tx.QueryRow(ctx, threadsQuery, rt.tenant, comments).Scan(&lockedIDs, &lockedParents); err != nil {
		return err
	}
	if !slices.Equal(ids, lockedIDs) || !slices.Equal(parents, lockedParents) {
		return fmt.Errorf("%w: comment threads changed during deletion; retry", ErrConflict)
	}
	rows, err := tx.Query(ctx, `UPDATE `+s.t.comments+` SET deleted_at = now(), updated_at = now()
 WHERE tenant_id = $1 AND id = ANY($2::uuid[]) AND deleted_at IS NULL
 RETURNING coalesce(reply_to_id::text, ''), content_kind, content_id, coalesce(content_version_id, '')`, rt.tenant, comments)
	if err != nil {
		return err
	}
	keys, threads := map[keyRow]bool{}, map[string]bool{}
	for rows.Next() {
		var thread string
		var k keyRow
		if err := rows.Scan(&thread, &k.Kind, &k.ID, &k.Version); err != nil {
			rows.Close()
			return err
		}
		if thread == "" {
			keys[k] = true
		} else {
			threads[thread] = true
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	return rt.settle(ctx, tx, later, Recounts{keys: keys, threads: threads})
}

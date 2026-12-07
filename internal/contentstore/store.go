package contentstore

import (
	"context"
	"strconv"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/open-rails/contentkit/contentref"
	"github.com/open-rails/contentkit/internal/versionid"
)

// querier is the subset of pgx shared by *pgxpool.Pool and pgx.Tx, so store
// helpers run either standalone or inside a caller's transaction.
type querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// store holds the shared pool, the tenant and the pre-qualified, schema-scoped
// table names. Every query lands in the host schema given at construction.
type store struct {
	pool   *pgxpool.Pool
	schema string
	qs     string // quoted schema
	tenant string
	t      tables
}

// tables are the fully-qualified ("schema"."name") identifiers, sanitized once.
type tables struct {
	reactions     string
	comments      string
	pollQuestions string
	pollOptions   string
	pollVotes     string
	favorites     string
	counts        string
	recounts      string
	commentBans   string
	codes         string
	items         string
	versions      string
	entities      string
	bannedWords   string
	ipBans        string
}

func newStore(pool *pgxpool.Pool, schema, tenant string) *store {
	q := func(name string) string { return pgx.Identifier{schema, name}.Sanitize() }
	return &store{
		pool:   pool,
		schema: schema,
		qs:     pgx.Identifier{schema}.Sanitize(),
		tenant: tenant,
		t: tables{
			reactions:     q("content_reactions"),
			comments:      q("content_comments"),
			pollQuestions: q("content_poll_questions"),
			pollOptions:   q("content_poll_options"),
			pollVotes:     q("content_poll_votes"),
			favorites:     q("content_favorites"),
			counts:        q("content_interaction_counts"),
			recounts:      q("content_import_recounts"),
			commentBans:   q("content_comment_bans"),
			codes:         q("content_codes"),
			items:         q("content_items"),
			versions:      q("content_versions"),
			entities:      q("content_entities"),
			bannedWords:   q("content_banned_words"),
			ipBans:        q("content_ip_bans"),
		},
	}
}

// keyCols is the content key of every keyed interaction table.
const keyCols = "tenant_id, content_kind, content_id, content_version_id"

// keyWhere renders a sargable WHERE predicate for k starting at placeholder $n
// and returns the predicate, its bound args, and the next placeholder index.
// Branching on empty version avoids IS NOT DISTINCT FROM so B-tree indexes
// keep matching content_version_id and trailing columns.
func keyWhere(k contentref.ContentKey, n int) (string, []any, int) {
	base := "tenant_id = $" + strconv.Itoa(n) + " AND content_kind = $" + strconv.Itoa(n+1) +
		" AND content_id = $" + strconv.Itoa(n+2)
	if k.ContentVersionID == "" {
		return base + " AND content_version_id IS NULL", []any{k.TenantID, k.ContentKind, k.ContentID}, n + 3
	}
	return base + " AND content_version_id = $" + strconv.Itoa(n+3), []any{k.TenantID, k.ContentKind, k.ContentID, k.ContentVersionID}, n + 4
}

// keyArgs are the bound values of keyCols, in order.
func keyArgs(k contentref.ContentKey) []any {
	return []any{k.TenantID, k.ContentKind, k.ContentID, versionid.Arg(k.ContentVersionID)}
}

// beginMutation fixes the isolation required by the source-fence protocol.
// After an advisory-lock wait, the fence query must see the eraser's committed
// row, even when the host configured a repeatable-read session default.
func (s *store) beginMutation(ctx context.Context) (pgx.Tx, error) {
	return s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
}

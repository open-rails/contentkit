// Package search is ContentKit's keyword retrieval over content_search_documents:
// exact names and aliases, literal substrings, prefixes and bounded typos for
// every language, with eligibility applied inside every indexed route.
package search

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/open-rails/contentkit/contentref"
)

// ErrInvalidQuery is a request query beyond retrieval's size/token bounds.
var ErrInvalidQuery = errors.New("search: invalid query")

// ErrTimeout is a search stopped by its own two-second budget.
var ErrTimeout = errors.New("search: timed out")

// Timeout marks an expired search budget or PostgreSQL statement timeout
// as ErrTimeout while the caller's context is still live.
func Timeout(parent, budget context.Context, err error) error {
	if err == nil || parent.Err() != nil || errors.Is(err, ErrTimeout) {
		return err
	}
	var pgErr *pgconn.PgError
	if errors.Is(budget.Err(), context.DeadlineExceeded) || (errors.As(err, &pgErr) && pgErr.Code == "57014") {
		return fmt.Errorf("%w: %w", ErrTimeout, err)
	}
	return err
}

// SetStatementTimeout applies the remaining search budget to the next statement.
func SetStatementTimeout(ctx context.Context, tx pgx.Tx) error {
	deadline, ok := ctx.Deadline()
	if !ok {
		return nil
	}
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return fmt.Errorf("%w: %w", ErrTimeout, context.DeadlineExceeded)
	}
	_, err := tx.Exec(ctx, fmt.Sprintf(`SET LOCAL statement_timeout=%d`, max(1, remaining.Milliseconds())))
	return err
}

// MaxCandidateLimit bounds one route's document window.
const MaxCandidateLimit = 10_000

// Eligibility is ContentKit's own SQL (the discovery routes' rendering of the
// visibility rule) joined laterally to every candidate document (alias sd:
// tenant_id, content_kind, content_id, content_version_id, language).
// It returns no row when the document is not eligible for this request, or one
// row with the column priority (integer: preferred document among a content
// item's equal matches, lower first). Ownership, access, publication and every
// requested version trait must hold on that one row; sibling documents never
// make each other eligible.
type Eligibility struct {
	SQL  string
	Args map[string]any
}

// Options selects one tenant, language and window of a keyword request.
type Options struct {
	Schema   string
	Tenant   string
	Language string
	// ContentKinds limits the kinds searched; empty means every kind.
	ContentKinds []string
	Limit        int

	// Eligibility binds pgx '@name' placeholders other than the reserved
	// tenant, language, q, prefix, contains, limit, kinds and candidates.
	Eligibility *Eligibility
}

// Hit is one matched document.
type Hit struct {
	contentref.ContentRef
	Language string
	// Priority orders same-item documents at equal match; lower is preferred.
	Priority int32
	Score    float32
}

// Result is one language's scored document window.
type Result struct {
	// Hits are documents ordered by score, content kind, content id and version.
	Hits []Hit
	// Truncated reports that a route filled its SQL window or that more scored
	// documents existed than Limit: documents beyond the window were never ranked.
	Truncated bool
}

// Candidate is one document proposed by another retrieval source.
type Candidate struct {
	contentref.ContentRef
	Language string
	Score    float32
}

func quoteIdent(ident string) (string, error) {
	ident = strings.TrimSpace(ident)
	if ident == "" {
		return "", fmt.Errorf("empty identifier")
	}
	for _, r := range ident {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' {
			continue
		}
		return "", fmt.Errorf("invalid identifier %q", ident)
	}
	return `"` + ident + `"`, nil
}

// QuoteSchema validates and quotes a schema identifier for embedding in SQL.
func QuoteSchema(schema string) (string, error) { return quoteIdent(schema) }

func mergeNamedArgs(dst pgx.NamedArgs, extra map[string]any) error {
	for k, v := range extra {
		k = strings.TrimSpace(k)
		if k == "" {
			return fmt.Errorf("empty eligibility argument name")
		}
		if _, exists := dst[k]; exists {
			return fmt.Errorf("eligibility argument %q conflicts with a reserved one", k)
		}
		dst[k] = v
	}
	return nil
}

// hostClauses renders the tenant/language/kind filters and the eligibility
// join shared by every route.
func hostClauses(opts Options, args pgx.NamedArgs) (from, where, priority string, err error) {
	return hostClausesFrom(opts, args, "content_search_documents", false)
}

func hostClausesFrom(opts Options, args pgx.NamedArgs, relation string, allLanguages bool) (from, where, priority string, err error) {
	qs, err := quoteIdent(opts.Schema)
	if err != nil {
		return "", "", "", err
	}
	join, where, priority, err := hostFilter(opts, args, allLanguages)
	return qs + `.` + pgx.Identifier{relation}.Sanitize() + ` sd` + join, where, priority, err
}

// hostFilter is hostClausesFrom's eligibility join and conditions over rows
// aliased sd.
func hostFilter(opts Options, args pgx.NamedArgs, allLanguages bool) (join, where, priority string, err error) {
	if strings.TrimSpace(opts.Tenant) == "" || strings.TrimSpace(opts.Language) == "" {
		return "", "", "", fmt.Errorf("tenant and language are required")
	}
	args["tenant"], args["language"] = opts.Tenant, opts.Language
	where = `sd.tenant_id=@tenant`
	if !allLanguages {
		where += ` AND sd.language=@language`
	}
	if len(opts.ContentKinds) > 0 {
		where += ` AND sd.content_kind=ANY(@kinds::text[])`
		args["kinds"] = opts.ContentKinds
	}
	join, priority, err = EligibilityJoin(opts.Eligibility, args)
	return join, where, priority, err
}

// EligibilityJoin renders the eligibility query as the lateral join every
// route applies to a candidate row aliased sd, binding its named args. It
// returns the join clause (empty without eligibility) and the priority
// expression to select.
func EligibilityJoin(e *Eligibility, args pgx.NamedArgs) (join, priority string, err error) {
	if e == nil || strings.TrimSpace(e.SQL) == "" {
		return "", "0::int", nil
	}
	if err := mergeNamedArgs(args, e.Args); err != nil {
		return "", "", err
	}
	// LATERAL binds sd inside the eligibility query; a missing column fails loudly.
	return ` JOIN LATERAL (SELECT h.priority::int AS priority FROM (` + e.SQL + `) AS h LIMIT 1) e ON true`, `e.priority`, nil
}

package importstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/open-rails/contentkit/catalog"
	"github.com/open-rails/contentkit/channels"
	"github.com/open-rails/contentkit/content"
	"github.com/open-rails/contentkit/contentref"
	"github.com/open-rails/contentkit/entities"
	importer "github.com/open-rails/contentkit/importer"
	catalogstore "github.com/open-rails/contentkit/internal/catalogstore"
	channelstore "github.com/open-rails/contentkit/internal/channelstore"
	"github.com/open-rails/contentkit/internal/codes"
	contentstore "github.com/open-rails/contentkit/internal/contentstore"
	discoverystore "github.com/open-rails/contentkit/internal/discoverystore"
	entitystore "github.com/open-rails/contentkit/internal/entitystore"
	"github.com/open-rails/contentkit/internal/httpapi"
)

// ErrInvalid is a batch refused as a whole.
var ErrInvalid = errors.New("importer: invalid batch")

// chunk is the most records one transaction writes.
const chunk = 1000

// Options configures a Service over the engine's stores.
type Options struct {
	Pool     *pgxpool.Pool
	Schema   string
	Tenant   string
	Catalog  *catalogstore.Store
	Entities *entitystore.Store
	Channels *channelstore.Store
	Content  *contentstore.Runtime
	// Signals imports legacy reading into reading state; nil skips it.
	Signals *discoverystore.Service
	Logger  *slog.Logger
}

// Service is one tenant's bulk import.
type Service struct {
	o   Options
	ids string // content_external_ids
	qs  string
}

// New checks the options.
func New(o Options) (*Service, error) {
	if o.Pool == nil || o.Catalog == nil || o.Entities == nil || o.Content == nil || strings.TrimSpace(o.Tenant) == "" {
		return nil, errors.New("importer: Pool, Tenant, Catalog, Groups and Content are required")
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	return &Service{o: o, ids: pgx.Identifier{o.Schema, "content_external_ids"}.Sanitize(), qs: pgx.Identifier{o.Schema}.Sanitize()}, nil
}

var sourceRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,63}$`)

// Import writes a batch, section by section, then recounts the queued
// targets it asks for. It fails as a whole only for a batch it refuses
// outright or when ctx ends; records that fail are in the result, and a
// target that fails to recount stays queued and is counted in RecountsFailed.
func (s *Service) Import(ctx context.Context, b importer.Batch) (importer.Result, error) {
	res := importer.Result{Written: map[string]int{}, Failed: []importer.RecordFailure{}, IDs: map[string]map[string]string{}}
	if !sourceRE.MatchString(b.Source) {
		return res, fmt.Errorf("%w: source %q must match %s", ErrInvalid, b.Source, sourceRE)
	}
	if n := b.RecordCount(); n > importer.MaxRecords {
		return res, fmt.Errorf("%w: %d records; at most %d per batch", ErrInvalid, n, importer.MaxRecords)
	}
	if b.Recount < 0 || b.Recount > importer.MaxRecount {
		return res, fmt.Errorf("%w: recount %d; 0 to %d per batch", ErrInvalid, b.Recount, importer.MaxRecount)
	}
	if len(b.Channels) > 0 && s.o.Channels == nil {
		return res, fmt.Errorf("%w: channels are not configured", ErrInvalid)
	}
	run := &batchRun{s: s, b: b, res: &res}
	for _, sec := range run.sections() {
		if sec.n == 0 {
			continue
		}
		if sec.skip != "" {
			skipRecords(&res, sec.name, sec.n)
			s.o.Logger.InfoContext(ctx, "contentkit: import skipped "+sec.name, "reason", sec.skip, "records", sec.n)
			continue
		}
		for start := 0; start < sec.n; start += chunk {
			if err := s.runChunk(ctx, run, sec, start, min(start+chunk, sec.n)); err != nil {
				return res, err
			}
		}
	}
	if b.Recount > 0 {
		var err error
		if res.Recounted, res.RecountsFailed, err = s.o.Content.RecountQueued(ctx, b.Recount); err != nil {
			if ctx.Err() != nil {
				return res, ctx.Err()
			}
			s.o.Logger.WarnContext(ctx, "contentkit: import recount stopped; the rest stays queued", "recounted", res.Recounted, "err", err)
		}
	}
	if b.DeferRecounts || b.Recount > 0 {
		n, err := s.o.Content.QueuedRecounts(ctx)
		if err != nil {
			return res, err
		}
		res.RecountsQueued = &n
	}
	return res, nil
}

func skipRecords(r *importer.Result, section string, n int) {
	if r.Skipped == nil {
		r.Skipped = map[string]int{}
	}
	r.Skipped[section] += n
}

// mapping is one record's identity under the batch's source.
type mapping struct {
	Entity     string `json:"entity"`
	ExternalID string `json:"external_id"`
	ID         string `json:"id"`
	fresh      bool   // not stored yet
}

// pending is one prepared record: its store input and identities.
type pending struct {
	index    int
	external string
	in       any
	ids      []mapping
}

// section is one record entity of a batch.
type section struct {
	name string
	n    int
	skip string // why the engine skips it
	// prepare resolves record i into its store input.
	prepare func(r *resolver, i int) (in any, external string, err error)
	// write writes prepared inputs in tx. Given later, it leaves its
	// recounts there.
	write func(ctx context.Context, tx pgx.Tx, in []any, later *contentstore.Recounts) error
	// screen, if set, refuses in tx, each on its own, the prepared inputs
	// write would refuse: one error per input, nil for those it lets through.
	screen func(ctx context.Context, tx pgx.Tx, in []any) ([]error, error)
	// first, if set, reports whether a prepared input is written ahead of
	// the rest, so a retry in halves keeps the section's lock order.
	first func(in any) bool
}

// runChunk writes records [from, to) of a section in one transaction: those
// the screen lets through all together, else (one failed) in halves, each in
// its own savepoint and halved again until a failing one is a single record,
// so only failures are left out. After split writes it recounts once what the
// written ones touched; a batch that defers recounts queues them instead.
func (s *Service) runChunk(ctx context.Context, run *batchRun, sec section, from, to int) error {
	tx, err := s.o.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	r := &resolver{s: s, source: run.b.Source, known: map[extKey]string{}, loaded: map[extKey]bool{}, collect: true}
	for i := from; i < to; i++ {
		_, _, _ = sec.prepare(r, i)
	}
	if err := r.load(ctx, tx); err != nil {
		return err
	}
	r.collect = false
	var ready []pending
	for i := from; i < to; i++ {
		r.minted = nil
		in, external, err := sec.prepare(r, i)
		if err != nil {
			run.fail(sec.name, i, external, err)
			continue
		}
		if d, ok := in.(deletion); ok && d.id == "" {
			run.res.Unmapped = append(run.res.Unmapped, importer.UnmappedDelete{Index: i, Entity: d.entity, ExternalID: external})
			continue
		}
		if r.mergedEntity(in) {
			if run.res.Merged == nil {
				run.res.Merged = map[string]int{}
			}
			run.res.Merged[sec.name]++
			continue
		}
		ready = append(ready, pending{index: i, external: external, in: in, ids: r.minted})
	}
	if sec.first != nil {
		sort.SliceStable(ready, func(a, b int) bool { return sec.first(ready[a].in) && !sec.first(ready[b].in) })
	}
	if sec.screen != nil {
		if ready, err = s.screen(ctx, tx, run, sec, ready); err != nil {
			return err
		}
	}
	write := func(list []pending, later *contentstore.Recounts) error {
		sp, err := tx.Begin(ctx)
		if err != nil {
			return err
		}
		defer sp.Rollback(ctx)
		var ms []mapping
		ins := make([]any, len(list))
		for i, p := range list {
			ms, ins[i] = append(ms, p.ids...), p.in
		}
		createOnly, err := s.putIDs(ctx, sp, run.b.Source, ms)
		if err != nil {
			return err
		}
		if sec.name == importer.SectionContents {
			items := make([]catalog.ImportContent, len(ins))
			for i, in := range ins {
				items[i] = in.(catalog.ImportContent)
			}
			err = s.o.Catalog.Import(ctx, sp, items, createOnly)
		} else {
			err = sec.write(ctx, sp, ins, later)
		}
		if err != nil {
			return err
		}
		return sp.Commit(ctx)
	}
	var later contentstore.Recounts
	var settle *contentstore.Recounts
	if run.b.DeferRecounts {
		settle = &later
	}
	written := ready
	if err := write(ready, settle); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if sec.name == importer.SectionMemberships && len(ready) > 1 {
			sets := make([]entities.ContentEntities, len(ready))
			for i, p := range ready {
				sets[i] = p.in.(entities.ContentEntities)
			}
			if err := s.o.Entities.LockImportMemberships(ctx, tx, sets); err != nil {
				return err
			}
		}
		written, later, settle = nil, contentstore.Recounts{}, &later
		var split func(list []pending) error
		split = func(list []pending) error {
			for _, part := range halves(list) {
				var own contentstore.Recounts
				err := write(part, &own)
				switch {
				case err == nil:
					later.Merge(&own)
					written = append(written, part...)
				case ctx.Err() != nil:
					return ctx.Err()
				case len(part) > 1:
					if err := split(part); err != nil {
						return err
					}
				default:
					for _, p := range part {
						run.fail(sec.name, p.index, p.external, err)
					}
				}
			}
			return nil
		}
		if err := split(ready); err != nil {
			return err
		}
	}
	if settle != nil {
		finish := s.o.Content.Recount
		if run.b.DeferRecounts {
			finish = s.o.Content.QueueRecounts
		}
		if err := finish(ctx, tx, settle); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			for _, p := range written {
				run.fail(sec.name, p.index, p.external, err)
			}
			return nil
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	if s.o.Entities != nil {
		s.o.Entities.InvalidatePolicyCaches()
	}
	written = s.finish(ctx, run, sec, written)
	if len(written) > 0 {
		run.res.Written[sec.name] += len(written)
	}
	for _, p := range written {
		for _, m := range p.ids {
			if run.res.IDs[m.Entity] == nil {
				run.res.IDs[m.Entity] = map[string]string{}
			}
			run.res.IDs[m.Entity][m.ExternalID] = m.ID
		}
	}
	return nil
}

// halves splits list in two; a single record is its own half.
func halves(list []pending) [][]pending {
	if len(list) < 2 {
		return [][]pending{list}
	}
	return [][]pending{list[:len(list)/2], list[len(list)/2:]}
}

// screen fails the records the section's screen refuses and returns the
// rest. A screen that cannot run leaves them all to the write.
func (s *Service) screen(ctx context.Context, tx pgx.Tx, run *batchRun, sec section, ready []pending) ([]pending, error) {
	ins := make([]any, len(ready))
	for i, p := range ready {
		ins[i] = p.in
	}
	var errs []error
	err := pgx.BeginFunc(ctx, tx, func(sp pgx.Tx) (err error) {
		errs, err = sec.screen(ctx, sp, ins)
		return err
	})
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		s.o.Logger.WarnContext(ctx, "contentkit: import screen failed; the writes decide", "section", sec.name, "err", err)
		return ready, nil
	}
	kept := ready[:0]
	for i, p := range ready {
		if errs[i] != nil {
			run.fail(sec.name, p.index, p.external, errs[i])
			continue
		}
		kept = append(kept, p)
	}
	return kept, nil
}

// finish completes a committed chunk's channel lifecycle and entity media
// fences, and returns the records it finished. Identity is already durable,
// so a lost provider response or a failed fence can be retried by the same
// external ID. Finish outside the import transaction: embedded AuthKit may
// share this pool, and remote AuthKit may time out. A failure is a failed
// record, never success deferred to a worker.
func (s *Service) finish(ctx context.Context, run *batchRun, sec section, written []pending) []pending {
	channel, fenced := make([]string, len(written)), make([]entities.EntityID, len(written))
	var media []entities.EntityID
	for i, p := range written {
		switch input := p.in.(type) {
		case channels.Import:
			channel[i] = input.ID
		case entities.ImportEntity:
			fenced[i] = input.ID
		case deletion:
			switch input.entity {
			case importer.RecordChannel:
				channel[i] = input.id
			case importer.RecordEntity:
				fenced[i] = entities.EntityID(input.id)
			}
		}
		if fenced[i] != "" {
			media = append(media, fenced[i])
		}
	}
	// The chunk's fences together, else each, so only failures fail.
	together := s.o.Entities.FinishMedia(ctx, media)
	completed := written[:0]
	for i, p := range written {
		var err error
		switch {
		case channel[i] != "":
			err = s.o.Channels.Finish(ctx, []string{channel[i]})
		case fenced[i] != "" && together != nil:
			err = s.o.Entities.FinishMedia(ctx, []entities.EntityID{fenced[i]})
		}
		if err != nil {
			run.fail(sec.name, p.index, p.external, err)
			continue
		}
		completed = append(completed, p)
	}
	return completed
}

// putIDs records new identities, refusing one a concurrent import gave
// another id. Newly inserted content mappings must create their items.
func (s *Service) putIDs(ctx context.Context, tx pgx.Tx, source string, ms []mapping) ([]string, error) {
	var fresh []mapping
	for _, m := range ms {
		if m.fresh {
			fresh = append(fresh, m)
		}
	}
	if len(fresh) == 0 {
		return nil, nil
	}
	data, err := json.Marshal(fresh)
	if err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `WITH inserted AS (INSERT INTO `+s.ids+` (tenant_id, source, entity, external_id, id)
 SELECT $1, $2, r.entity, r.external_id, r.id FROM jsonb_to_recordset($3::jsonb) AS r(entity text, external_id text, id text)
 ON CONFLICT DO NOTHING RETURNING entity, id)
 SELECT id FROM inserted WHERE entity = $4`, s.o.Tenant, source, string(data), importer.RecordContent)
	if err != nil {
		return nil, err
	}
	createOnly, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	var clash string
	if err := tx.QueryRow(ctx, `SELECT coalesce(min(r.entity || ' ' || r.external_id), '') FROM jsonb_to_recordset($3::jsonb) AS r(entity text, external_id text, id text)
 JOIN `+s.ids+` x ON x.tenant_id = $1 AND x.source = $2 AND x.entity = r.entity AND x.external_id = r.external_id WHERE x.id <> r.id`,
		s.o.Tenant, source, string(data)).Scan(&clash); err != nil {
		return nil, err
	}
	if clash != "" {
		return nil, fmt.Errorf("%w: %s was imported concurrently with another id; retry", errConflict, clash)
	}
	return createOnly, nil
}

var (
	errNotFound = errors.New("not found")
)

var (
	errConflict = errors.New("conflict")
)

var (
	errInvalid = errors.New("invalid")
)

// batchRun is one Import's state.
type batchRun struct {
	s   *Service
	b   importer.Batch
	res *importer.Result
}

func (run *batchRun) fail(section string, index int, external string, err error) {
	code, msg := classify(err)
	if code == importer.CodeInternal {
		run.s.o.Logger.Error("contentkit: import record failed", "section", section, "index", index, "err", err)
	} else {
		run.s.o.Logger.Info("contentkit: import record refused", "section", section, "index", index, "external_id", external, "code", code, "err", err)
	}
	run.res.Failed = append(run.res.Failed, importer.RecordFailure{Section: section, Index: index, ExternalID: external, Code: code, Error: msg})
}

// classify maps a store's error to a failure code and the rule the record
// broke, without internals (fail logs them).
func classify(err error) (string, string) {
	var pg *pgconn.PgError
	switch {
	case errors.Is(err, contentstore.ErrSubjectErased):
		return importer.CodeErased, "The person was erased."
	case errors.Is(err, errNotFound), errors.Is(err, catalogstore.ErrNotFound), errors.Is(err, entitystore.ErrNotFound),
		errors.Is(err, contentstore.ErrNotFound), errors.Is(err, codes.ErrNotFound), errors.Is(err, discoverystore.ErrNotFound):
		return importer.CodeNotFound, httpapi.Rule(err, httpapi.CodeNotFound)
	case errors.Is(err, errConflict), errors.Is(err, catalogstore.ErrConflict), errors.Is(err, entitystore.ErrConflict),
		errors.Is(err, contentstore.ErrConflict), errors.Is(err, codes.ErrConflict):
		return importer.CodeConflict, httpapi.Rule(err, httpapi.CodeConflict)
	case errors.Is(err, errInvalid), errors.Is(err, catalogstore.ErrInvalid), errors.Is(err, entities.ErrInvalid),
		errors.Is(err, contentstore.ErrInvalid), errors.Is(err, codes.ErrInvalid), errors.Is(err, discoverystore.ErrInvalid), errors.Is(err, contentref.ErrInvalidID):
		return importer.CodeInvalid, httpapi.Rule(err, httpapi.CodeInvalidRequest)
	case errors.As(err, &pg):
		switch {
		case pg.Code == "23505":
			return importer.CodeConflict, httpapi.Message(httpapi.CodeConflict)
		case pg.Code == "23503":
			return importer.CodeNotFound, httpapi.Message(httpapi.CodeNotFound)
		case strings.HasPrefix(pg.Code, "23"), strings.HasPrefix(pg.Code, "22"):
			return importer.CodeInvalid, httpapi.Message(httpapi.CodeInvalidRequest)
		}
	}
	return importer.CodeInternal, httpapi.Message(httpapi.CodeInternal)
}

// extKey is an external id of an entity.
type extKey struct{ entity, external string }

// resolver maps refs and identities to ids. A first pass collects what a
// chunk names (load reads it); the second resolves.
type resolver struct {
	s       *Service
	source  string
	collect bool
	keys    []extKey
	direct  []string // ids named directly, whose facts load reads
	known   map[extKey]string
	loaded  map[extKey]bool // identities read from the store, not minted by this chunk
	minted  []mapping       // the record's identities

	contentKind    map[string]string
	versionContent map[string]string
	entityKind     map[string]string
	entityMerged   map[string]string
	comments       map[string]bool
}

// own is a record's id: the one its external id maps to, else the one given
// (or a new one, timed createdAt), recorded with the record.
func (r *resolver) own(entity, external, given string, createdAt *time.Time) (string, error) {
	external = strings.TrimSpace(external)
	if external == "" || len(external) > 256 || strings.IndexByte(external, 0) >= 0 {
		return "", fmt.Errorf("%w: a %s needs an external_id of 1-256 bytes without NUL", errInvalid, entity)
	}
	k := extKey{entity, external}
	if r.collect {
		r.keys = append(r.keys, k)
		return given, nil
	}
	if given != "" {
		if err := contentref.ValidateID(given); err != nil {
			return "", fmt.Errorf("%w: %s %s id: %v", errInvalid, entity, external, err)
		}
	}
	id, stored := r.known[k]
	switch {
	case stored && given != "" && given != id:
		return "", fmt.Errorf("%w: %s %s is imported as %s, not %s", errConflict, entity, external, id, given)
	case !stored && given != "":
		id = given
	case !stored && createdAt != nil:
		id = contentref.IDAt(*createdAt)
	case !stored:
		id = contentref.NewID()
	}
	if !stored {
		r.known[k] = id // later records of the chunk name it
	}
	// An id minted for an earlier record of the chunk is still fresh: that
	// record may fail and roll back its mapping.
	r.minted = append(r.minted, mapping{Entity: entity, ExternalID: external, ID: id, fresh: !r.loaded[k]})
	return id, nil
}

// mergedEntity: in writes or deletes a merged entity, which stays as it is.
func (r *resolver) mergedEntity(in any) bool {
	switch v := in.(type) {
	case entities.ImportEntity:
		return r.entityMerged[string(v.ID)] != ""
	case deletion:
		return v.entity == importer.RecordEntity && r.entityMerged[v.id] != ""
	}
	return false
}

// ref is the id a reference names; a merged entity's is its survivor's.
func (r *resolver) ref(entity string, ref importer.Ref) (string, error) {
	id, err := r.mapped(entity, ref)
	if err == nil && entity == importer.RecordEntity && r.entityMerged[id] != "" {
		id = r.entityMerged[id]
	}
	return id, err
}

// mapped is the id a reference names, a merged entity's own.
func (r *resolver) mapped(entity string, ref importer.Ref) (string, error) {
	id := ref.ID
	switch {
	case ref.ID != "" && ref.ExternalID != "":
		return "", fmt.Errorf("%w: a %s reference names an id or an external_id, not both", errInvalid, entity)
	case ref.ID != "":
		// Checked before load reads it: a NUL fails the record, not the chunk.
		if err := contentref.ValidateID(ref.ID); err != nil {
			return "", fmt.Errorf("%w: %s id: %v", errInvalid, entity, err)
		}
		if r.collect {
			r.direct = append(r.direct, ref.ID)
			return ref.ID, nil
		}
	case ref.ExternalID != "":
		if strings.IndexByte(ref.ExternalID, 0) >= 0 {
			return "", fmt.Errorf("%w: a %s external_id has a NUL byte", errInvalid, entity)
		}
		k := extKey{entity, ref.ExternalID}
		if r.collect {
			r.keys = append(r.keys, k)
			return "", nil
		}
		var ok bool
		id, ok = r.known[k]
		if !ok {
			return "", fmt.Errorf("%w: %s %s is not imported", errNotFound, entity, ref.ExternalID)
		}
	default:
		return "", fmt.Errorf("%w: a %s reference names an id or an external_id", errInvalid, entity)
	}
	return id, nil
}

// load reads the chunk's external ids, then the kinds and contents of the
// records it names.
func (r *resolver) load(ctx context.Context, tx pgx.Tx) error {
	if len(r.keys) > 0 {
		entities, externals := make([]string, len(r.keys)), make([]string, len(r.keys))
		for i, k := range r.keys {
			entities[i], externals[i] = k.entity, k.external
		}
		rows, err := tx.Query(ctx, `SELECT x.entity, x.external_id, x.id FROM unnest($3::text[], $4::text[]) AS k(entity, external_id)
 JOIN `+r.s.ids+` x ON x.tenant_id = $1 AND x.source = $2 AND x.entity = k.entity AND x.external_id = k.external_id`,
			r.s.o.Tenant, r.source, entities, externals)
		if err != nil {
			return err
		}
		for rows.Next() {
			var k extKey
			var id string
			if err := rows.Scan(&k.entity, &k.external, &id); err != nil {
				rows.Close()
				return err
			}
			r.known[k], r.loaded[k] = id, true
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
	}
	ids := append([]string(nil), r.direct...)
	for _, id := range r.known {
		ids = append(ids, id)
	}
	r.contentKind, r.versionContent, r.entityKind, r.comments = map[string]string{}, map[string]string{}, map[string]string{}, map[string]bool{}
	r.entityMerged = map[string]string{}
	if len(ids) == 0 {
		return nil
	}
	// Comment ids are uuids; only well-formed ids reach that column.
	uuids := make([]string, 0, len(ids))
	for _, id := range ids {
		if contentref.ValidateID(id) == nil {
			uuids = append(uuids, id)
		}
	}
	rows, err := tx.Query(ctx, `SELECT 'c', id, kind, '', '' FROM `+r.s.qs+`.content_items WHERE tenant_id = $1 AND id = ANY($2)
 UNION ALL SELECT 'v', id, content_id, '', '' FROM `+r.s.qs+`.content_versions WHERE tenant_id = $1 AND id = ANY($2)
 UNION ALL SELECT 'g', id, kind, state, coalesce(merged_into, '') FROM `+r.s.qs+`.content_entities WHERE tenant_id = $1 AND id = ANY($2)
 UNION ALL SELECT 'm', id::text, '', '', '' FROM `+r.s.qs+`.content_comments WHERE tenant_id = $1 AND id = ANY($3::uuid[])`, r.s.o.Tenant, ids, uuids)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var t, id, v, state, mergedInto string
		if err := rows.Scan(&t, &id, &v, &state, &mergedInto); err != nil {
			return err
		}
		switch t {
		case "c":
			r.contentKind[id] = v
		case "v":
			r.versionContent[id] = v
		case "g":
			r.entityKind[id] = v
			if state == string(entities.StateMerged) {
				r.entityMerged[id] = mergedInto
				r.entityKind[mergedInto] = v
			}
		case "m":
			r.comments[id] = true
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	// A version's content is a fact too.
	var contents []string
	for _, c := range r.versionContent {
		if _, ok := r.contentKind[c]; !ok {
			contents = append(contents, c)
		}
	}
	if len(contents) == 0 {
		return nil
	}
	more, err := tx.Query(ctx, `SELECT id, kind FROM `+r.s.qs+`.content_items WHERE tenant_id = $1 AND id = ANY($2)`, r.s.o.Tenant, contents)
	if err != nil {
		return err
	}
	defer more.Close()
	for more.Next() {
		var id, kind string
		if err := more.Scan(&id, &kind); err != nil {
			return err
		}
		r.contentKind[id] = kind
	}
	return more.Err()
}

// resolved is what a TargetRef names.
type resolved struct {
	ref     contentref.ContentRef // kind and id, version for a version target
	entity  string                // an entity target's id
	content string                // the content of a content or version target
	version string
	comment string
}

// Target kinds a section allows.
const (
	allowContent = 1 << iota
	allowVersion
	allowEntity
	allowChannel
	allowComment
)

// target resolves t to what it names, within what the section allows.
func (r *resolver) target(t importer.TargetRef, allow int) (resolved, error) {
	var out resolved
	n := 0
	for _, p := range []*importer.Ref{t.Entity, t.Channel, t.Comment} {
		if p != nil {
			n++
		}
	}
	if t.Content != nil || t.Version != nil {
		n++
	}
	if n != 1 {
		return out, fmt.Errorf("%w: a target names content (or version), an entity, a channel or a comment", errInvalid)
	}
	tenant := r.s.o.Tenant
	switch {
	case t.Channel != nil:
		if allow&allowChannel == 0 || r.s.o.Channels == nil {
			return out, fmt.Errorf("%w: a channel is no target here", errInvalid)
		}
		id, err := r.ref(importer.RecordChannel, *t.Channel)
		if err != nil || r.collect {
			return out, err
		}
		if r.entityKind[id] != "channel" {
			return out, fmt.Errorf("%w: channel %s", errNotFound, id)
		}
		out.ref = contentref.New(tenant, "channel", id)
	case t.Entity != nil:
		if allow&allowEntity == 0 {
			return out, fmt.Errorf("%w: a group is no target here", errInvalid)
		}
		id, err := r.ref(importer.RecordEntity, *t.Entity)
		if err != nil || r.collect {
			return out, err
		}
		kind, ok := r.entityKind[id]
		if !ok || kind == "channel" {
			return out, fmt.Errorf("%w: group %s", errNotFound, id)
		}
		out.entity, out.ref = id, contentref.New(tenant, kind, id)
	case t.Comment != nil:
		if allow&allowComment == 0 {
			return out, fmt.Errorf("%w: a comment is no target here", errInvalid)
		}
		id, err := r.ref(importer.RecordComment, *t.Comment)
		if err != nil || r.collect {
			return out, err
		}
		if !r.comments[id] {
			return out, fmt.Errorf("%w: comment %s", errNotFound, id)
		}
		out.comment, out.ref = id, contentref.New(tenant, content.KindComment, id)
	default:
		var cid, vid string
		var err error
		if t.Content != nil {
			if cid, err = r.ref(importer.RecordContent, *t.Content); err != nil {
				return out, err
			}
		}
		if t.Version != nil {
			if allow&allowVersion == 0 {
				return out, fmt.Errorf("%w: a version is no target here", errInvalid)
			}
			if vid, err = r.ref(importer.RecordVersion, *t.Version); err != nil {
				return out, err
			}
		} else if allow&allowContent == 0 {
			return out, fmt.Errorf("%w: a content item is no target here", errInvalid)
		}
		if r.collect {
			return out, nil
		}
		if vid != "" {
			owner, ok := r.versionContent[vid]
			switch {
			case !ok:
				return out, fmt.Errorf("%w: version %s", errNotFound, vid)
			case cid != "" && cid != owner:
				return out, fmt.Errorf("%w: version %s is not of content %s", errInvalid, vid, cid)
			}
			cid = owner
		}
		kind, ok := r.contentKind[cid]
		if !ok {
			return out, fmt.Errorf("%w: content %s", errNotFound, cid)
		}
		out.content, out.version, out.ref = cid, vid, contentref.NewVersion(tenant, kind, cid, vid)
	}
	return out, nil
}

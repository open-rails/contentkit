package discoverystore

import (
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/open-rails/contentkit/access"
	discovery "github.com/open-rails/contentkit/discovery"
	channelstore "github.com/open-rails/contentkit/internal/channelstore"
	"github.com/open-rails/contentkit/internal/domainpolicy"
	entitlement "github.com/open-rails/contentkit/internal/entitlement"
	entitystore "github.com/open-rails/contentkit/internal/entitystore"
	"github.com/open-rails/contentkit/internal/locationpolicy"
	"github.com/open-rails/contentkit/internal/rankings"
	"github.com/open-rails/contentkit/internal/readingstore"
	"github.com/open-rails/contentkit/internal/resolve"
	"github.com/open-rails/contentkit/internal/subject"
	"github.com/open-rails/contentkit/kinds"
)

var (
	ErrInvalid = errors.New("discovery: invalid request")
)

var (
	ErrNotFound = errors.New("discovery: not found")
)

// Options configure a Service.
type Options struct {
	Pool *pgxpool.Pool
	// ReadPool is an optional read-only replica pool for discovery queries.
	// Nil falls back to Pool.
	ReadPool *pgxpool.Pool
	Schema   string
	Tenant   string
	Kinds    kinds.Config
	// Visibility is the catalog's visibility rule; every read applies it.
	Visibility Visibility
	// Resolver decides direct reads: the anchor of a similar list and the
	// content a bookmark names.
	Resolver resolve.Resolver
	// Gate decides each card's access.
	Gate *entitlement.Gate
	// Reading is the signed-in readers' reading state and bookmarks in Postgres.
	Reading *readingstore.Store
	// Entities names the entities on cards and in typeahead.
	Entities *entitystore.Store
	// Channels resolves the primary authoring home independently of metadata.
	Channels *channelstore.Store
	// Media resolves cards' covers and ladders; nil leaves them out.
	Media discovery.Media
	// Rankings serve pushed ranking snapshots (popular sort)
	// and pure-Postgres entity/tag similar lists. Required.
	Rankings *rankings.Engine
	// Tenure supplies elapsed access to configured tiers; nil omits it from
	// account statistics. Billing adapters may implement access.TenureReader.
	Tenure access.TenureReader
	// DomainPolicyCache optionally caches domainpolicy.Resolve lookups.
	DomainPolicyCache *domainpolicy.Cache
	// LocationPolicyCache optionally caches locationpolicy rule lookups.
	LocationPolicyCache *locationpolicy.Cache
	Logger              *slog.Logger
	Now                 func() time.Time
}

// Service serves discovery for one tenant.
type Service struct {
	o         Options
	appID     uuid.UUID
	t         tables
	summaries summaryCache
	releases  releasesCache
}

type tables struct {
	facets, items, versions, versionText, codes, memberships, entities, prefs, favorites, reactions, counts, views, erased, creators, comments, reposts, reading string
}

// New validates o.
func New(o Options) (*Service, error) {
	if o.Pool == nil || strings.TrimSpace(o.Schema) == "" || strings.TrimSpace(o.Tenant) == "" {
		return nil, errors.New("discovery: Pool, Schema and Tenant are required")
	}
	if o.Visibility == nil || o.Resolver == nil || o.Gate == nil || o.Entities == nil || o.Reading == nil || o.Rankings == nil {
		return nil, errors.New("discovery: Visibility, Resolver, Gate, Groups, Reading and Rankings are required")
	}
	if err := o.Kinds.Validate(); err != nil {
		return nil, fmt.Errorf("discovery: Kinds: %w", err)
	}
	if o.ReadPool == nil {
		o.ReadPool = o.Pool
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	q := func(t string) string { return pgx.Identifier{o.Schema, t}.Sanitize() }
	app, err := uuid.Parse(o.Tenant)
	if err != nil {
		return nil, fmt.Errorf("discovery: Tenant %q is not an app id", o.Tenant)
	}
	s := &Service{o: o, appID: app, t: tables{facets: q("content_facets"), items: q("content_items"), versions: q("content_versions"),
		versionText: q("content_version_text"), codes: q("content_codes"), memberships: q("content_memberships"),
		entities: q("content_entities"), prefs: q("content_filter_prefs"), favorites: q("content_favorites"), reactions: q("content_reactions"), counts: q("content_interaction_counts"),
		views:  q("content_view_counts"),
		erased: q("content_erased_subjects"), creators: q("content_creators"),
		comments: q("content_comments"),
		reposts:  q("content_channel_reposts"), reading: q("reading_state")}}
	return s, nil
}

func (s *Service) readPool() *pgxpool.Pool {
	if s.o.ReadPool != nil {
		return s.o.ReadPool
	}
	return s.o.Pool
}

// app is the tenant as the UUID reading state is keyed by.
func (s *Service) app() uuid.UUID { return s.appID }

func (s *Service) now() time.Time { return s.o.Now() }

// reader is the signed-in account UUID reading state belongs to; false when
// anonymous or non-UUID.
func (s *Service) reader(r discovery.Reader) (uuid.UUID, bool) {
	if !r.Actor.Member() {
		return uuid.Nil, false
	}
	return subject.Account(r.Actor.AccountID)
}

// languages is the configured languages, the fallback order of text.
func (s *Service) languages() []string { return s.o.Kinds.Languages }

// displayLanguage resolves a requested display language: a configured one,
// else the first configured.
func (s *Service) displayLanguage(l string) (string, error) {
	l = strings.ToLower(strings.TrimSpace(l))
	if l == "" {
		return s.o.Kinds.Languages[0], nil
	}
	return l, s.checkLanguage(l)
}

func (s *Service) checkLanguage(l string) error {
	for _, c := range s.o.Kinds.Languages {
		if c == l {
			return nil
		}
	}
	return fmt.Errorf("%w: language %q is not configured", ErrInvalid, l)
}

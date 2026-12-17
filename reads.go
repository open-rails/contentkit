package contentkit

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/open-rails/contentkit/access"
	"github.com/open-rails/contentkit/catalog"
	"github.com/open-rails/contentkit/content"
	"github.com/open-rails/contentkit/contenturl"
	catalogstore "github.com/open-rails/contentkit/internal/catalogstore"
	"github.com/open-rails/contentkit/internal/endpoint"
	entitlement "github.com/open-rails/contentkit/internal/entitlement"
	"github.com/open-rails/contentkit/internal/gate"
	"github.com/open-rails/contentkit/internal/locationpolicy"
	"github.com/open-rails/contentkit/media"
)

var (
	// ErrNotFound reports a missing or hidden item on direct Engine reads.
	ErrNotFound = errors.New("contentkit: not found")
	// ErrGone reports permanently removed content on direct Engine reads.
	ErrGone = errors.New("contentkit: gone")
	// ErrInvalid reports malformed parameters on direct Engine reads.
	ErrInvalid = errors.New("contentkit: invalid request")
)

// SecureEndpoint refuses a URL a bearer credential or API key would cross in
// clear: it must use https, or http only to a loopback host.
func SecureEndpoint(raw string) error {
	_, err := endpoint.Secure(raw)
	return err
}

func normalizeDirectActor(actor access.Actor) access.Actor {
	if !actor.Anonymous && actor.ID == "" && actor.AccountID == "" {
		actor.Anonymous = true
	}
	return actor
}

// directReadCtx installs a request entitlement memo, direct gate context, and
// (when not already present on ctx) location policy state for host + actor.
// Returns siteBlocked=true when a whole-site location rule blocks the visitor.
func (e *Engine) directReadCtx(ctx context.Context, host string, actor access.Actor) (context.Context, bool, error) {
	ctx = entitlement.WithMemo(ctx)
	if !gate.InRequest(ctx) {
		ctx = gate.WithDirectRequest(ctx, host, actor)
	}
	if !locationpolicy.HasRequest(ctx) {
		ip, ipText := parseVisitorIP(actor.IP)
		var loc content.VisitorLocation
		if e.geo != nil && e.geo.Configured() && ip.IsValid() {
			loc = e.geo.Lookup(ctx, ip)
		}
		ctx = locationpolicy.WithLocation(ctx, loc)
		d, _ := e.cfg.Content.DomainFor(host)
		block, err := e.locationCache.Prime(ctx, e.readerPool(), e.schema, e.cfg.Scope.AppID.String(), locationpolicy.DomainName(d.Name), ipText)
		if err != nil {
			return ctx, false, err
		}
		if block.Site {
			return ctx, true, nil
		}
	}
	return ctx, false, nil
}

// ResolveCode resolves a content code (any Crockford spelling) directly without
// an HTTP/JSON loopback, reusing any caller locationpolicy decision on ctx.
// Returns ErrInvalid for a malformed code or unknown language, ErrNotFound for
// unknown or hidden content, and ErrGone for removed content.
func (e *Engine) ResolveCode(ctx context.Context, host, code, lang, versionCode string) (contenturl.Resolved, error) {
	if e.erasureRecovery {
		return contenturl.Resolved{}, ErrErasureReplayRequired
	}
	actor := normalizeDirectActor(gate.Actor(ctx))
	ctx, blocked, err := e.directReadCtx(ctx, host, actor)
	if err != nil {
		return contenturl.Resolved{}, err
	}
	if blocked {
		return contenturl.Resolved{}, ErrNotFound
	}
	out, vis, err := e.urls.ResolveDirect(ctx, code, lang, versionCode, func(vctx context.Context, links []contenturl.Link) ([]contenturl.Visibility, error) {
		return e.codeVisibility(vctx, host, actor, links)
	})
	if err != nil {
		if errors.Is(err, contenturl.ErrInvalid) {
			return contenturl.Resolved{}, fmt.Errorf("%w: %w", ErrInvalid, err)
		}
		return contenturl.Resolved{}, err
	}
	switch vis {
	case contenturl.Visible, contenturl.Preview:
		return out, nil
	case contenturl.Gone:
		return contenturl.Resolved{}, ErrGone
	default:
		return contenturl.Resolved{}, ErrNotFound
	}
}

// GetContent reads a single content item directly without an HTTP/JSON
// loopback, applying domain, location, language, and access rules for actor on
// host. Returns ErrNotFound when the item does not exist or is not visible.
func (e *Engine) GetContent(ctx context.Context, actor access.Actor, host, id, lang, version string) (*catalog.Content, error) {
	return e.getContent(ctx, actor, host, id, lang, version, false)
}

// GetContentMeta reads a single content item's metadata (title, description,
// cover, canonical path, entities, channel, and versions) directly without
// signing private body images or querying viewer standing, for SSR metadata
// rendering. Returns ErrNotFound when the item does not exist or is hidden.
func (e *Engine) GetContentMeta(ctx context.Context, actor access.Actor, host, id, lang string) (*catalog.Content, error) {
	return e.getContent(ctx, actor, host, id, lang, "", true)
}

func (e *Engine) getContent(ctx context.Context, actor access.Actor, host, id, lang, version string, meta bool) (*catalog.Content, error) {
	if e.erasureRecovery {
		return nil, ErrErasureReplayRequired
	}
	actor = normalizeDirectActor(actor)
	ctx, blocked, err := e.directReadCtx(ctx, host, actor)
	if err != nil {
		return nil, err
	}
	if blocked {
		return nil, ErrNotFound
	}
	got, err := e.catalog.Content(ctx, catalog.ViewerOptions{Actor: actor, Host: host, Language: lang}, id, version, meta)
	if err != nil {
		if errors.Is(err, catalogstore.ErrNotFound) {
			return nil, ErrNotFound
		}
		if errors.Is(err, catalogstore.ErrInvalid) {
			return nil, fmt.Errorf("%w: %w", ErrInvalid, err)
		}
		return nil, err
	}
	return got, nil
}

// CatalogTotals counts listed content per kind, tier, and language for host's
// site directly from the catalog's background-refreshed totals cache without an
// HTTP/JSON loopback.
func (e *Engine) CatalogTotals(ctx context.Context, host string, q catalog.TotalsQuery) (catalog.Totals, error) {
	if e.erasureRecovery {
		return catalog.Totals{}, ErrErasureReplayRequired
	}
	if q.Domain == "" && host != "" {
		h := host
		if cut, _, ok := strings.Cut(h, ":"); ok {
			h = cut
		}
		site, _ := e.cfg.Content.DomainFor(strings.ToLower(h))
		q.Domain = site.Name
	}
	out, err := e.catalog.Totals(ctx, q)
	if err != nil && errors.Is(err, catalogstore.ErrInvalid) {
		return out, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	return out, err
}

// MediaCovers resolves the current published cover image of each id in kind in
// one batched read against the media item cache (PGCache.Images on readPool),
// avoiding per-item media lookups and S3 fallback reads. IDs without a
// published cover are omitted from the returned map.
func (e *Engine) MediaCovers(ctx context.Context, kind string, ids []string) (map[string]media.PublicImage, error) {
	if e.erasureRecovery {
		return nil, ErrErasureReplayRequired
	}
	out := make(map[string]media.PublicImage, len(ids))
	if len(ids) == 0 || e.media == nil || e.media.cache == nil || e.media.reg == nil {
		return out, nil
	}
	k, err := e.media.reg.Kind(kind)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	if !slices.ContainsFunc(k.Public, func(p media.Public) bool { return p.Name == media.CoverPreset }) {
		return out, nil
	}
	qs := make([]media.ImageQuery, 0, len(ids))
	reqIDs := make([]string, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		ref, err := e.media.reg.Ref(kind, id)
		if err != nil {
			continue
		}
		qs = append(qs, media.ImageQuery{Ref: ref, Preset: media.CoverPreset})
		reqIDs = append(reqIDs, id)
	}
	if len(qs) == 0 {
		return out, nil
	}
	got, err := e.media.cache.Images(ctx, qs...)
	if err != nil {
		return nil, err
	}
	for i, imgs := range got {
		if len(imgs) > 0 && len(imgs[0].Renditions) > 0 {
			out[reqIDs[i]] = imgs[0]
		}
	}
	return out, nil
}

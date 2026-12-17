package contentkit

import (
	"context"
	"net"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/open-rails/authkit/auth"
	"github.com/open-rails/contentkit/access"
	"github.com/open-rails/contentkit/catalog"
	"github.com/open-rails/contentkit/content"
	catalogstore "github.com/open-rails/contentkit/internal/catalogstore"
	"github.com/open-rails/contentkit/internal/locationpolicy"
	"github.com/open-rails/contentkit/internal/readerprefs"
)

// ExportCatalogQuery configures a keyset-paginated app-wide catalog export.
type ExportCatalogQuery struct {
	After string   // keyset cursor (last returned Content.ID); empty starts from beginning
	Limit int      // 1..200 (default 100)
	Kinds []string // optional filter by content kind (e.g. "gallery", "video"); empty = all kinds
}

// ExportCatalogPage is one keyset-paginated slice of exported published catalog items.
type ExportCatalogPage struct {
	Items      []catalog.Content
	NextCursor string
	HasMore    bool
}

// UpdatedContentCountsQuery configures a keyset-paginated delta query over
// content-level interaction counts ordered by (UpdatedAt ASC, ContentID ASC).
type UpdatedContentCountsQuery struct {
	Since   time.Time // lower-bound timestamp (inclusive when AfterID is empty; zero starts from the beginning)
	AfterID string    // keyset tie-breaker (last returned ContentID at Since); requires non-zero Since
	Limit   int       // 1..200 (default 100)
	Kinds   []string  // optional filter by content kind (e.g. "gallery", "video"); empty = all configured content kinds
}

// UpdatedContentCountsPage is one keyset-paginated slice of content items
// whose content-level interaction counts changed at or after the query watermark.
type UpdatedContentCountsPage struct {
	Items       []catalog.UpdatedContentCount
	NextSince   time.Time
	NextAfterID string
	HasMore     bool
}

// ViewerVisibilityInput identifies the visitor, host, and optional reader
// preferences for projecting domain, preference, and GeoIP visibility rules.
type ViewerVisibilityInput struct {
	IP                string
	Host              string
	UserID            string // empty for anonymous visitors
	PreferencesHeader string // optional ContentKit-Reader-Preferences header value
}

// ViewerVisibility is the effective domain, reader-preference, and location
// policy projection for one viewer.
type ViewerVisibility struct {
	SiteBlocked        bool
	Domain             string
	Country            string
	RequiredEntityIDs  []string // from matched domain require_entities
	ExcludedEntityIDs  []string // sorted, deduped union of domain hard hides + reader toggle hides + matched location-rule entity blocks
	ExcludedContentIDs []string // sorted, deduped matched location-rule content blocks
}

// ExportCatalogPage returns one O(N) keyset-paginated page of published,
// non-deleted, live content items across the app's tenant ordered by ID
// ascending. Domain policies are bypassed and internal entities are preserved
// so hosts can sync the full catalog without reading ContentKit's schema.
func (e *Engine) ExportCatalogPage(ctx context.Context, q ExportCatalogQuery) (ExportCatalogPage, error) {
	if e.erasureRecovery {
		return ExportCatalogPage{}, ErrErasureReplayRequired
	}
	page, err := e.catalog.ExportPage(ctx, catalogstore.ExportQuery{
		After: q.After,
		Limit: q.Limit,
		Kinds: q.Kinds,
	})
	if err != nil {
		return ExportCatalogPage{}, err
	}
	return ExportCatalogPage{
		Items:      page.Items,
		NextCursor: page.NextCursor,
		HasMore:    page.HasMore,
	}, nil
}

// ExportCatalogByIDs hydrates the requested content IDs using the same
// management-bypass and internal-entity-preserving semantics as
// ExportCatalogPage, for incremental event-driven catalog syncers.
func (e *Engine) ExportCatalogByIDs(ctx context.Context, ids []string) ([]catalog.Content, error) {
	if e.erasureRecovery {
		return nil, ErrErasureReplayRequired
	}
	return e.catalog.ExportByIDs(ctx, ids)
}

// ListUpdatedContentCountsSince returns one keyset-paginated page of content
// items whose content-level interaction counts changed at or after q.Since,
// ordered by (UpdatedAt ASC, ContentID ASC). Comment, entity, and version-level
// count rows are excluded; when q.Kinds is empty, all configured content kinds
// are included.
func (e *Engine) ListUpdatedContentCountsSince(ctx context.Context, q UpdatedContentCountsQuery) (UpdatedContentCountsPage, error) {
	if e.erasureRecovery {
		return UpdatedContentCountsPage{}, ErrErasureReplayRequired
	}
	page, err := e.catalog.ListUpdatedContentCountsSince(ctx, catalogstore.UpdatedContentCountsQuery{
		Since:   q.Since,
		AfterID: q.AfterID,
		Limit:   q.Limit,
		Kinds:   q.Kinds,
	})
	if err != nil {
		return UpdatedContentCountsPage{}, err
	}
	return UpdatedContentCountsPage{
		Items:       page.Items,
		NextSince:   page.NextSince,
		NextAfterID: page.NextAfterID,
		HasMore:     page.HasMore,
	}, nil
}

// ViewerVisibility evaluates domain policy, reader preference overrides, and
// GeoIP/network location rules for a viewer without modifying ContentKit state.
// Policy evaluation errors fail closed and are returned directly.
func (e *Engine) ViewerVisibility(ctx context.Context, in ViewerVisibilityInput) (ViewerVisibility, error) {
	if e.erasureRecovery {
		return ViewerVisibility{}, ErrErasureReplayRequired
	}
	ip, ipText := parseVisitorIP(in.IP)
	var loc content.VisitorLocation
	if e.geo != nil {
		loc = e.geo.Lookup(ctx, ip)
	}
	ctx = locationpolicy.WithLocation(ctx, loc)
	domain, _ := e.cfg.Content.DomainFor(in.Host)
	domainName := locationpolicy.DomainName(domain.Name)
	block, err := e.locationCache.Resolve(ctx, e.readerPool(), e.schema, e.cfg.Scope.AppID.String(), domainName, ipText)
	if err != nil {
		return ViewerVisibility{}, err
	}
	if block.Site {
		return ViewerVisibility{
			SiteBlocked:        true,
			Domain:             domainName,
			Country:            loc.Country,
			RequiredEntityIDs:  []string{},
			ExcludedEntityIDs:  []string{},
			ExcludedContentIDs: []string{},
		}, nil
	}
	var actor access.Actor
	if uid := strings.TrimSpace(in.UserID); uid != "" {
		actor = access.Actor{ID: uid, Kind: auth.SubjectUser}
	} else {
		actor = access.Actor{Anonymous: true}
		if in.PreferencesHeader != "" {
			ctx = readerprefs.WithHeader(ctx, []string{in.PreferencesHeader})
		}
	}
	domVis, err := e.catalog.DomainVisibility(ctx, actor, in.Host)
	if err != nil {
		return ViewerVisibility{}, err
	}
	excludedEntities := make([]string, 0, len(domVis.ExcludedEntityIDs)+len(block.EntityIDs))
	excludedEntities = append(excludedEntities, domVis.ExcludedEntityIDs...)
	excludedEntities = append(excludedEntities, block.EntityIDs...)
	return ViewerVisibility{
		SiteBlocked:        false,
		Domain:             domVis.Domain,
		Country:            loc.Country,
		RequiredEntityIDs:  domVis.RequiredEntityIDs,
		ExcludedEntityIDs:  sortedUniqueStrings(excludedEntities),
		ExcludedContentIDs: sortedUniqueStrings(block.ContentIDs),
	}, nil
}

func parseVisitorIP(raw string) (netip.Addr, string) {
	ipText := strings.TrimSpace(raw)
	if hostIP, _, err := net.SplitHostPort(ipText); err == nil {
		ipText = hostIP
	}
	ip, err := netip.ParseAddr(ipText)
	if err != nil || !ip.IsValid() {
		return netip.Addr{}, ipText
	}
	ip = ip.Unmap()
	return ip, ip.String()
}

func sortedUniqueStrings(in []string) []string {
	if len(in) == 0 {
		return []string{}
	}
	out := slices.Clone(in)
	slices.Sort(out)
	out = slices.Compact(out)
	if len(out) == 0 {
		return []string{}
	}
	return out
}

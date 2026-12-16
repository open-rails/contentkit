package contentkit

import (
	"context"
	"net/http"
	"net/netip"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/open-rails/contentkit/content"
	"github.com/open-rails/contentkit/internal/domainpolicy"
	"github.com/open-rails/contentkit/internal/httpapi"
	"github.com/open-rails/contentkit/internal/locationpolicy"
)

// SiteBlock describes the location and entry kind that matched a whole-site rule.
type SiteBlock struct {
	content.VisitorLocation
	Kind   string `json:"kind"`
	RuleID string `json:"rule_id"`
}

func (e *Engine) readerPool() *pgxpool.Pool {
	if e.readPool != nil {
		return e.readPool
	}
	return e.pool
}

// SiteBlock checks the tenant's current enabled whole-site rules for a visitor.
// A GeoIP miss never matches countries or subdivisions; networks still match.
func (e *Engine) SiteBlock(ctx context.Context, ip netip.Addr, host string) (SiteBlock, bool, error) {
	if e.erasureRecovery {
		return SiteBlock{}, false, ErrErasureReplayRequired
	}
	l := e.geo.Lookup(ctx, ip)
	ctx = locationpolicy.WithCache(locationpolicy.WithLocation(ctx, l), e.locationCache)
	d, _ := e.cfg.Content.DomainFor(host)
	b, err := locationpolicy.Resolve(ctx, e.readerPool(), e.schema, e.cfg.Scope.AppID.String(), locationpolicy.DomainName(d.Name), ip.String())
	if err != nil {
		return SiteBlock{}, false, err
	}
	for _, m := range b.Matches {
		if m.Target == "site" {
			return SiteBlock{l, m.Kind, m.RuleID}, true, nil
		}
	}
	return SiteBlock{}, false, nil
}

func (e *Engine) serveLocation(w http.ResponseWriter, r *http.Request, ctx context.Context, next http.Handler, ip netip.Addr, ipText string, reader bool) {
	ctx = locationpolicy.WithCache(ctx, e.locationCache)
	ctx = domainpolicy.WithCache(ctx, e.domainCache)
	if reader {
		var loc content.VisitorLocation
		if e.geo.Configured() {
			loc = e.geo.Lookup(ctx, ip)
		}
		ctx = locationpolicy.WithLocation(ctx, loc)
		d, _ := e.cfg.Content.DomainFor(r.Host)
		name := locationpolicy.DomainName(d.Name)
		block, err := locationpolicy.Prime(ctx, e.readerPool(), e.schema, e.cfg.Scope.AppID.String(), name, ipText)
		if err != nil {
			e.log.ErrorContext(ctx, "location: read rules", "err", err)
			httpapi.WriteError(w, http.StatusInternalServerError, httpapi.CodeInternal, httpapi.Message(httpapi.CodeInternal))
			return
		}
		if block.Site {
			httpapi.WriteError(w, http.StatusNotFound, httpapi.CodeNotFound, httpapi.Message(httpapi.CodeNotFound))
			return
		}
	}
	next.ServeHTTP(w, r.WithContext(ctx))
}

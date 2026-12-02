package openrails

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"

	"github.com/open-rails/contentkit/access"
)

// editAttempts bounds an edit's retries when another edit of the product
// lands between its read and its write.
const editAttempts = 5

// Products is access.Products over c, reading live (c.Uncached): the
// editor reads what it just changed. Each edit is a read and an update
// conditional on the product's revision.
func Products(c *openrails.Client) access.Products { return products{c.Uncached()} }

type products struct{ c *openrails.Client }

func (p products) List(ctx context.Context, q access.ProductQuery) (access.ProductPage, error) {
	limit := q.Limit
	if limit <= 0 || limit > access.MaxProducts {
		limit = access.MaxProducts
	}
	params := billing.ProductListParams{PageRequest: billing.PageRequest{Cursor: q.Cursor, Limit: limit}}
	if q.Key != "" {
		params.Entitlements = []string{q.Key}
	}
	page, err := p.c.ListProducts(ctx, params)
	if err != nil {
		return access.ProductPage{}, err
	}
	out := access.ProductPage{Data: make([]access.Product, 0, len(page.Items)), NextCursor: page.Next}
	for _, pr := range page.Items {
		out.Data = append(out.Data, product(pr))
	}
	return out, nil
}

func (p products) AddKey(ctx context.Context, id, key string) (access.Product, error) {
	return p.edit(ctx, id, func(keys []string) []string {
		if slices.Contains(keys, key) {
			return nil
		}
		return append(keys, key)
	})
}

func (p products) RemoveKey(ctx context.Context, id, key string) (access.Product, error) {
	return p.edit(ctx, id, func(keys []string) []string {
		if !slices.Contains(keys, key) {
			return nil
		}
		return slices.DeleteFunc(keys, func(k string) bool { return k == key })
	})
}

// edit sets the product's keys to change(keys), or leaves them when it
// answers nil.
func (p products) edit(ctx context.Context, raw string, change func([]string) []string) (access.Product, error) {
	id, err := billing.ParseProductID(raw)
	if err != nil {
		return access.Product{}, access.ErrNoProduct
	}
	for range editAttempts {
		cur, err := p.c.GetProduct(ctx, id)
		if errors.Is(err, billing.ErrNotFound) {
			return access.Product{}, access.ErrNoProduct
		}
		if err != nil {
			return access.Product{}, err
		}
		keys := change(slices.Clone(cur.Entitlements))
		if keys == nil {
			return product(*cur), nil
		}
		rev := cur.Revision
		next, err := p.c.UpdateProduct(ctx, id, billing.UpdateProductParams{Entitlements: catalog.Value(keys), ExpectedRevision: &rev})
		if code, _ := billing.ErrorCodeFrom(err); code == billing.CodeRevisionMismatch {
			continue
		}
		if err != nil {
			return access.Product{}, err
		}
		return product(*next), nil
	}
	return access.Product{}, fmt.Errorf("product %s kept changing during the edit", id)
}

// product is p with the prices a buyer can pay now (billing.BuyerPrices).
func product(p billing.Product) access.Product {
	out := access.Product{ID: p.ID.String(), Name: p.DisplayName, Archived: p.Archived, Entitlements: p.Entitlements, Prices: []access.Price{}}
	if out.Entitlements == nil {
		out.Entitlements = []string{}
	}
	for _, pr := range billing.BuyerPrices(p.Prices) {
		if pr.Archived {
			continue
		}
		price := access.Price{Amount: amount(pr.UnitAmount, pr.Currency), Currency: string(pr.Currency)}
		if pr.BillingIntervalMonths != nil {
			price.IntervalMonths = *pr.BillingIntervalMonths
		} else if pr.BillingIntervalHours != nil {
			price.IntervalHours = *pr.BillingIntervalHours
		}
		out.Prices = append(out.Prices, price)
	}
	return out
}

// amount is native units of c as a decimal of its major unit, trailing
// zeros past its minor unit dropped: 9990000 micros of USD is "9.99".
func amount(native int64, c catalog.Currency) string {
	units, ok := c.Units()
	if !ok || units.Decimals == 0 {
		return fmt.Sprint(native)
	}
	sign := ""
	if native < 0 {
		sign, native = "-", -native
	}
	digits := fmt.Sprintf("%0*d", units.Decimals+1, native)
	whole, frac := digits[:len(digits)-units.Decimals], digits[len(digits)-units.Decimals:]
	frac = strings.TrimRight(frac, "0")
	if len(frac) < units.MinorDecimals {
		frac += strings.Repeat("0", units.MinorDecimals-len(frac))
	}
	if frac == "" {
		return sign + whole
	}
	return sign + whole + "." + frac
}

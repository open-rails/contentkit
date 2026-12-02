package access

import (
	"context"
	"errors"
)

// Products is the billing service's products as content editing needs them:
// which sell a key, and adding a key to a product or taking it away
// (Deps.Products; adapters/openrails.Products). Keys are read live, so a
// change reaches every holder of the product at once.
type Products interface {
	// List is products newest first, archived ones included; q.Key narrows
	// it to those whose entitlements include that key.
	List(ctx context.Context, q ProductQuery) (ProductPage, error)
	// AddKey adds key to product's entitlements and RemoveKey takes it out;
	// each keeps the product's other keys, is idempotent and answers the
	// product as it is after. An unknown product is ErrNoProduct.
	AddKey(ctx context.Context, product, key string) (Product, error)
	RemoveKey(ctx context.Context, product, key string) (Product, error)
}

// ErrNoProduct is a product the billing service does not have.
var ErrNoProduct = errors.New("access: no such product")

// MaxProducts bounds a ProductQuery's Limit.
const MaxProducts = 100

// ProductQuery is one page of Products.List.
type ProductQuery struct {
	Key    string
	Cursor string
	// Limit is products per page: 0 is MaxProducts.
	Limit int
}

// ProductPage is one page of products.
type ProductPage struct {
	Data       []Product `json:"data"`
	NextCursor string    `json:"next_cursor,omitempty"`
}

// Product is a billing product: its name, its keys and its current prices.
// Archived ones sell no more but keep granting their keys to holders.
type Product struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	Archived     bool     `json:"archived"`
	Entitlements []string `json:"entitlements"`
	Prices       []Price  `json:"prices"`
}

// Price is one way to buy a product.
type Price struct {
	// Amount is in the currency's major units, as a decimal: "9.99".
	Amount   string `json:"amount"`
	Currency string `json:"currency"`
	// IntervalMonths or IntervalHours is how often it renews; neither is a
	// one-time price.
	IntervalMonths int `json:"interval_months,omitempty"`
	IntervalHours  int `json:"interval_hours,omitempty"`
}

// KeyLabel names an entitlement key for people: Kind is what it grants when
// the key is this catalog's (a configured tier, or one of its versions or
// channels), else empty; ID is the version, channel or tier; Name is the
// version's title, the channel's name or the tier, empty when unknown.
type KeyLabel struct {
	Key  string    `json:"key"`
	Kind LabelKind `json:"kind,omitempty"`
	ID   string    `json:"id,omitempty"`
	Name string    `json:"name,omitempty"`
}

// LabelKind is what a labeled key grants.
type LabelKind string

const (
	LabelContent LabelKind = "content"
	LabelChannel LabelKind = "channel"
	LabelTier    LabelKind = "tier"
)

// MaxKeyLabels bounds one read of key labels.
const MaxKeyLabels = 100

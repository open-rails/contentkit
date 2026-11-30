package discovery

import (
	"time"

	"github.com/open-rails/contentkit/channels"
)

const (
	TargetContents = "contents"
)

const (
	TargetChannels = "channels"
)

// MineOptions select one page of the signed-in reader's favorites.
type MineOptions struct {
	Reader
	// Target is contents (the default) or channels.
	Target string
	// Kind is one content kind; every kind by default.
	Kind         string
	CardEntities []string
	Cursor       string
	// Page numbers pages from 1 instead of Cursor.
	Page int
	// Limit defaults to 24 and is capped at 100.
	Limit int
	// Summary adds counts of this reader's matching contents on the first
	// page, or on every numbered page.
	Summary bool
}

// Interaction is one content item or channel the reader favorited or reacted
// to, as its card shows it now.
type Interaction struct {
	Channel *channels.Card `json:"channel,omitempty"`
	Content *Card          `json:"content,omitempty"`
	// Value is 1 for a favorite.
	Value int16 `json:"value"`
	// At is when the reader favorited or last reacted; absent when unknown
	// (an imported favorite whose source did not record it).
	At *time.Time `json:"at,omitempty"`
}

// InteractionPage is one page of the reader's favorites, most
// recent first.
type InteractionPage struct {
	Items []Interaction `json:"items"`
	// NextCursor pages on; empty on the last page.
	NextCursor string          `json:"next_cursor,omitempty"`
	Summary    *ListingSummary `json:"summary,omitempty"`
}

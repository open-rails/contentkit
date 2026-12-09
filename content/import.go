package content

import (
	"time"

	"github.com/open-rails/contentkit/contentref"
)

// ImportComment is a comment as the bulk import writes it: approved, its id,
// thread and times kept. ReplyToID names a comment on the same reference; a
// reply to a reply joins its thread.
type ImportComment struct {
	ID        string
	Ref       contentref.ContentRef
	Language  string
	ReplyToID string
	UserID    string
	AnonName  string
	Body      string
	DeletedAt *time.Time
	CreatedAt *time.Time
	UpdatedAt *time.Time
}

// ImportReaction is a person's reaction: -1, 0 or 1. A signed-out one is its
// source's AnonymousKey, stored only as a hash.
type ImportReaction struct {
	Source       string
	Ref          contentref.ContentRef
	UserID       string
	AnonymousKey string
	Value        int16
	CreatedAt    *time.Time
	UpdatedAt    *time.Time
}

// ImportFavorite is a person's bookmark.
type ImportFavorite struct {
	Source    string
	Removed   bool
	Ref       contentref.ContentRef
	UserID    string
	CreatedAt *time.Time
}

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

// ImportPoll is a poll with its options. Options replace the stored choices
// even after voting starts, retaining votes only for kept IDs.
type ImportPoll struct {
	ID        string
	Kind      string
	Question  string
	Image     *string
	Language  string
	Active    bool
	LiveAt    *time.Time
	ClosesAt  *time.Time
	DeletedAt *time.Time
	CreatedAt *time.Time
	UpdatedAt *time.Time
	Options   []ImportPollOption
}

// ImportPollOption is one option of an ImportPoll.
type ImportPollOption struct {
	ID       string  `json:"id"`
	Label    string  `json:"label"`
	Position int     `json:"position"`
	Image    *string `json:"image"`
}

// ImportVote is a choice in a multiple-choice poll: one person's (UserID) or
// IP's, or, keyed, the source's own vote Key, stored once per poll and key.
type ImportVote struct {
	PollID    string
	OptionID  string
	UserID    string
	IP        string
	Key       string
	CreatedAt *time.Time
}

package content

import (
	"time"

	"github.com/open-rails/contentkit/contentref"
)

// CommentInput is the body of a new comment.
type CommentInput struct {
	Body      string `json:"body"`
	ReplyToID string `json:"reply_to_id,omitempty"`
	AnonName  string `json:"anon_name,omitempty"`
	// Language is the thread the comment joins: one of the site's languages,
	// or none. A reply joins its comment's.
	Language string `json:"language,omitempty"`
}

// CommentEdit is the body of a comment edit.
type CommentEdit struct {
	Body string `json:"body"`
}

// Comment is the API view of a content_comments row.
type Comment struct {
	ID         string      `json:"id"`
	ReplyToID  string      `json:"reply_to_id,omitempty"`
	UserID     string      `json:"user_id,omitempty"`
	AnonName   string      `json:"anon_name,omitempty"`
	Language   string      `json:"language,omitempty"`
	Body            string `json:"body"`
	Deleted         bool   `json:"deleted"`
	DeletedByAuthor bool   `json:"deleted_by_author,omitempty"`
	// Restorable is true on a soft-deleted comment that staff may restore
	// (false on active comments and on author self-deleted comments).
	Restorable bool `json:"restorable,omitempty"`
	Likes      int         `json:"likes"`
	Dislikes   int         `json:"dislikes"`
	Mine       int16       `json:"mine"` // caller's own reaction: -1/0/1
	ReplyCount int         `json:"reply_count"`
	Author     *PublicUser `json:"author,omitempty"`
	// Moderation is "held" or "rejected" on the author's own unpublished
	// comments (with the reason); absent on published ones.
	Moderation       string `json:"moderation,omitempty"`
	ModerationReason string `json:"moderation_reason,omitempty"`
	// CreatedAt and UpdatedAt are absent when unknown: an imported comment
	// whose source did not record them.
	CreatedAt *time.Time `json:"created_at,omitempty"`
	UpdatedAt *time.Time `json:"updated_at,omitempty"`
}

// FeedItem is a Comment plus its canonical content reference, for the
// cross-content latest feed (hosts hydrate titles/covers from the reference).
type FeedItem struct {
	Comment
	contentref.ContentRef
}

// FeedPage is one page of the latest feed. It holds only the comments the
// reader may see of those it read, so it may be short or empty while Next
// continues after them; Next is empty at the end.
type FeedPage struct {
	Items []FeedItem `json:"items"`
	Next  string     `json:"next,omitempty"`
}

// AdminComment is the moderation view: raw body (no tombstoning), deletion
// and moderation state, delete/restore attribution, and the content reference.
type AdminComment struct {
	Comment
	contentref.ContentRef
	DeletedAt    *time.Time `json:"deleted_at,omitempty"`
	DeletedBy    string     `json:"deleted_by,omitempty"`
	RestoredBy   string     `json:"restored_by,omitempty"`
	RestoredAt   *time.Time `json:"restored_at,omitempty"`
	AuthorHidden bool       `json:"author_hidden"`
}

// CodeCommentAuthorDeleted: the comment was deleted by its author and cannot
// be restored by a moderator. -> 403
const CodeCommentAuthorDeleted = "comment_author_deleted"

// Restored confirms a comment's restoration.
type Restored struct {
	Restored bool `json:"restored"`
}

// Comment report reasons, statuses, and moderation resolution actions.
const (
	ReportReasonSpam       = "spam"
	ReportReasonHarassment = "harassment"
	ReportReasonIllegal    = "illegal"
	ReportReasonSpoilers   = "spoilers"
	ReportReasonOther      = "other"

	ReportStatusOpen      = "open"
	ReportStatusResolved  = "resolved"
	ReportStatusDismissed = "dismissed"

	ReportActionDismiss = "dismiss"
	ReportActionHold    = "hold"
	ReportActionDelete  = "delete"
)

// CommentReportInput is the body of a user report on a published comment.
type CommentReportInput struct {
	Reason  string `json:"reason"`
	Details string `json:"details,omitempty"`
}

// CommentReport is one user report on a comment, enriched for moderation review.
type CommentReport struct {
	ID                string                `json:"id"`
	CommentID         string                `json:"comment_id"`
	Reason            string                `json:"reason"`
	Details           string                `json:"details,omitempty"`
	Status            string                `json:"status"`
	ReporterID        string                `json:"reporter_id,omitempty"`
	Reporter          *PublicUser           `json:"reporter,omitempty"`
	ResolvedBy        string                `json:"resolved_by,omitempty"`
	ResolvedAt        *time.Time            `json:"resolved_at,omitempty"`
	CreatedAt         time.Time             `json:"created_at"`
	Ref               contentref.ContentRef `json:"ref"`
	CommentBody       string                `json:"comment_body,omitempty"`
	CommentAuthorID   string                `json:"comment_author_id,omitempty"`
	CommentAnonName   string                `json:"comment_anon_name,omitempty"`
	CommentAuthor     *PublicUser           `json:"comment_author,omitempty"`
	CommentDeleted    bool                  `json:"comment_deleted"`
	CommentModeration string                `json:"comment_moderation,omitempty"`
}

// CommentReportPage is one page of comment reports; Next resumes after the last item.
type CommentReportPage struct {
	Items []CommentReport `json:"items"`
	Next  string          `json:"next,omitempty"`
}

// ResolveCommentReportInput resolves an open comment report.
type ResolveCommentReportInput struct {
	Action string `json:"action"` // dismiss, hold or delete
}

// ResolveCommentReportOutcome confirms the resolution applied to a comment report.
type ResolveCommentReportOutcome struct {
	Action        string `json:"action"`
	ResolvedCount int    `json:"resolved_count"`
}

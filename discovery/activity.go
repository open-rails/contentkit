package discovery

// Activity types a browser reports for viewer bookmarks and reading progress.
const (
	ActivityOpen     = "open"
	ActivityProgress = "progress"
)

// MaxActivityEvents bounds one activity report.
const MaxActivityEvents = 50

// Activity is what a signed-in browser reports to synchronously update the
// reader's PostgreSQL bookmark and reading progress (reading_state).
type Activity struct {
	// Language is the content language read; the request's by default.
	Language string          `json:"language,omitempty"`
	Events   []ActivityEvent `json:"events"`
}

// ActivityEvent is an open of a content item or a report of reading progress.
type ActivityEvent struct {
	// Type is open or progress.
	Type      string `json:"type"`
	ContentID string `json:"content_id"`
	// RequestID, Surface and Position are optional context metadata.
	RequestID string `json:"request_id,omitempty"`
	Surface   string `json:"surface,omitempty"`
	Position  uint32 `json:"position,omitempty"`
	// ActiveMS is the active reading time since the previous report.
	ActiveMS uint32 `json:"active_ms,omitempty"`
	// Furthest and Current are 1-based pages of a reader or seconds of a
	// player; Length is the pages or seconds there are.
	Furthest uint32 `json:"furthest,omitempty"`
	Current  uint32 `json:"current,omitempty"`
	Length   uint32 `json:"length,omitempty"`
}

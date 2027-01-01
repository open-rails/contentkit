package discovery

// MaxViewCounts bounds one push of view totals.
const MaxViewCounts = 50_000

// ViewSource names where a view total comes from. A content's displayed views
// are the sum of its sources'.
type ViewSource string

const (
	// LegacyViews is the total an earlier system counted, set once by its import.
	LegacyViews ViewSource = "legacy"
	// MeasuredViews is the all-time total measured on the site since, by User
	// Intelligence or the host.
	MeasuredViews ViewSource = "measured"
)

// ViewCount is one content's all-time view total from one source.
type ViewCount struct {
	ContentID string `json:"content_id"`
	Views     int64  `json:"views"`
}

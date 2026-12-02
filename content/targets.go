package content

// TargetType is what an interaction route names: a content item, a version
// (by its own id), an entity or a channel. Rows store the target under its
// kind from kinds.Config and its id; a version's beside its content's.
type TargetType string

const (
	TargetContent TargetType = "contents"
)

const (
	TargetVersion TargetType = "versions"
)

const (
	TargetEntity TargetType = "entities"
)

const (
	TargetChannel TargetType = "channels"
)

const (
	CommentsOpen = "open"
)

const (
	CommentsClosed = "closed" // existing comments show; new ones and edits are refused
)

const (
	CommentsHidden = "hidden" // comments neither show nor take writes
)

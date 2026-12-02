package media

const (
	EventProcessingProgressed = "media.processing_progressed"
)

const (
	EventProcessingCompleted = "media.processing_completed"
)

// ProcessingEvent is a durable observation of an item's media, without
// delivery URLs or credentials. A content kind's item is a version: VersionID
// is its id and ContentID its content's, read from the catalog; any other
// item is ContentID alone. Completion includes settled failures; State
// distinguishes them.
type ProcessingEvent struct {
	Kind         string          `json:"kind"`
	ContentID    string          `json:"content_id"`
	VersionID    string          `json:"version_id,omitempty"`
	State        string          `json:"state"`
	Uploads      ProcessingCount `json:"uploads"`
	Archives     ArchiveStatus   `json:"archives"`
	Presets      []PresetStatus  `json:"presets"`
	FailureCount int             `json:"failure_count"`
}

// ItemID is the id of the media item the event observes: its version's, else
// its content's.
func (e ProcessingEvent) ItemID() string {
	if e.VersionID != "" {
		return e.VersionID
	}
	return e.ContentID
}

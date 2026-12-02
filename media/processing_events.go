package media

const (
	EventProcessingProgressed = "media.processing_progressed"
)

const (
	EventProcessingCompleted = "media.processing_completed"
)

// ProcessingEvent is a durable observation of an item's media, without
// delivery URLs or credentials: the item is named by its own id (a content
// kind's is a version's). Completion includes settled failures; State
// distinguishes them.
type ProcessingEvent struct {
	Kind         string          `json:"kind"`
	ID           string          `json:"id"`
	State        string          `json:"state"`
	Uploads      ProcessingCount `json:"uploads"`
	Archives     ArchiveStatus   `json:"archives"`
	Presets      []PresetStatus  `json:"presets"`
	FailureCount int             `json:"failure_count"`
}

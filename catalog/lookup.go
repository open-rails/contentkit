package catalog

import (
	"time"
)

// VersionStatus is an edition's catalog state, for hosts that keep references
// to editions. A purged edition has none.
type VersionStatus struct {
	VersionID string   `json:"version_id"`
	ContentID string   `json:"content_id"`
	Kind      string   `json:"kind"`
	Languages []string `json:"languages"`
	// Deleted is the edition's or its content's deletion.
	Deleted bool `json:"deleted"`
	// Live is released and not deleted at the time of the read.
	Live bool `json:"live"`
	// Released is a completed release under the current publication state,
	// kept through deletion: it opens to readers at LiveFrom.
	Released bool `json:"released"`
	// LiveFrom is when a released edition opens to readers: the latest known
	// of its first completed release and its scheduled publication. It may
	// be in the future, and is absent while unreleased or when no time is
	// known (an import that did not know it): then it is open.
	LiveFrom *time.Time `json:"live_from,omitempty"`
}

// MaxVersionStatuses bounds VersionStatuses.
const MaxVersionStatuses = 100

package discovery

// MaxRankingSnapshotItems bounds one ranking snapshot push.
const MaxRankingSnapshotItems = 50_000

// RankingSnapshotItem is one ranked entry pushed into a ranking snapshot by
// a host or external intelligence service.
type RankingSnapshotItem struct {
	ContentID string  `json:"content_id"`
	Score     float64 `json:"score,omitempty"`
}

// RankingSnapshotInput replaces a ranking snapshot's entries atomically in
// order. Supply either Items or ContentIDs (not both); an empty list clears
// the snapshot.
type RankingSnapshotInput struct {
	Items      []RankingSnapshotItem `json:"items,omitempty"`
	ContentIDs []string              `json:"content_ids,omitempty"`
}
